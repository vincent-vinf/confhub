package storage_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"

	"github.com/vincent-vinf/confhub/internal/config"
	"github.com/vincent-vinf/confhub/internal/storage"
	"github.com/vincent-vinf/confhub/internal/testutil"
)

func TestUserMutationWatermark(t *testing.T) {
	dsn := testutil.Database(t)
	if err := storage.Migrate("postgres", dsn, false); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s, err := storage.Open(ctx, "postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	check := func(wantSequence, wantUsersSequence int64) {
		t.Helper()
		var sequence, usersSequence int64
		if err := db.QueryRowContext(ctx, "SELECT sequence, users_sequence FROM change_stream WHERE id = 1").Scan(&sequence, &usersSequence); err != nil {
			t.Fatal(err)
		}
		if sequence != wantSequence || usersSequence != wantUsersSequence {
			t.Fatalf("sequence = %d, users_sequence = %d; want %d, %d", sequence, usersSequence, wantSequence, wantUsersSequence)
		}
	}
	check(0, 0)
	if err := s.InitializeAdmin(ctx, "initial-password"); err != nil {
		t.Fatal(err)
	}
	check(1, 1)
	if err := s.InitializeAdmin(ctx, ""); err != nil {
		t.Fatal(err)
	}
	check(1, 1)
	if _, err := s.Save(ctx, config.Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "watermark"}, config.Edit{Content: "value", Format: "text"}); err != nil {
		t.Fatal(err)
	}
	check(2, 1)
	user, err := s.CreateUser(ctx, "reader", "initial-password", storage.UserInput{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	check(3, 3)
	if err := s.ResetPassword(ctx, user.ID, user.Revision+1, "new-password"); !errors.Is(err, config.ErrConflict) {
		t.Fatalf("reset with stale revision: %v", err)
	}
	check(3, 3)
	if err := s.ResetPassword(ctx, user.ID, user.Revision, "new-password"); err != nil {
		t.Fatal(err)
	}
	check(4, 4)
	var events int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM change_events").Scan(&events); err != nil || events != 1 {
		t.Fatalf("change_events count = %d, err = %v; only the config save should emit an event", events, err)
	}
}

func TestUserMirrorReadinessGuardsPreexistingUser(t *testing.T) {
	s := testutil.Store(t)
	ctx := context.Background()
	user, err := s.CreateUser(ctx, "reader", "initial-password", storage.UserInput{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	s.DisableManagementWrites()
	if _, err := s.Authenticate(ctx, user.Username, "initial-password"); err != nil {
		t.Fatalf("non-opted-in Edge rejected legacy user: %v", err)
	}
	s.EnableUserReplication()
	if _, err := s.User(ctx, user.ID); !errors.Is(err, config.ErrNotFound) {
		t.Fatalf("opted-in Edge should hide preexisting user until ready: %v", err)
	}
	if _, err := s.Authenticate(ctx, user.Username, "initial-password"); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatalf("opted-in Edge should reject preexisting credentials until ready: %v", err)
	}
}

func TestUsersLifecycleAndConcurrentUpdates(t *testing.T) {
	s := testutil.Store(t)
	ctx := context.Background()
	if err := s.InitializeAdmin(ctx, "initial-password"); err != nil {
		t.Fatal(err)
	}
	admin, err := s.Authenticate(ctx, "admin", "initial-password")
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []storage.UserInput{{Enabled: false, SystemAdmin: true}, {Enabled: true, SystemAdmin: false}} {
		if _, err = s.UpdateUser(ctx, admin.ID, admin.Revision, input); !errors.Is(err, storage.ErrForbidden) {
			t.Fatal("admin demoted", err)
		}
	}
	if err = s.DeleteUser(ctx, admin.ID, admin.Revision); !errors.Is(err, storage.ErrForbidden) {
		t.Fatal("admin deleted", err)
	}
	input := storage.UserInput{Enabled: true, Grants: []storage.Grant{{Namespace: "public", Access: "read"}}}
	u, err := s.CreateUser(ctx, "reader", "initial-password", input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateUser(ctx, "reader", "initial-password", input); !errors.Is(err, config.ErrConflict) {
		t.Fatal("duplicate", err)
	}
	bad := []storage.UserInput{
		{Grants: []storage.Grant{{Access: "admin"}}},
		{Grants: []storage.Grant{{Group: "group", Access: "read"}}},
		{Grants: []storage.Grant{{Namespace: "public", Access: "read"}, {Namespace: "public", Access: "write"}}},
	}
	for _, b := range bad {
		if _, err = s.UpdateUser(ctx, u.ID, u.Revision, b); !errors.Is(err, config.ErrInvalid) {
			t.Fatal("invalid grants", err)
		}
	}
	for _, tc := range [][2]string{{"bad user", "initial-password"}, {"short", "123"}} {
		if _, err = s.CreateUser(ctx, tc[0], tc[1], input); !errors.Is(err, config.ErrInvalid) {
			t.Fatal("validation", err)
		}
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := s.UpdateUser(ctx, u.ID, u.Revision, input); results <- err }()
	}
	wg.Wait()
	close(results)
	wins, conflicts := 0, 0
	for err := range results {
		if err == nil {
			wins++
		} else if errors.Is(err, config.ErrConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatal(wins, conflicts)
	}
	u, err = s.User(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ResetPassword(ctx, u.ID, u.Revision, "replacement-password"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Authenticate(ctx, "reader", "initial-password"); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatal("old password", err)
	}
	updated, err := s.Authenticate(ctx, "reader", "replacement-password")
	if err != nil || updated.AuthVersion <= u.AuthVersion {
		t.Fatal(updated, err)
	}
	if err = s.ChangePassword(ctx, updated.ID, updated.AuthVersion, "wrong-password", "new-password"); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatal(err)
	}
	if err = s.ChangePassword(ctx, updated.ID, updated.AuthVersion, "replacement-password", "new-password"); err != nil {
		t.Fatal(err)
	}
	updated, err = s.User(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	disabled, err := s.UpdateUser(ctx, u.ID, updated.Revision, storage.UserInput{Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Authenticate(ctx, "reader", "new-password"); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatal("disabled logged in", err)
	}
	if err = s.DeleteUser(ctx, u.ID, disabled.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err = s.User(ctx, u.ID); !errors.Is(err, config.ErrNotFound) {
		t.Fatal("deleted", err)
	}
	users, err := s.Users(ctx, "", 100)
	if err != nil || len(users) != 1 || users[0].Username != "admin" {
		t.Fatal(users, err)
	}
}
