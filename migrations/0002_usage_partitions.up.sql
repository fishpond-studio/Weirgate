-- 0002_usage_partitions: create the current month partition.
--
-- Partitions are normally created at runtime by the partition manager, but a
-- fresh install must have at least the current month available before the
-- first usage record is written. Runtime code creates the next months.

CREATE TABLE IF NOT EXISTS usage_logs_default
  PARTITION OF usage_logs DEFAULT;
