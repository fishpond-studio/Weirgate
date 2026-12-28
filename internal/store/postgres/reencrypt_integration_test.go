package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
)

func testKeyBytes(b byte) []byte {
	k := make([]byte, cryptox.KeySize)
	for i := range k {
		k[i] = b
	}
	return k
}

// TestAllEncryptedSecrets_FindsEveryColumn seeds one row per ciphertext column
// and asserts the rotation sweep sees all three. (channels.api_key_enc was
// dropped by migration 0006; its data lives in channel_keys now.)
func TestAllEncryptedSecrets_FindsEveryColumn(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	oldCipher, err := cryptox.NewCipher(testKeyBytes(0x11))
	require.NoError(t, err)

	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)

	encProxy, err := oldCipher.Encrypt("http://proxy.internal:3128")
	require.NoError(t, err)
	encQuota, err := oldCipher.Encrypt("quota-secret")
	require.NoError(t, err)
	encPrimary, err := oldCipher.Encrypt("sk-primary-key")
	require.NoError(t, err)

	// Channel with proxy and quota key set, primary key via channel_keys.
	created, err := store.CreateChannel(ctx, channel.CreateParams{
		OwnerID: admin.ID, Name: "rot", Type: "openai", BaseURL: "https://api.example.com/v1",
		Keys:   []channel.KeyChange{{KeyEncrypted: encPrimary, Weight: 1}},
		Models: []string{"m"}, Status: channel.StatusEnabled,
		ProxyURLEnc: encProxy, QuotaKeyEnc: encQuota,
		Audit: channel.AuditEntry{ActorUserID: admin.ID, Action: "channel.create"},
	})
	require.NoError(t, err)
	_ = created

	secrets, err := store.AllEncryptedSecrets(ctx)
	require.NoError(t, err)

	byTarget := map[string][]int64{}
	for _, s := range secrets {
		byTarget[s.Table+"."+s.Column] = append(byTarget[s.Table+"."+s.Column], s.ID)
	}
	assert.Len(t, byTarget["channels.proxy_url_enc"], 1)
	assert.Len(t, byTarget["channels.quota_key_enc"], 1)
	assert.NotEmpty(t, byTarget["channel_keys.key_enc"], "key pool must be rotated")

	// Every blob must be openable with the old key before rotation.
	for _, s := range secrets {
		_, err := oldCipher.Decrypt(s.Blob)
		require.NoError(t, err, "%s.%s should hold a well-formed old-key blob", s.Table, s.Column)
	}
}

// TestUpdateEncryptedSecret_RejectsUnknownTarget guards the SQL-interpolation
// allow-list.
func TestUpdateEncryptedSecret_RejectsUnknownTarget(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)

	_, err := store.UpdateEncryptedSecret(context.Background(),
		EncryptedSecret{Table: "users", Column: "email", ID: 1}, []byte("x"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown secret column")
}

// TestKeyRotation_EndToEnd walks the documented rotation: write under key A,
// start a keyring with B as current and A as previous, re-encrypt every blob,
// then confirm only B can open them and the ring reports no remaining work.
func TestKeyRotation_EndToEnd(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	keyA, keyB := testKeyBytes(0x11), testKeyBytes(0x22)
	cipherA, err := cryptox.NewCipher(keyA)
	require.NoError(t, err)

	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)
	primary, err := cipherA.Encrypt("sk-primary")
	require.NoError(t, err)
	_, err = store.CreateChannel(ctx, channel.CreateParams{
		OwnerID: admin.ID, Name: "rot", Type: "openai", BaseURL: "https://api.example.com/v1",
		Keys:   []channel.KeyChange{{KeyEncrypted: primary, Weight: 1}},
		Models: []string{"m"}, Status: channel.StatusEnabled,
		Audit: channel.AuditEntry{ActorUserID: admin.ID, Action: "channel.create"},
	})
	require.NoError(t, err)

	ring, err := cryptox.NewKeyring(keyB, keyA)
	require.NoError(t, err)

	secrets, err := store.AllEncryptedSecrets(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, secrets)

	var rotated int
	for _, s := range secrets {
		next, changed, err := ring.Reencrypt(s.Blob)
		require.NoError(t, err)
		if !changed {
			continue
		}
		updated, err := store.UpdateEncryptedSecret(ctx, s, next)
		require.NoError(t, err)
		require.True(t, updated, "the sweep read the row itself, so the swap must apply")
		rotated++
	}
	assert.Greater(t, rotated, 0, "at least the primary key must have been rewritten")

	// After rotation every blob opens with B alone; the ring needs no more work.
	cipherB, err := cryptox.NewCipher(keyB)
	require.NoError(t, err)
	after, err := store.AllEncryptedSecrets(ctx)
	require.NoError(t, err)
	for _, s := range after {
		_, err := cipherB.Decrypt(s.Blob)
		require.NoError(t, err, "%s.%s must now be readable with the new key alone", s.Table, s.Column)
		_, changed, err := ring.Reencrypt(s.Blob)
		require.NoError(t, err)
		assert.False(t, changed, "no blob may still need rewriting after a clean sweep")
	}

	// The old key alone can no longer read the rewritten primary key.
	_, err = cipherA.Decrypt(after[0].Blob)
	assert.Error(t, err)
}

// TestUpdateEncryptedSecret_CompareAndSwap pins the optimistic lock: a sweep
// that read a row, then lost it to an admin edit, must not overwrite the newer
// value. This is the case that silently reverted a freshly saved key.
func TestUpdateEncryptedSecret_CompareAndSwap(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	key := testKeyBytes(0x33)
	cipher, err := cryptox.NewCipher(key)
	require.NoError(t, err)

	admin := seedManagedUser(t, store, "admin-1", auth.RoleAdmin, 1)
	primary, err := cipher.Encrypt("sk-original")
	require.NoError(t, err)
	_, err = store.CreateChannel(ctx, channel.CreateParams{
		OwnerID: admin.ID, Name: "cas", Type: "openai", BaseURL: "https://api.example.com/v1",
		Keys:   []channel.KeyChange{{KeyEncrypted: primary, Weight: 1}},
		Models: []string{"m"}, Status: channel.StatusEnabled,
		Audit: channel.AuditEntry{ActorUserID: admin.ID, Action: "channel.create"},
	})
	require.NoError(t, err)

	// The sweep reads the current blob.
	secrets, err := store.AllEncryptedSecrets(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, secrets)
	target := secrets[0]

	// The admin saves a new secret while the sweep is in flight.
	newBlob, err := cipher.Encrypt("sk-NEW-upstream-key")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx,
		`UPDATE channel_keys SET key_enc = $2 WHERE id = $1`, target.ID, newBlob)
	require.NoError(t, err)

	// The sweep tries to write back its stale re-encryption.
	staleBlob, err := cipher.Encrypt("sk-original")
	require.NoError(t, err)
	updated, err := store.UpdateEncryptedSecret(ctx, target, staleBlob)
	require.NoError(t, err)
	assert.False(t, updated, "a row changed since the read must not be overwritten")

	var stored []byte
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT key_enc FROM channel_keys WHERE id = $1`, target.ID).Scan(&stored))
	plain, err := cipher.Decrypt(stored)
	require.NoError(t, err)
	assert.Equal(t, "sk-NEW-upstream-key", plain, "the admin's newer key must survive")
}

func TestFindEncryptedSecret(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	cipher, err := cryptox.NewCipher(testKeyBytes(0x44))
	require.NoError(t, err)
	admin := seedManagedUser(t, store, "admin-find", auth.RoleAdmin, 1)
	blob, err := cipher.Encrypt("sk-secret")
	require.NoError(t, err)
	_, err = store.CreateChannel(ctx, channel.CreateParams{
		OwnerID: admin.ID, Name: "find-me", Type: "openai", BaseURL: "https://api.example.com/v1",
		Keys:   []channel.KeyChange{{KeyEncrypted: blob, Weight: 1}},
		Models: []string{"m"}, Status: channel.StatusEnabled,
		Audit: channel.AuditEntry{ActorUserID: admin.ID, Action: "channel.create"},
	})
	require.NoError(t, err)

	secrets, err := store.AllEncryptedSecrets(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, secrets)
	target := secrets[0]

	got, found, err := store.FindEncryptedSecret(ctx, target)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, blob, got)

	// A row id that does not exist reports found=false rather than an error.
	_, found, err = store.FindEncryptedSecret(ctx, EncryptedSecret{
		Table: target.Table, Column: target.Column, ID: target.ID + 999999,
	})
	require.NoError(t, err)
	assert.False(t, found)

	// Unknown targets are refused by the allow-list.
	_, _, err = store.FindEncryptedSecret(ctx, EncryptedSecret{Table: "users", Column: "email", ID: 1})
	require.Error(t, err)
}
