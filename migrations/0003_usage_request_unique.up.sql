-- 0003_usage_request_unique: idempotency key for usage writes.
--
-- Batch inserts are retried on timeout, and fallback files are replayed at
-- startup; both paths must tolerate "committed but the response was lost".
-- Partitioned tables require the partition key in every unique constraint,
-- so request_id is paired with created_at. Writes use ON CONFLICT DO NOTHING
-- against this index.

CREATE UNIQUE INDEX IF NOT EXISTS idx_usage_logs_request_unique
  ON usage_logs (request_id, created_at);
