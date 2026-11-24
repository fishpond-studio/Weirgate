package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func deadlockErr() error {
	return fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: pgDeadlockDetected, Message: "deadlock detected"})
}

func TestRetryOnDeadlock_RetriesVictimThenSucceeds(t *testing.T) {
	calls := 0
	err := retryOnDeadlock(context.Background(), func() error {
		calls++
		if calls <= deadlockRetries {
			return deadlockErr()
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, deadlockRetries+1, calls)
}

func TestRetryOnDeadlock_StopsAfterBudget(t *testing.T) {
	calls := 0
	err := retryOnDeadlock(context.Background(), func() error {
		calls++
		return deadlockErr()
	})
	assert.Error(t, err)
	assert.True(t, isDeadlock(err))
	assert.Equal(t, deadlockRetries+1, calls, "initial attempt plus bounded retries")
}

func TestRetryOnDeadlock_NonDeadlockNotRetried(t *testing.T) {
	calls := 0
	sentinel := errors.New("unique violation")
	err := retryOnDeadlock(context.Background(), func() error {
		calls++
		return sentinel
	})
	assert.ErrorIs(t, err, sentinel)
	assert.Equal(t, 1, calls)
}

func TestRetryOnDeadlock_OtherPgErrorNotRetried(t *testing.T) {
	calls := 0
	err := retryOnDeadlock(context.Background(), func() error {
		calls++
		return &pgconn.PgError{Code: "23505", Message: "unique_violation"}
	})
	assert.Error(t, err)
	assert.Equal(t, 1, calls)
}

func TestRetryOnDeadlock_CanceledContextStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	err := retryOnDeadlock(ctx, func() error {
		calls++
		return deadlockErr()
	})
	assert.Error(t, err)
	assert.Equal(t, 1, calls)
}

func TestIsDeadlock(t *testing.T) {
	assert.True(t, isDeadlock(deadlockErr()))
	assert.True(t, isDeadlock(&pgconn.PgError{Code: pgDeadlockDetected}))
	assert.False(t, isDeadlock(&pgconn.PgError{Code: "40001"}))
	assert.False(t, isDeadlock(errors.New("plain")))
	assert.False(t, isDeadlock(nil))
}
