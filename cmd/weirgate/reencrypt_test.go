package main

import (
	"bytes"
	"context"
	"log/slog"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/fishpond-studio/Weirgate/internal/store/postgres"
)

// fakeSecretStore simulates the encrypted rows of a database and lets a test
// hook UpdateEncryptedSecret to inject concurrent writes from other replicas.
type fakeSecretStore struct {
	rows map[string][]byte
	ids  map[string]int64
	// onCAS, when non-nil, runs inside UpdateEncryptedSecret before the CAS
	// check and returns whether to proceed with the normal CAS write.
	onCAS func(s *fakeSecretStore, sec postgres.EncryptedSecret) bool
	// extraOnRescan, when non-nil, adds rows on subsequent AllEncryptedSecrets
	// calls (simulating an insert after the initial snapshot).
	allCalls      int
	extraOnRescan []postgres.EncryptedSecret
}

func keyOf(sec postgres.EncryptedSecret) string {
	return sec.Table + "." + sec.Column + "/" + strconv.FormatInt(sec.ID, 10)
}

func newFakeSecretStore(sec postgres.EncryptedSecret) *fakeSecretStore {
	return &fakeSecretStore{
		rows: map[string][]byte{keyOf(sec): sec.Blob},
		ids:  map[string]int64{keyOf(sec): sec.ID},
	}
}

func (s *fakeSecretStore) AllEncryptedSecrets(_ context.Context) ([]postgres.EncryptedSecret, error) {
	s.allCalls++
	out := make([]postgres.EncryptedSecret, 0, len(s.rows))
	for k, id := range s.ids {
		if blob, ok := s.rows[k]; ok {
			out = append(out, postgres.EncryptedSecret{Table: "channel_keys", Column: "key_enc", ID: id, Blob: blob})
		}
	}
	if s.allCalls > 1 {
		out = append(out, s.extraOnRescan...)
	}
	return out, nil
}

func (s *fakeSecretStore) FindEncryptedSecret(_ context.Context, sec postgres.EncryptedSecret) ([]byte, bool, error) {
	blob, ok := s.rows[keyOf(sec)]
	return blob, ok, nil
}

func (s *fakeSecretStore) UpdateEncryptedSecret(_ context.Context, sec postgres.EncryptedSecret, rotated []byte) (bool, error) {
	if s.onCAS != nil && !s.onCAS(s, sec) {
		return false, nil
	}
	k := keyOf(sec)
	cur, ok := s.rows[k]
	if !ok || !bytes.Equal(cur, sec.Blob) {
		return false, nil
	}
	s.rows[k] = rotated
	return true, nil
}

func testRotationKeys(t *testing.T) ([]byte, []byte, *cryptox.Cipher, *cryptox.Cipher, *cryptox.Keyring) {
	t.Helper()
	oldKey := make([]byte, cryptox.KeySize)
	newKey := make([]byte, cryptox.KeySize)
	for i := range oldKey {
		oldKey[i] = 0x11
		newKey[i] = 0x22
	}
	cOld, err := cryptox.NewCipher(oldKey)
	require.NoError(t, err)
	cNew, err := cryptox.NewCipher(newKey)
	require.NoError(t, err)
	ring, err := cryptox.NewKeyring(newKey, oldKey)
	require.NoError(t, err)
	return oldKey, newKey, cOld, cNew, ring
}

// A CAS miss caused by an old-key replica (still on key A during a rolling
// restart) must be re-read and rewritten to key B, not assumed to be current.
func TestReencryptSecrets_RetriesOldKeyConcurrentWrite(t *testing.T) {
	_, _, cOld, cNew, ring := testRotationKeys(t)
	b0, err := cOld.Encrypt("sk-v0")
	require.NoError(t, err)
	store := newFakeSecretStore(postgres.EncryptedSecret{Table: "channel_keys", Column: "key_enc", ID: 1, Blob: b0})

	injected := false
	store.onCAS = func(s *fakeSecretStore, sec postgres.EncryptedSecret) bool {
		if !injected {
			injected = true
			// Old replica writes a brand-new secret still sealed under key A.
			written, err := cOld.Encrypt("sk-from-old-replica")
			require.NoError(t, err)
			s.rows[keyOf(sec)] = written
			return false // let normal CAS run, which will now miss
		}
		return true
	}

	require.NoError(t, reencryptSecrets(context.Background(), store, ring, discardLogger()))

	finalBlob := store.rows["channel_keys.key_enc/1"]
	plain, err := cNew.Decrypt(finalBlob)
	require.NoError(t, err, "final blob must open with the new key alone")
	assert.Equal(t, "sk-from-old-replica", plain, "the concurrent plaintext must be preserved, not reverted")
}

// A CAS miss where the admin (already on key B) wrote a new value must keep
// the admin's value untouched and report success.
func TestReencryptSecrets_ConcurrentCurrentKeyWriteKept(t *testing.T) {
	_, _, cOld, cNew, ring := testRotationKeys(t)
	b0, err := cOld.Encrypt("sk-v0")
	require.NoError(t, err)
	adminBlob, err := cNew.Encrypt("sk-admin-edit")
	require.NoError(t, err)
	store := newFakeSecretStore(postgres.EncryptedSecret{Table: "channel_keys", Column: "key_enc", ID: 1, Blob: b0})

	injected := false
	store.onCAS = func(s *fakeSecretStore, sec postgres.EncryptedSecret) bool {
		if !injected {
			injected = true
			s.rows[keyOf(sec)] = adminBlob
			return false
		}
		return true
	}

	require.NoError(t, reencryptSecrets(context.Background(), store, ring, discardLogger()))
	plain, err := cNew.Decrypt(store.rows["channel_keys.key_enc/1"])
	require.NoError(t, err)
	assert.Equal(t, "sk-admin-edit", plain)
}

// Persistent write churn must fail with a non-zero error so the operator never
// removes PREVIOUS on a partial rotation.
func TestReencryptSecrets_ContinuousChurnFails(t *testing.T) {
	_, _, cOld, _, ring := testRotationKeys(t)
	b0, err := cOld.Encrypt("sk-v0")
	require.NoError(t, err)
	store := newFakeSecretStore(postgres.EncryptedSecret{Table: "channel_keys", Column: "key_enc", ID: 1, Blob: b0})

	store.onCAS = func(s *fakeSecretStore, sec postgres.EncryptedSecret) bool {
		written, err := cOld.Encrypt("sk-race")
		require.NoError(t, err)
		s.rows[keyOf(sec)] = written
		return false
	}

	err = reencryptSecrets(context.Background(), store, ring, discardLogger())
	require.Error(t, err, "unresolved concurrent old-key writes must fail the command")
}

// Rows removed or cleared during a CAS race are counted as changed_during
// rather than already_current, while still exiting cleanly.
func TestReencryptSecrets_DeletedRowCountsAsChangedDuring(t *testing.T) {
	_, _, cOld, _, ring := testRotationKeys(t)
	b0, err := cOld.Encrypt("sk-v0")
	require.NoError(t, err)
	store := newFakeSecretStore(postgres.EncryptedSecret{Table: "channel_keys", Column: "key_enc", ID: 1, Blob: b0})
	store.onCAS = func(s *fakeSecretStore, sec postgres.EncryptedSecret) bool {
		delete(s.rows, keyOf(sec))
		return false
	}

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	require.NoError(t, reencryptSecrets(context.Background(), store, ring, logger))

	out := logs.String()
	assert.Contains(t, out, "changed_during=1")
	assert.Contains(t, out, "already_current=0")
}

// Rows inserted after the initial snapshot are caught by the verification
// sweep and produce a non-zero result rather than silent success.
func TestReencryptSecrets_VerificationCatchesLateInsert(t *testing.T) {
	_, _, cOld, _, ring := testRotationKeys(t)
	b0, err := cOld.Encrypt("sk-v0")
	require.NoError(t, err)
	store := newFakeSecretStore(postgres.EncryptedSecret{Table: "channel_keys", Column: "key_enc", ID: 1, Blob: b0})

	late, err := cOld.Encrypt("sk-inserted-after-snapshot")
	require.NoError(t, err)
	store.extraOnRescan = []postgres.EncryptedSecret{
		{Table: "channel_keys", Column: "key_enc", ID: 99, Blob: late},
	}

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	err = reencryptSecrets(context.Background(), store, ring, logger)
	require.Error(t, err, "leftover old-key rows found by verification scan must fail the command")
	out := logs.String()
	assert.Contains(t, out, "table=channel_keys")
	assert.Contains(t, out, "column=key_enc")
	assert.Contains(t, out, "id=99")
}
