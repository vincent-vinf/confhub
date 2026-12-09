package replication_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vincent-vinf/confhub/internal/config"
	"github.com/vincent-vinf/confhub/internal/replication"
	"github.com/vincent-vinf/confhub/internal/storage"
	"github.com/vincent-vinf/confhub/internal/testutil"
)

func TestProtocolMirrorsCloudUsersWithoutConfigChanges(t *testing.T) {
	cloud, edge := testutil.Store(t), testutil.Store(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := cloud.InitializeAdmin(ctx, "cloud-admin-password"); err != nil {
		t.Fatal(err)
	}
	input := storage.UserInput{Enabled: true, Grants: []storage.Grant{{Namespace: "public", Access: "read"}}}
	user, err := cloud.CreateUser(ctx, "reader", "reader-old-password", input)
	if err != nil {
		t.Fatal(err)
	}
	if err := edge.InitializeAdmin(ctx, "old-local-password"); err != nil {
		t.Fatal(err)
	}
	legacy, err := edge.CreateUser(ctx, "legacy-reader", "legacy-password", input)
	if err != nil {
		t.Fatal(err)
	}
	lease, ok, err := edge.AcquireMirrorLease(ctx, "worker", time.Minute)
	if err != nil || !ok {
		t.Fatalf("acquire mirror lease: %v, %v", ok, err)
	}
	// Upgrade an already-current mirror: no change on the cloud should be
	// needed to bootstrap the cloud user roster.
	var buffer bytes.Buffer
	batch, err := cloud.Export(ctx, replication.Cursor{}, &buffer)
	if err != nil {
		t.Fatal(err)
	}
	if err := edge.ApplyMirror(ctx, lease, batch, &buffer); err != nil {
		t.Fatal(err)
	}
	cloud.EnableUserReplication()
	edge.EnableUserReplication()
	edge.DisableManagementWrites()
	if _, err := edge.Authenticate(ctx, "admin", "old-local-password"); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatalf("legacy credential not blocked before first user snapshot: %v", err)
	}
	if _, err := edge.User(ctx, legacy.ID); !errors.Is(err, config.ErrNotFound) {
		t.Fatalf("legacy user not blocked before first user snapshot: %v", err)
	}
	linkFailures := make(chan error, 2)
	a, b := replication.Pipe()
	defer a.Close()
	defer b.Close()
	go func() { linkFailures <- serve(ctx, a, cloud, 20*time.Millisecond) }()
	go func() { linkFailures <- replication.Follow(ctx, b, edge, lease, nil) }()
	wait := func(label string, check func() bool) {
		t.Helper()
		for !check() {
			select {
			case err := <-linkFailures:
				t.Fatalf("%s: replication stopped: %v", label, err)
			case <-ctx.Done():
				t.Fatalf("%s: edge did not converge", label)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	wait("initial snapshot", func() bool {
		status, err := edge.MirrorStatus(ctx)
		return err == nil && status.Ready && !status.NeedsUsers && status.Cursor == batch.Cursor
	})
	if admin, err := edge.Authenticate(ctx, "admin", "cloud-admin-password"); err != nil || !admin.SystemAdmin {
		t.Fatalf("cloud admin not replicated: %v", err)
	}
	if _, err := edge.Authenticate(ctx, "admin", "old-local-password"); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatalf("old admin password retained: %v", err)
	}
	if _, err := edge.User(ctx, legacy.ID); !errors.Is(err, config.ErrNotFound) {
		t.Fatalf("legacy account retained: %v", err)
	}
	if got, err := edge.Authenticate(ctx, user.Username, "reader-old-password"); err != nil || got.ID != user.ID || !got.Allows("config.read", "public", "DEFAULT_GROUP") {
		t.Fatalf("reader identity/grants did not mirror: %+v, %v", got, err)
	}
	newUser, err := cloud.CreateUser(ctx, "later-reader", "reader-new-password", input)
	if err != nil {
		t.Fatal(err)
	}
	wait("created account", func() bool {
		got, err := edge.User(ctx, newUser.ID)
		return err == nil && got.Username == newUser.Username
	})
	input.Grants = nil
	user, err = cloud.UpdateUser(ctx, user.ID, user.Revision, input)
	if err != nil {
		t.Fatal(err)
	}
	wait("grant revoked", func() bool {
		got, err := edge.User(ctx, user.ID)
		return err == nil && got.Revision == user.Revision && !got.Allows("config.read", "public", "DEFAULT_GROUP")
	})
	if err := cloud.ResetPassword(ctx, user.ID, user.Revision, "reader-new-password"); err != nil {
		t.Fatal(err)
	}
	wait("password reset", func() bool {
		got, err := edge.User(ctx, user.ID)
		return err == nil && got.AuthVersion == user.AuthVersion+1 && got.Revision == user.Revision+1
	})
	if _, err := edge.Authenticate(ctx, user.Username, "reader-new-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := edge.Authenticate(ctx, user.Username, "reader-old-password"); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatalf("old password remains valid: %v", err)
	}
	input.Enabled = false
	user, err = cloud.UpdateUser(ctx, user.ID, user.Revision+1, input)
	if err != nil {
		t.Fatal(err)
	}
	wait("disabled", func() bool {
		got, err := edge.User(ctx, user.ID)
		return err == nil && !got.Enabled
	})
	if _, err := edge.Authenticate(ctx, user.Username, "reader-new-password"); !errors.Is(err, storage.ErrUnauthorized) {
		t.Fatalf("disabled password remains valid: %v", err)
	}
	if err := cloud.DeleteUser(ctx, user.ID, user.Revision); err != nil {
		t.Fatal(err)
	}
	wait("deleted", func() bool {
		_, err := edge.User(ctx, user.ID)
		return errors.Is(err, config.ErrNotFound)
	})
}
