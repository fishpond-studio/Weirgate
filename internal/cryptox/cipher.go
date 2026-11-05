// Package cryptox wraps the primitives used to protect stored secrets:
// AES-256-GCM for channel API keys and SHA-256 for user tokens.
package cryptox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
)

// KeySize is the required key length for AES-256.
const KeySize = 32

// TokenPrefix is prepended to generated API tokens.
const TokenPrefix = "sk-"

var (
	// ErrCiphertextTooShort means the stored blob is malformed.
	ErrCiphertextTooShort = errors.New("ciphertext too short")
	// ErrInvalidKey means the provided key has the wrong length.
	ErrInvalidKey = fmt.Errorf("key must be %d bytes", KeySize)
)

// Cipher encrypts and decrypts channel API keys with AES-256-GCM.
//
// The stored layout is nonce(12B) || ciphertext || tag(16B), which is what
// Seal returns when the destination slice is the nonce itself.
type Cipher struct {
	aead cipher.AEAD
}

// NewCipher builds a Cipher from a 32-byte key.
func NewCipher(key []byte) (*Cipher, error) {
	if len(key) != KeySize {
		return nil, ErrInvalidKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Cipher{aead: aead}, nil
}

// Encrypt seals plaintext under a fresh nonce.
func (c *Cipher) Encrypt(plaintext string) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return c.aead.Seal(nonce, nonce, []byte(plaintext), nil), nil
}

// Decrypt opens a blob produced by Encrypt.
func (c *Cipher) Decrypt(data []byte) (string, error) {
	ns := c.aead.NonceSize()
	if len(data) < ns {
		return "", ErrCiphertextTooShort
	}
	nonce, ct := data[:ns], data[ns:]
	plain, err := c.aead.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// ParseHexKey decodes a 64-character hex string into a 32-byte key.
func ParseHexKey(s string) ([]byte, error) {
	key, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("decode hex key: %w", err)
	}
	if len(key) != KeySize {
		return nil, ErrInvalidKey
	}
	return key, nil
}

// HashToken returns the hex SHA-256 of a plaintext token.
//
// Tokens are 256-bit random values, so a fast hash is appropriate: bcrypt
// would add tens of milliseconds to every authenticated request.
func HashToken(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

// GenerateToken returns a new "sk-" prefixed token and its hash.
// The plaintext must only be shown once and never persisted or logged.
func GenerateToken() (plain, hash string, err error) {
	b := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", "", err
	}
	plain = TokenPrefix + hex.EncodeToString(b)
	return plain, HashToken(plain), nil
}

// SecureCompare compares two secrets in constant time.
func SecureCompare(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
