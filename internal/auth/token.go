package auth

import (
	"errors"
	"time"
)

// Management-surface sentinel errors.
var (
	ErrTokenNotFound = errors.New("token not found")
	ErrUserNotFound  = errors.New("user not found")
)

// TokenInfo is the management view of a token. It never carries the hash
// or the plaintext key.
type TokenInfo struct {
	ID        int64
	UserID    int64
	Name      string
	Status    int
	ExpiresAt *time.Time
	CreatedAt time.Time
	// DailyTokenLimit caps prompt+completion tokens per UTC day. 0 means
	// unlimited.
	DailyTokenLimit int64
}
