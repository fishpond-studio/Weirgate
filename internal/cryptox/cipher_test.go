package cryptox

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCipherRoundTrip(t *testing.T) {
	key := bytes.Repeat([]byte{7}, KeySize)
	c, err := NewCipher(key)
	require.NoError(t, err)

	plain := "sk-upstream-secret-value"
	enc, err := c.Encrypt(plain)
	require.NoError(t, err)
	require.NotContains(t, string(enc), plain, "ciphertext must not leak plaintext")

	got, err := c.Decrypt(enc)
	require.NoError(t, err)
	assert.Equal(t, plain, got)
}

func TestCipherUniqueNonces(t *testing.T) {
	key := bytes.Repeat([]byte{9}, KeySize)
	c, err := NewCipher(key)
	require.NoError(t, err)

	a, err := c.Encrypt("same")
	require.NoError(t, err)
	b, err := c.Encrypt("same")
	require.NoError(t, err)
	assert.NotEqual(t, a, b, "same plaintext must produce different ciphertext")
}

func TestCipherRejectsTamperedData(t *testing.T) {
	key := bytes.Repeat([]byte{1}, KeySize)
	c, err := NewCipher(key)
	require.NoError(t, err)

	enc, err := c.Encrypt("secret")
	require.NoError(t, err)
	enc[len(enc)-1] ^= 0xff

	_, err = c.Decrypt(enc)
	require.Error(t, err)
}

func TestCipherRejectsShortInput(t *testing.T) {
	c, err := NewCipher(bytes.Repeat([]byte{1}, KeySize))
	require.NoError(t, err)

	_, err = c.Decrypt([]byte{1, 2, 3})
	require.ErrorIs(t, err, ErrCiphertextTooShort)
}

func TestNewCipherRejectsWrongKeySize(t *testing.T) {
	_, err := NewCipher([]byte{1, 2, 3})
	require.ErrorIs(t, err, ErrInvalidKey)
}

func TestParseHexKey(t *testing.T) {
	valid := strings.Repeat("ab", KeySize)
	key, err := ParseHexKey(valid)
	require.NoError(t, err)
	assert.Len(t, key, KeySize)

	_, err = ParseHexKey("abc")
	require.Error(t, err)

	_, err = ParseHexKey(strings.Repeat("zz", KeySize))
	require.Error(t, err)
}

func TestGenerateToken(t *testing.T) {
	plain, hash, err := GenerateToken()
	require.NoError(t, err)

	assert.True(t, strings.HasPrefix(plain, TokenPrefix))
	assert.Equal(t, HashToken(plain), hash)
	assert.Len(t, hash, 64)

	plain2, _, err := GenerateToken()
	require.NoError(t, err)
	assert.NotEqual(t, plain, plain2)
}

func TestHashTokenIsStable(t *testing.T) {
	assert.Equal(t, HashToken("sk-abc"), HashToken("sk-abc"))
	assert.NotEqual(t, HashToken("sk-abc"), HashToken("sk-abd"))
}

func TestSecureCompare(t *testing.T) {
	assert.True(t, SecureCompare("abc", "abc"))
	assert.False(t, SecureCompare("abc", "abd"))
	assert.False(t, SecureCompare("abc", "ab"))
}
