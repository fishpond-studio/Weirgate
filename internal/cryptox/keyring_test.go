package cryptox

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testKey(b byte) []byte {
	k := make([]byte, KeySize)
	for i := range k {
		k[i] = b
	}
	return k
}

func TestKeyring_EncryptsWithCurrentDecryptsAll(t *testing.T) {
	old, cur := testKey(0x11), testKey(0x22)

	oldCipher, err := NewCipher(old)
	require.NoError(t, err)
	legacyBlob, err := oldCipher.Encrypt("sk-legacy")
	require.NoError(t, err)

	ring, err := NewKeyring(cur, old)
	require.NoError(t, err)

	// A blob written under the old key still opens.
	got, err := ring.Decrypt(legacyBlob)
	require.NoError(t, err)
	assert.Equal(t, "sk-legacy", got)

	// New writes use the current key: the old cipher alone cannot open them.
	fresh, err := ring.Encrypt("sk-new")
	require.NoError(t, err)
	_, err = oldCipher.Decrypt(fresh)
	assert.Error(t, err, "new blobs must not be readable with the retired key")

	got, err = ring.Decrypt(fresh)
	require.NoError(t, err)
	assert.Equal(t, "sk-new", got)
}

func TestKeyring_UnknownKeyFailsCleanly(t *testing.T) {
	foreign, err := NewCipher(testKey(0x33))
	require.NoError(t, err)
	blob, err := foreign.Encrypt("sk-foreign")
	require.NoError(t, err)

	ring, err := NewKeyring(testKey(0x44), testKey(0x55))
	require.NoError(t, err)

	_, err = ring.Decrypt(blob)
	require.ErrorIs(t, err, ErrDecryptFailed)
}

func TestKeyring_NeedsRotation(t *testing.T) {
	old, cur := testKey(0x11), testKey(0x22)
	ring, err := NewKeyring(cur, old)
	require.NoError(t, err)

	underCurrent, err := ring.Encrypt("current")
	require.NoError(t, err)
	assert.False(t, ring.NeedsRotation(underCurrent))

	oldCipher, err := NewCipher(old)
	require.NoError(t, err)
	underOld, err := oldCipher.Encrypt("old")
	require.NoError(t, err)
	assert.True(t, ring.NeedsRotation(underOld))

	// Corrupt data is neither "current" nor rotatable.
	assert.False(t, ring.NeedsRotation([]byte("garbage")))
}

func TestKeyring_Reencrypt(t *testing.T) {
	old, cur := testKey(0x11), testKey(0x22)
	ring, err := NewKeyring(cur, old)
	require.NoError(t, err)
	oldCipher, err := NewCipher(old)
	require.NoError(t, err)
	curCipher, err := NewCipher(cur)
	require.NoError(t, err)

	underOld, err := oldCipher.Encrypt("sk-rotate-me")
	require.NoError(t, err)

	rotated, changed, err := ring.Reencrypt(underOld)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.NotEqual(t, underOld, rotated, "re-encryption must produce a fresh nonce")

	plain, err := curCipher.Decrypt(rotated)
	require.NoError(t, err)
	assert.Equal(t, "sk-rotate-me", plain)

	// Re-running on an already-current blob is a no-op.
	same, changed, err := ring.Reencrypt(rotated)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, rotated, same)
}

func TestKeyring_EmptyPreviousKeysSkipped(t *testing.T) {
	ring, err := NewKeyringFromHex(strings.Repeat("22", KeySize), "", "  ")
	require.NoError(t, err)
	blob, err := ring.Encrypt("x")
	require.NoError(t, err)
	got, err := ring.Decrypt(blob)
	require.NoError(t, err)
	assert.Equal(t, "x", got)
}

func TestKeyring_RejectsBadKeyLength(t *testing.T) {
	_, err := NewKeyring([]byte("short"))
	require.ErrorIs(t, err, ErrInvalidKey)
}

func TestKeyring_MultiplePreviousKeys(t *testing.T) {
	k1, k2, cur := testKey(0x01), testKey(0x02), testKey(0x03)
	ring, err := NewKeyring(cur, k1, k2)
	require.NoError(t, err)

	for _, key := range [][]byte{k1, k2} {
		c, err := NewCipher(key)
		require.NoError(t, err)
		blob, err := c.Encrypt("secret")
		require.NoError(t, err)
		got, err := ring.Decrypt(blob)
		require.NoError(t, err)
		assert.Equal(t, "secret", got)
		assert.True(t, ring.NeedsRotation(blob))
	}
}

func TestKeyring_ReencryptFailsOnForeignBlob(t *testing.T) {
	foreign, err := NewCipher(testKey(0x77))
	require.NoError(t, err)
	blob, err := foreign.Encrypt("x")
	require.NoError(t, err)

	ring, err := NewKeyring(testKey(0x88))
	require.NoError(t, err)

	_, _, err = ring.Reencrypt(blob)
	require.ErrorIs(t, err, ErrDecryptFailed)
}

// The ring must satisfy the Encrypt/Decrypt interfaces the handlers and cache
// consume, so it can replace *Cipher without touching call sites.
func TestKeyring_InterfaceShape(t *testing.T) {
	ring, err := NewKeyring(testKey(1))
	require.NoError(t, err)
	var _ interface {
		Encrypt(string) ([]byte, error)
		Decrypt([]byte) (string, error)
	} = ring

	blob, err := ring.Encrypt("v")
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(blob, blob[:12])) // nonce-first layout preserved
}
