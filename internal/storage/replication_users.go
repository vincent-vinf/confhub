package storage

import (
	"bufio"
	"context"
	"errors"
	"io"

	"github.com/google/uuid"
	"github.com/vincent-vinf/confhub/internal/config"
	"github.com/vincent-vinf/confhub/internal/replication"
	"github.com/vincent-vinf/confhub/internal/replication/wire"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/protobuf/encoding/protodelim"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// EnableUserReplication is set once at startup on both cloud and edge. The
// caller must configure a trusted encrypted replication transport.
func (s *Store) EnableUserReplication() { s.userReplication = true }

func (s *Store) requireUserMirror(ctx context.Context) error {
	if !s.userReplication || !s.managementReadOnly.Load() {
		return nil
	}
	var mirror mirrorRow
	if err := s.db.WithContext(ctx).Select("users_ready").Take(&mirror, 1).Error; err != nil {
		return err
	}
	if !mirror.UsersReady {
		return config.ErrNotFound
	}
	return nil
}

func exportUsers(tx *gorm.DB, out io.Writer) error {
	snapshot := &wire.UserSnapshot{}
	last := ""
	size := 0
	for {
		var page []userRow
		if err := tx.Where("id > ?", last).Order("id").Limit(128).Find(&page).Error; err != nil {
			return err
		}
		if len(page) == 0 {
			break
		}
		ids := make([]string, 0, len(page))
		for _, row := range page {
			ids = append(ids, row.ID)
		}
		var grants []grantRow
		if err := tx.Where("user_id IN ?", ids).Order("namespace, group_name").Find(&grants).Error; err != nil {
			return err
		}
		byUser := make(map[string][]*wire.UserGrant, len(page))
		for _, grant := range grants {
			byUser[grant.UserID] = append(byUser[grant.UserID], &wire.UserGrant{Namespace: grant.Namespace, Group: grant.GroupName, Access: grant.Access})
		}
		for _, row := range page {
			u := &wire.User{Id: row.ID, Username: row.Username, PasswordHash: row.PasswordHash, Enabled: row.Enabled,
				SystemAdmin: row.SystemAdmin, ClientsRead: row.ClientsRead, AuthVersion: row.AuthVersion,
				Revision: row.Revision, Grants: byUser[row.ID]}
			size += protowire.SizeTag(1) + protowire.SizeBytes(proto.Size(u))
			if size > replication.MaxRecordBytes {
				return errors.New("replication user snapshot exceeds record limit")
			}
			snapshot.Users = append(snapshot.Users, u)
		}
		last = page[len(page)-1].ID
	}
	_, err := protodelim.MarshalTo(out, snapshot)
	return err
}

// Decode before acquiring the mutation lock. Malformed or incomplete
// snapshots cannot erase the previous user table or advance the cursor.
func readUserSnapshot(input *bufio.Reader) (*wire.UserSnapshot, error) {
	snapshot := &wire.UserSnapshot{}
	options := protodelim.UnmarshalOptions{MaxSize: replication.MaxRecordBytes, UnmarshalOptions: proto.UnmarshalOptions{RecursionLimit: 16}}
	if err := options.UnmarshalFrom(input, snapshot); err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(snapshot.Users))
	names := make(map[string]bool, len(snapshot.Users))
	for _, u := range snapshot.Users {
		_, idErr := uuid.Parse(u.GetId())
		_, hashErr := bcrypt.Cost([]byte(u.GetPasswordHash()))
		if idErr != nil || len(u.Id) != 36 || !usernamePattern.MatchString(u.Username) || len(u.PasswordHash) != 60 || hashErr != nil ||
			u.Revision < 1 || u.AuthVersion < 1 || u.AuthVersion > u.Revision || ids[u.Id] || names[u.Username] ||
			u.Username == "admin" && (!u.Enabled || !u.SystemAdmin) {
			return nil, errors.New("invalid replicated user")
		}
		ids[u.Id], names[u.Username] = true, true
		if err := validateUserInput(UserInput{Grants: snapshotGrants(u)}); err != nil {
			return nil, errors.New("invalid replicated user grants")
		}
	}
	return snapshot, nil
}

func snapshotGrants(u *wire.User) []Grant {
	grants := make([]Grant, 0, len(u.Grants))
	for _, g := range u.Grants {
		grants = append(grants, Grant{Namespace: g.GetNamespace(), Group: g.GetGroup(), Access: g.GetAccess()})
	}
	return grants
}

// Apply within the same fenced transaction as the configuration/cursor commit.
// An empty snapshot is authoritative too; absence of a snapshot changes nothing.
// updateMirror couples the user snapshot to cursor advancement. A legacy
// transfer cannot preserve the user baseline across an interval without sync.
func updateMirror(tx *gorm.DB, userSync bool, snapshot *wire.UserSnapshot, updates map[string]any) error {
	switch {
	case snapshot != nil:
		if err := replaceUsers(tx, snapshot); err != nil {
			return err
		}
		updates["users_ready"] = true
	case !userSync:
		updates["users_ready"] = false
	}
	return tx.Model(&mirrorRow{}).Where("id = ?", 1).Updates(updates).Error
}

func replaceUsers(tx *gorm.DB, snapshot *wire.UserSnapshot) error {
	if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&userRow{}).Error; err != nil {
		return err
	}
	users := make([]userRow, 0, len(snapshot.Users))
	grants := make([]grantRow, 0)
	for _, u := range snapshot.Users {
		users = append(users, userRow{ID: u.Id, Username: u.Username, PasswordHash: u.PasswordHash, Enabled: u.Enabled,
			SystemAdmin: u.SystemAdmin, ClientsRead: u.ClientsRead, AuthVersion: u.AuthVersion, Revision: u.Revision})
		for _, g := range u.Grants {
			grants = append(grants, grantRow{UserID: u.Id, Namespace: g.Namespace, GroupName: g.Group, Access: g.Access})
		}
	}
	if len(users) > 0 {
		if err := tx.CreateInBatches(users, 128).Error; err != nil {
			return err
		}
	}
	if len(grants) > 0 {
		if err := tx.CreateInBatches(grants, 256).Error; err != nil {
			return err
		}
	}
	return nil
}
