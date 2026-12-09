package storage_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/vincent-vinf/confhub/internal/config"
	"github.com/vincent-vinf/confhub/internal/replication"
	"github.com/vincent-vinf/confhub/internal/storage"
	"github.com/vincent-vinf/confhub/internal/testutil"
)

func TestUserSnapshotCommitsWithMirrorCursor(t *testing.T) {
	cloud, edge := testutil.Store(t), testutil.Store(t)
	ctx := t.Context()
	cloud.EnableUserReplication()
	edge.EnableUserReplication()
	edge.DisableManagementWrites()
	input := storage.UserInput{Enabled: true}
	user, err := cloud.CreateUser(ctx, "reader", "original-password", input)
	if err != nil {
		t.Fatal(err)
	}
	lease, ok, err := edge.AcquireMirrorLease(ctx, "worker", time.Minute)
	if err != nil || !ok {
		t.Fatalf("acquire mirror lease: %v, %v", ok, err)
	}
	export := func(after replication.Cursor) (replication.Manifest, []byte) {
		t.Helper()
		var out bytes.Buffer
		batch, err := cloud.Export(ctx, after, &out)
		if err != nil {
			t.Fatal(err)
		}
		return batch, out.Bytes()
	}
	apply := func(batch replication.Manifest, data []byte) {
		t.Helper()
		if err := edge.ApplyMirror(ctx, lease, batch, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}
	first, raw := export(replication.Cursor{})
	apply(first, raw)
	key := config.Key{Namespace: "public", Group: "DEFAULT_GROUP", Name: "config-only"}
	if _, err := cloud.Save(ctx, key, config.Edit{Content: "main", Format: "text"}); err != nil {
		t.Fatal(err)
	}
	configOnly, raw := export(first.Cursor)
	if configOnly.UserSnapshot || configOnly.Full || configOnly.Count != 1 {
		t.Fatalf("configuration-only change unnecessarily exported users: %+v", configOnly)
	}
	apply(configOnly, raw)
	if err := cloud.ResetPassword(ctx, user.ID, user.Revision, "replacement-password"); err != nil {
		t.Fatal(err)
	}
	usersOnly, raw := export(configOnly.Cursor)
	if !usersOnly.UserSnapshot || usersOnly.Full || usersOnly.Count != 0 || len(raw) < 2 {
		t.Fatalf("expected a user-only increment: %+v", usersOnly)
	}
	if err := edge.ApplyMirror(ctx, lease, usersOnly, bytes.NewReader(raw[:len(raw)-1])); err == nil {
		t.Fatal("accepted a truncated user snapshot")
	}
	if status, err := edge.MirrorStatus(ctx); err != nil || status.Cursor != configOnly.Cursor || status.NeedsUsers {
		t.Fatalf("corruption changed the prior mirror: %+v, %v", status, err)
	}
	if _, err := edge.Authenticate(ctx, user.Username, "original-password"); err != nil {
		t.Fatalf("corruption changed offline credentials: %v", err)
	}
	apply(usersOnly, raw)
	if status, err := edge.MirrorStatus(ctx); err != nil || status.Cursor != usersOnly.Cursor {
		t.Fatalf("cursor did not advance with password reset: %+v, %v", status, err)
	}
	if _, err := edge.Authenticate(ctx, user.Username, "replacement-password"); err != nil {
		t.Fatalf("password did not advance with cursor: %v", err)
	}
}
