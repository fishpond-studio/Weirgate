package auth

import (
	"errors"
	"time"
)

// ErrLastAdmin guards against removing the last active admin.
var ErrLastAdmin = errors.New("cannot remove the last active admin")

// UserInfo is the management view of a user.
type UserInfo struct {
	ID          int64
	Name        string
	Email       string
	Role        int
	Status      int
	CreatedAt   time.Time
	LastLoginAt *time.Time
}

// UserFilter narrows a user listing.
type UserFilter struct {
	Role   *int
	Status *int
	Page   int
	Size   int
}

// Limit returns the effective page size.
func (f UserFilter) Limit() int {
	if f.Size <= 0 || f.Size > 100 {
		return 50
	}
	return f.Size
}

// Offset returns the row offset for the requested page.
func (f UserFilter) Offset() int {
	if f.Page <= 1 {
		return 0
	}
	return (f.Page - 1) * f.Limit()
}
