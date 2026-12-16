-- Migration 006 — data-skipping index on sla.probe_raw.seq (IT-12).
--
-- Why: cmd/verify reads probe_raw one stream at a time in seq pages
-- (WHERE stream = ? AND seq >= from AND seq <= head ORDER BY seq LIMIT n WITH TIES).
-- The sort key is (package, scenario, vantage, ts), with neither stream nor seq, so
-- every page read the whole table. On 2026-12-16 (~25M rows, 9 days after the
-- 004 wipe) a 200k-row page under the public profile hit max_execution_time = 5 s
-- (TIMEOUT_EXCEEDED, code 159), so verify could not finish with the published user.
--
-- A minmax index per granule (8192 rows) is tight here: within a part, rows of one
-- (package, scenario, vantage) run are in ts order, and a vantage's seq rises with
-- ts, so each granule covers a narrow seq range. Granules whose range misses
-- [from, to] are skipped. Small: two UInt64 per granule.
--
-- Online. ADD INDEX applies to new parts; MATERIALIZE INDEX is a mutation that
-- builds it for existing parts (reads only the seq column). Idempotent: ADD is
-- IF NOT EXISTS, and re-materializing an existing index only rebuilds it.
-- Run as sla_admin on the ClickHouse host, preferably while the disk is quiet:
--   CLICKHOUSE_PASSWORD="$(cat <admin password file>)" clickhouse-client --host ::1 \
--     --port 29000 --user sla_admin --multiquery < deploy/migrations/006-probe-raw-seq-index.sql

ALTER TABLE sla.probe_raw ADD INDEX IF NOT EXISTS idx_seq seq TYPE minmax GRANULARITY 1;

ALTER TABLE sla.probe_raw MATERIALIZE INDEX idx_seq;

-- Verify:
--   SELECT name, type_full, granularity FROM system.data_skipping_indices
--    WHERE database = 'sla' AND table = 'probe_raw';          -- idx_seq minmax 1
--   SELECT command, is_done, latest_fail_reason FROM system.mutations
--    WHERE database = 'sla' AND table = 'probe_raw' AND command LIKE '%idx_seq%';
--   EXPLAIN indexes = 1 SELECT count() FROM sla.probe_raw
--    WHERE stream = '<vantage>' AND seq BETWEEN 1000 AND 2000; -- idx_seq drops granules
--
-- Rollback (no data change; only the index files go):
--   ALTER TABLE sla.probe_raw DROP INDEX IF EXISTS idx_seq;
