package cryptox

import (
	"errors"
	"fmt"
	"strings"
)

// Keyring holds the current encryption key plus older keys that are kept only
// for decryption while a rotation is in progress.
//
// Why try-each-key instead of a version prefix: the stored blobs predate any
// version marker and begin with a random 12-byte nonce, so a prefix byte would
// be indistinguishable from nonce data (a 1/256 chance of misreading an old
// blob). AES-GCM authenticates the ciphertext, so attempting a key that does
// not match fails cleanly with a tag error; with a handful of keys the cost is
// negligible and there is no format change to get wrong.
//
// Encrypt always uses the current key. Rotation is therefore: add the old key
// as Previous, restart, run the re-encrypt command, then drop the old key.
type Keyring struct {
	current  *Cipher
	previous []*Cipher
}

// NewKeyring builds a Keyring. The current key is used for encryption; the
// previous keys are tried only when decryption with the current one fails.
func NewKeyring(currentKey []byte, previousKeys ...[]byte) (*Keyring, error) {
	current, err := NewCipher(currentKey)
	if err != nil {
		return nil, fmt.Errorf("current key: %w", err)
	}
	k := &Keyring{current: current}
	for i, key := range previousKeys {
		if len(key) == 0 {
			continue
		}
		c, err := NewCipher(key)
		if err != nil {
			return nil, fmt.Errorf("previous key %d: %w", i+1, err)
		}
		k.previous = append(k.previous, c)
	}
	return k, nil
}

// NewKeyringFromHex is NewKeyring for hex-decoded keys.
func NewKeyringFromHex(currentHex string, previousHex ...string) (*Keyring, error) {
	current, err := ParseHexKey(currentHex)
	if err != nil {
		return nil, err
	}
	previous := make([][]byte, 0, len(previousHex))
	for _, h := range previousHex {
		// A blank entry is "not configured", not a malformed key: config env
		// vars often come through whitespace-only. Treat it as absent.
		if strings.TrimSpace(h) == "" {
			continue
		}
		key, err := ParseHexKey(h)
		if err != nil {
			return nil, err
		}
		previous = append(previous, key)
	}
	return NewKeyring(current, previous...)
}

// Encrypt seals plaintext under the current key.
func (k *Keyring) Encrypt(plaintext string) ([]byte, error) {
	return k.current.Encrypt(plaintext)
}

// Decrypt opens a blob, trying the current key first and then each previous
// key. It returns the first decryption that authenticates.
func (k *Keyring) Decrypt(data []byte) (string, error) {
	if plain, err := k.current.Decrypt(data); err == nil {
		return plain, nil
	}
	for _, c := range k.previous {
		if plain, err := c.Decrypt(data); err == nil {
			return plain, nil
		}
	}
	return "", ErrDecryptFailed
}

// ErrDecryptFailed means no key in the ring could open the blob: either the
// data is corrupt or it was encrypted under a key that was dropped too early.
var ErrDecryptFailed = errors.New("decrypt failed: no key in the ring matches")

// NeedsRotation reports whether the blob was opened by a previous key rather
// than the current one, i.e. it still has to be re-encrypted.
func (k *Keyring) NeedsRotation(data []byte) bool {
	if _, err := k.current.Decrypt(data); err == nil {
		return false
	}
	for _, c := range k.previous {
		if _, err := c.Decrypt(data); err == nil {
			return true
		}
	}
	return false
}

// Reencrypt opens a blob with whichever key matches and seals it under the
// current key. It returns the new blob and whether a change was needed.
func (k *Keyring) Reencrypt(data []byte) ([]byte, bool, error) {
	if _, err := k.current.Decrypt(data); err == nil {
		return data, false, nil
	}
	for _, c := range k.previous {
		plain, err := c.Decrypt(data)
		if err != nil {
			continue
		}
		sealed, err := k.current.Encrypt(plain)
		if err != nil {
			return nil, false, err
		}
		return sealed, true, nil
	}
	return nil, false, ErrDecryptFailed
}
