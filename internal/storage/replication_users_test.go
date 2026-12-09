package storage

import (
	"bufio"
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/vincent-vinf/confhub/internal/replication"
	"github.com/vincent-vinf/confhub/internal/replication/wire"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/protobuf/encoding/protodelim"
	"google.golang.org/protobuf/proto"
)

func TestRejectInvalidReplicatedUserRoster(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("test-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	valid := &wire.User{Id: uuid.NewString(), Username: "reader", PasswordHash: string(hash), Enabled: true, AuthVersion: 1, Revision: 1}
	for _, tc := range []struct {
		name  string
		alter func(*wire.UserSnapshot)
		want  string
	}{
		{"valid roster", func(*wire.UserSnapshot) {}, ""},
		{"invalid digest", func(s *wire.UserSnapshot) { s.Users[0].PasswordHash = "old-placeholder" }, "invalid replicated user"},
		{"invalid revision", func(s *wire.UserSnapshot) { s.Users[0].AuthVersion = 2 }, "invalid replicated user"},
		{"duplicate ID", func(s *wire.UserSnapshot) {
			copy := proto.CloneOf(s.Users[0])
			copy.Username = "other"
			s.Users = append(s.Users, copy)
		}, "invalid replicated user"},
		{"duplicate name", func(s *wire.UserSnapshot) {
			copy := proto.CloneOf(s.Users[0])
			copy.Id = uuid.NewString()
			s.Users = append(s.Users, copy)
		}, "invalid replicated user"},
		{"unprivileged admin", func(s *wire.UserSnapshot) { s.Users[0].Username = "admin" }, "invalid replicated user"},
		{"invalid grant", func(s *wire.UserSnapshot) {
			s.Users[0].Grants = []*wire.UserGrant{{Group: "prod", Access: "read"}}
		}, "invalid replicated user grants"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := &wire.UserSnapshot{Users: []*wire.User{proto.CloneOf(valid)}}
			tc.alter(input)
			var data bytes.Buffer
			if _, err := protodelim.MarshalTo(&data, input); err != nil {
				t.Fatal(err)
			}
			got, err := readUserSnapshot(bufio.NewReader(&data))
			if tc.want == "" {
				if err != nil || !proto.Equal(input, got) {
					t.Fatalf("valid roster did not round trip: %v", err)
				}
			} else if got != nil || err == nil || err.Error() != tc.want {
				t.Fatalf("expected %q without a roster, got %v", tc.want, err)
			}
		})
	}
}

func TestMirrorRejectsMissingUserSnapshotBeforeApply(t *testing.T) {
	store := &Store{userReplication: true}
	batch := replication.Manifest{Cursor: replication.Cursor{Source: "cloud", Sequence: 12}, Full: true, UserSync: true}
	if err := store.ApplyMirror(t.Context(), replication.Lease{}, batch, strings.NewReader("")); !errors.Is(err, replication.ErrUserSyncMismatch) {
		t.Fatalf("expected user snapshot mismatch, got %v", err)
	}
	batch.UserSnapshot = true
	if err := store.ApplyMirror(t.Context(), replication.Lease{}, batch, strings.NewReader("")); !errors.Is(err, replication.ErrInvalidUserSnapshot) {
		t.Fatalf("expected malformed user snapshot error, got %v", err)
	}
}
