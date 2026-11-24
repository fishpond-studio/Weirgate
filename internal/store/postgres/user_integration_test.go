package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedManagedUser(t *testing.T, s *Store, subject string, role, status int) *auth.User {
	t.Helper()
	ctx := context.Background()
	u, _, err := s.UpsertOIDCUser(ctx, auth.OIDCIdentity{
		Issuer: "https://idp.test", Subject: subject, Name: subject,
	})
	require.NoError(t, err)
	if role != auth.RoleUser {
		require.NoError(t, s.SetUserRole(ctx, u.ID, role))
	}
	if status != 1 {
		require.NoError(t, s.SetUserStatus(ctx, u.ID, status))
	}
	u.Role = role
	return u
}

func TestListUserInfos_FiltersAndPagination(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)
	seedManagedUser(t, store, "user-1", auth.RoleUser, 1)
	seedManagedUser(t, store, "user-2", auth.RoleUser, 2)

	all, total, err := store.ListUserInfos(ctx, auth.UserFilter{})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	require.Len(t, all, 3)
	assert.Equal(t, "admin-1", all[0].Name)
	assert.NotNil(t, all[0].LastLoginAt)

	role := auth.RoleUser
	status := 2
	filtered, total, err := store.ListUserInfos(ctx, auth.UserFilter{Role: &role, Status: &status})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, filtered, 1)
	assert.Equal(t, "user-2", filtered[0].Name)

	paged, total, err := store.ListUserInfos(ctx, auth.UserFilter{Page: 2, Size: 2})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	require.Len(t, paged, 1)
	assert.Equal(t, "user-2", paged[0].Name)

	empty, total, err := store.ListUserInfos(ctx, auth.UserFilter{Page: 9})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	assert.Empty(t, empty)
}

func TestSetUserRoleWithAudit(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)
	target := seedManagedUser(t, store, "user-1", auth.RoleUser, 1)

	info, err := store.SetUserRoleWithAudit(ctx, target.ID, auth.RoleAdmin,
		channel.AuditEntry{ActorUserID: 1, Action: "user.role", IP: "127.0.0.1"})
	require.NoError(t, err)
	assert.Equal(t, auth.RoleAdmin, info.Role)

	var before, after []byte
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT before, after FROM audit_logs WHERE action = 'user.role'`).Scan(&before, &after))
	var b, a map[string]any
	require.NoError(t, json.Unmarshal(before, &b))
	require.NoError(t, json.Unmarshal(after, &a))
	assert.EqualValues(t, auth.RoleUser, b["role"])
	assert.EqualValues(t, auth.RoleAdmin, a["role"])

	_, err = store.SetUserRoleWithAudit(ctx, 999, auth.RoleUser, channel.AuditEntry{Action: "user.role"})
	assert.ErrorIs(t, err, auth.ErrUserNotFound)
}

func TestSetUserRoleWithAudit_LastAdminProtected(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)

	_, err := store.SetUserRoleWithAudit(ctx, admin.ID, auth.RoleUser, channel.AuditEntry{ActorUserID: admin.ID, Action: "user.role"})
	assert.ErrorIs(t, err, auth.ErrLastAdmin)

	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM audit_logs`).Scan(&count))
	assert.Equal(t, 0, count, "rejected change must not write an audit row")

	// A second active admin unlocks demotion.
	other := seedManagedUser(t, store, "admin-2", auth.RoleAdmin, 1)
	_, err = store.SetUserRoleWithAudit(ctx, admin.ID, auth.RoleUser, channel.AuditEntry{ActorUserID: admin.ID, Action: "user.role"})
	require.NoError(t, err)

	// Disabled admins do not count toward the active-admin floor.
	require.NoError(t, store.SetUserStatus(ctx, other.ID, 2))
	_, err = store.SetUserRoleWithAudit(ctx, other.ID, auth.RoleUser, channel.AuditEntry{ActorUserID: other.ID, Action: "user.role"})
	require.NoError(t, err, "demoting a disabled admin is allowed")
}

func TestSetUserStatusWithAudit_DisablesTokensImmediately(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	u := seedManagedUser(t, store, "user-1", auth.RoleUser, 1)
	_, hash, err := cryptox.GenerateToken()
	require.NoError(t, err)
	_, err = store.CreateToken(ctx, u.ID, hash, "k", nil)
	require.NoError(t, err)

	rec, err := store.FindTokenByHash(ctx, hash)
	require.NoError(t, err)
	require.NotNil(t, rec)

	info, err := store.SetUserStatusWithAudit(ctx, u.ID, 2,
		channel.AuditEntry{ActorUserID: 1, Action: "user.status", IP: "127.0.0.1"})
	require.NoError(t, err)
	assert.Equal(t, 2, info.Status)

	rec, err = store.FindTokenByHash(ctx, hash)
	require.NoError(t, err)
	assert.Nil(t, rec, "disabling a user must invalidate its tokens immediately")

	var before, after []byte
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT before, after FROM audit_logs WHERE action = 'user.status'`).Scan(&before, &after))
	var b, a map[string]any
	require.NoError(t, json.Unmarshal(before, &b))
	require.NoError(t, json.Unmarshal(after, &a))
	assert.EqualValues(t, 1, b["status"])
	assert.EqualValues(t, 2, a["status"])

	// Re-enabling restores authentication.
	_, err = store.SetUserStatusWithAudit(ctx, u.ID, 1, channel.AuditEntry{ActorUserID: u.ID, Action: "user.status"})
	require.NoError(t, err)
	rec, err = store.FindTokenByHash(ctx, hash)
	require.NoError(t, err)
	assert.NotNil(t, rec)
}

func TestSetUserStatusWithAudit_LastAdminProtected(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)

	_, err := store.SetUserStatusWithAudit(ctx, admin.ID, 2, channel.AuditEntry{ActorUserID: admin.ID, Action: "user.status"})
	assert.ErrorIs(t, err, auth.ErrLastAdmin)

	seedManagedUser(t, store, "admin-2", auth.RoleAdmin, 1)
	_, err = store.SetUserStatusWithAudit(ctx, admin.ID, 2, channel.AuditEntry{ActorUserID: admin.ID, Action: "user.status"})
	require.NoError(t, err)

	_, err = store.SetUserStatusWithAudit(ctx, 999, 2, channel.AuditEntry{Action: "user.status"})
	assert.ErrorIs(t, err, auth.ErrUserNotFound)
}

// TestConcurrentAdminMutations_DeadlockRetriedAndLastAdminKept exercises the
// lock-order inversion between the target row lock and guardLastAdmin's admin
// set lock: two transactions demoting different admins can deadlock. The
// retry must turn the aborted victim into a clean ErrLastAdmin (the winner
// already removed one admin), never a raw deadlock error, and exactly one
// active admin must remain. The assertions hold whether or not the deadlock
// actually fires on a given run.
func TestConcurrentAdminMutations_DeadlockRetriedAndLastAdminKept(t *testing.T) {
	ctx := context.Background()

	for round := 0; round < 5; round++ {
		// Fresh schema per round: a survivor from the previous round would
		// raise the active-admin count and let both demotions succeed.
		db := newTestSchema(t)
		store := NewStore(db)
		a := seedManagedUser(t, store, fmt.Sprintf("race-admin-a-%d", round), auth.RoleAdmin, 1)
		b := seedManagedUser(t, store, fmt.Sprintf("race-admin-b-%d", round), auth.RoleAdmin, 1)

		start := make(chan struct{})
		errs := make(chan error, 2)
		demote := func(id int64) {
			<-start
			_, err := store.SetUserRoleWithAudit(ctx, id, auth.RoleUser,
				channel.AuditEntry{ActorUserID: id, Action: "user.role"})
			errs <- err
		}
		go demote(a.ID)
		go demote(b.ID)
		close(start)

		var succeeded, lastAdmin int
		for i := 0; i < 2; i++ {
			err := <-errs
			switch {
			case err == nil:
				succeeded++
			case errors.Is(err, auth.ErrLastAdmin):
				lastAdmin++
			default:
				t.Fatalf("round %d: unexpected error (deadlock not retried?): %v", round, err)
			}
		}
		assert.Equal(t, 1, succeeded, "round %d: exactly one demotion succeeds", round)
		assert.Equal(t, 1, lastAdmin, "round %d: the other is rejected as last admin", round)

		n, err := store.CountAdmins(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1, n, "round %d: one active admin remains", round)
	}
}

func TestUserAuthState(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)
	role, status, err := store.UserAuthState(ctx, admin.ID)
	require.NoError(t, err)
	assert.Equal(t, auth.RoleAdmin, role)
	assert.Equal(t, 1, status)

	// A second admin is required so disabling admin-1 passes the last-admin guard.
	seedManagedUser(t, store, "admin-2", auth.RoleAdmin, 1)
	_, err = store.SetUserStatusWithAudit(ctx, admin.ID, 2, channel.AuditEntry{ActorUserID: admin.ID, Action: "user.status"})
	require.NoError(t, err)
	role, status, err = store.UserAuthState(ctx, admin.ID)
	require.NoError(t, err)
	assert.Equal(t, auth.RoleAdmin, role)
	assert.Equal(t, 2, status, "live status must reflect the disable immediately")

	_, _, err = store.UserAuthState(ctx, 999)
	assert.ErrorIs(t, err, auth.ErrUserNotFound)
}
