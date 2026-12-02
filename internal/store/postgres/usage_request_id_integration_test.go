package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fishpond-studio/Weirgate/internal/usage"
)

// Documents the hazard behind issue #28: the idempotency index is
// (request_id, created_at), so records sharing an empty request id and a
// microsecond timestamp are indistinguishable and ON CONFLICT DO NOTHING
// drops all but one. Relay now mints ids so this cannot happen on the request
// path; the test pins the store behavior so a future writer that forgets the
// id has a named failure to find.
func TestInsertUsageLogs_EmptyRequestIDSameInstantCollapses(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	instant := time.Now().UTC()
	batch := []usage.Record{
		{RequestID: "", UserID: 1, EntryProtocol: "openai", Kind: "chat", Model: "m", StatusCode: 200, CreatedAt: instant},
		{RequestID: "", UserID: 2, EntryProtocol: "openai", Kind: "chat", Model: "m", StatusCode: 200, CreatedAt: instant},
	}
	require.NoError(t, store.InsertUsageLogs(ctx, batch))

	var n int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs`).Scan(&n))
	assert.EqualValues(t, 1, n,
		"empty request ids collapse on the (request_id, created_at) index — this is why relay must mint ids")
}

// With distinct ids the same instant is safe: both rows survive.
func TestInsertUsageLogs_UniqueRequestIDsSameInstantBothPersist(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	instant := time.Now().UTC()
	batch := []usage.Record{
		{RequestID: uuid.NewString(), UserID: 1, EntryProtocol: "openai", Kind: "chat", Model: "m", StatusCode: 200, CreatedAt: instant},
		{RequestID: uuid.NewString(), UserID: 2, EntryProtocol: "openai", Kind: "chat", Model: "m", StatusCode: 200, CreatedAt: instant},
		{RequestID: uuid.NewString(), UserID: 1, EntryProtocol: "openai", Kind: "chat", Model: "m", StatusCode: 200, CreatedAt: instant},
		{RequestID: uuid.NewString(), UserID: 2, EntryProtocol: "openai", Kind: "chat", Model: "m", StatusCode: 502, CreatedAt: instant},
	}
	require.NoError(t, store.InsertUsageLogs(ctx, batch))

	var n int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs`).Scan(&n))
	assert.EqualValues(t, 4, n, "distinct ids keep every row even at an identical timestamp")
}

// Retrying the same batch must stay idempotent — the property the index exists
// for. Minting ids per request (not per attempt) preserves it.
func TestInsertUsageLogs_RetrySameBatchIsIdempotent(t *testing.T) {
	db := newTestSchema(t)
	store := NewStore(db)
	ctx := context.Background()

	instant := time.Now().UTC()
	batch := []usage.Record{
		{RequestID: uuid.NewString(), UserID: 1, EntryProtocol: "openai", Kind: "chat", Model: "m", StatusCode: 200, CreatedAt: instant},
		{RequestID: uuid.NewString(), UserID: 2, EntryProtocol: "openai", Kind: "chat", Model: "m", StatusCode: 200, CreatedAt: instant},
	}
	require.NoError(t, store.InsertUsageLogs(ctx, batch))
	require.NoError(t, store.InsertUsageLogs(ctx, batch))

	var n int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usage_logs`).Scan(&n))
	assert.EqualValues(t, 2, n, "a retried batch must not double-count")
}
