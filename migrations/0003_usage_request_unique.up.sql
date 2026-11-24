-- 0003_usage_request_unique: idempotency key for usage writes.
--
-- Batch inserts are retried on timeout, and fallback files are replayed at
-- startup; both paths must tolerate "committed but the response was lost".
-- Partitioned tables require the partition key in every unique constraint,
-- so request_id is paired with created_at. Writes use ON CONFLICT DO NOTHING
-- against this index.

-- Databases written before idempotency existed may already hold duplicate
-- (request_id, created_at) rows from retried batches; CREATE UNIQUE INDEX
-- would fail on them and block startup. Keep the lowest id per key. Rows
-- sharing the key necessarily live in the same partition (created_at is the
-- partition key), so comparing ids is well-defined. This dedup is
-- irreversible; the down migration only drops the index.
DELETE FROM usage_logs a
USING usage_logs b
WHERE a.request_id = b.request_id
  AND a.created_at = b.created_at
  AND a.id > b.id;

CREATE UNIQUE INDEX IF NOT EXISTS idx_usage_logs_request_unique
  ON usage_logs (request_id, created_at);
