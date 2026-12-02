-- 0007_channel_disabled_reason: remember why a channel went down.
--
-- Cooldown expiry returns a key to the pool, and a channel that went down only
-- because its pool ran dry must come back with it. A channel an admin disabled
-- by hand must never resurrect itself, and neither must one the channel-level
-- auto-disable policy took down. State alone cannot tell these apart: an admin
-- may disable a channel whose keys are all disabled too, so the reason is
-- recorded explicitly instead of inferred.
--
-- Existing disabled rows are backfilled as 'manual', the safe choice: unknown
-- provenance must not grant automatic recovery.

ALTER TABLE channels
  ADD COLUMN disabled_reason TEXT,
  ADD CONSTRAINT channels_disabled_reason_check CHECK (
    disabled_reason IS NULL OR disabled_reason IN ('manual', 'auto', 'keys_exhausted')
  );

UPDATE channels SET disabled_reason = 'manual' WHERE status = 2;

-- The unique constraint on (channel_id, position) already indexes exactly these
-- columns, so this second index only cost writes and storage.
DROP INDEX IF EXISTS idx_channel_keys_channel;
