-- Migration 004 — WIPE the measurement tables and recreate them partitioned by month.
--
-- ONE-TIME. DO NOT RUN AGAIN. It was applied to the live database on 2026-12-07, and
-- schema/clickhouse.sql already creates the tables partitioned, so neither the live box
-- nor a fresh install needs it. Upgrading an older database: run 001-003 only, then
-- recreate the tables from schema/clickhouse.sql if you want the partitioning. To reset
-- data later, use the STOP -> TRUNCATE -> START procedure in CLAUDE.md, not this file.
-- The guard below refuses to run once sla.probe_raw is partitioned.
--
-- DESTRUCTIVE: every probe row, event, ledger entry and checkpoint is deleted, and
-- every stream starts again at seq 1 from the genesis hash. Used once, on 2026-12-07,
-- to start the live database anew (data before that was collected while the SLA was
-- being set up). ClickHouse cannot add PARTITION BY to an existing table, so the
-- tables are dropped and created again from schema/clickhouse.sql.
--
-- Untouched: the database, users, roles and grants (all granted ON sla.*, so the
-- recreated tables are covered again at once) and sla.incident_statements
-- (editorial, outside the ledger).
--
-- Order (CLAUDE.md "Truncating / resetting data": the chain head lives in worker
-- memory, so a worker running across the wipe would carry on from its old seq/hash):
--   1. Stop EVERY worker that writes here: all vantage workers and the monitor.
--   2. Take a backup (clickhouse-backup), with the workers stopped.
--   3. Run this file as sla_admin on the ClickHouse host (loopback), e.g.
--        clickhouse-client --port 29000 --user sla_admin --password '<pw>' --multiquery \
--          < deploy/migrations/004-wipe-and-partition-by-month.sql
--      (or one statement per HTTP request to the loopback admin endpoint; then send the
--      guard SELECT first and stop if it fails: over HTTP nothing else stops the drops).
--      clickhouse-client --multiquery stops at the guard's error; never add --ignore-error.
--   4. GATE: start the workers only once the completeness check at the end of this
--      file has passed (with --multiquery, a run that reaches the end without an
--      error has passed it; over HTTP, run it by hand). Each worker resumes an empty
--      stream: seq 1, prev_hash = genesis.
--      The monitor signs fresh checkpoints within checkpoint_every_sec.
--   5. Run cmd/verify.
--
-- Stopped part-way (any error after the guard), workers still stopped. Every DROP
-- comes before every CREATE, so the guard tells the two cases apart:
--   - Guard passes (stopped during the drops: probe_raw is still the old table or is
--     gone): re-run this whole file. It finishes the wipe. Do NOT just create the
--     missing objects: the old ledger/ledger_checkpoints may have survived, the workers
--     would resume their old chain head and cmd/verify would fail every recent entry.
--   - Guard refuses (probe_raw was recreated, so every drop completed): create the
--     missing objects from schema/clickhouse.sql, then run the completeness check again.
-- Or roll back as below.
--
-- Rollback: with the workers stopped again, restore the backup from step 2 over the
-- recreated tables (--rm drops them first; name them so incident_statements is untouched):
--   clickhouse-backup restore --rm \
--     -t 'sla.probe_raw,sla.probe_1m,sla.probe_1m_mv,sla.events,sla.ledger,sla.ledger_checkpoints' <backup>

-- Guard: refuse to run on a database that is already migrated (or created from the
-- current schema). The old probe_raw had no partition key; any key means 004 has run.
SELECT throwIf(count() > 0, 'migration 004 already applied: sla.probe_raw is partitioned; do not re-run')
FROM system.tables
WHERE database = 'sla' AND name = 'probe_raw' AND partition_key != '';

-- The materialised view first, so nothing writes into probe_1m while it is replaced.
DROP VIEW IF EXISTS sla.probe_1m_mv SYNC;

DROP TABLE IF EXISTS sla.probe_raw SYNC;
DROP TABLE IF EXISTS sla.probe_1m SYNC;
DROP TABLE IF EXISTS sla.events SYNC;
DROP TABLE IF EXISTS sla.ledger SYNC;
DROP TABLE IF EXISTS sla.ledger_checkpoints SYNC;

-- Same definitions as schema/clickhouse.sql (keep the two in step).

CREATE TABLE sla.probe_raw
(
    ts              DateTime('UTC'),
    vantage         LowCardinality(String),
    package         LowCardinality(String),
    scenario        LowCardinality(String),
    proto           LowCardinality(String),
    target          String,
    ip_version      UInt8,
    success         UInt8,
    error_type      LowCardinality(String),
    dial_ms         UInt32,
    connect_ms      UInt32,
    ttfb_ms         UInt32,
    total_ms        UInt32,
    bytes           UInt64,
    throughput_mbps Float32,
    stream          LowCardinality(String) DEFAULT '',
    seq             UInt64 DEFAULT 0
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(ts)
ORDER BY (package, scenario, vantage, ts)
TTL ts + INTERVAL 400 DAY
SETTINGS non_replicated_deduplication_window = 1000;

CREATE TABLE sla.events
(
    ts      DateTime('UTC') DEFAULT now(),
    type    LowCardinality(String),
    package LowCardinality(String),
    message String,
    stream  LowCardinality(String) DEFAULT 'events',
    seq     UInt64 DEFAULT 0
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(ts)
ORDER BY ts
TTL ts + INTERVAL 400 DAY
SETTINGS non_replicated_deduplication_window = 1000;

CREATE TABLE sla.ledger
(
    stream      LowCardinality(String),
    seq         UInt64,
    kind        LowCardinality(String),
    ts_first    DateTime('UTC'),
    ts_last     DateTime('UTC'),
    row_count   UInt32,
    batch_hash  FixedString(64),
    prev_hash   FixedString(64),
    entry_hash  FixedString(64),
    recorded_at DateTime('UTC') DEFAULT now()
)
ENGINE = MergeTree
ORDER BY (stream, seq)
SETTINGS non_replicated_deduplication_window = 1000;

CREATE TABLE sla.ledger_checkpoints
(
    stream     LowCardinality(String),
    seq        UInt64,
    entry_hash FixedString(64),
    ts         DateTime('UTC'),
    pubkey_id  LowCardinality(String),
    signature  String,
    signed_at  DateTime('UTC') DEFAULT now()
)
ENGINE = MergeTree
ORDER BY (stream, seq);

CREATE TABLE sla.probe_1m
(
    bucket              DateTime('UTC'),
    vantage             LowCardinality(String),
    package             LowCardinality(String),
    scenario            LowCardinality(String),
    attempts            SimpleAggregateFunction(sum, UInt64),
    successes           SimpleAggregateFunction(sum, UInt64),
    connect_ms_state    AggregateFunction(quantilesTDigest(0.5, 0.95, 0.99), UInt32),
    connect_ms_avg_st   AggregateFunction(avg, UInt32),
    ttfb_ms_state       AggregateFunction(quantilesTDigest(0.5, 0.95), UInt32),
    throughput_avg_st   AggregateFunction(avg, Float32)
)
ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(bucket)
ORDER BY (package, scenario, vantage, bucket)
TTL bucket + INTERVAL 400 DAY;

CREATE MATERIALIZED VIEW sla.probe_1m_mv TO sla.probe_1m AS
SELECT
    toStartOfMinute(ts) AS bucket,
    vantage, package, scenario,
    count()       AS attempts,
    sum(success)  AS successes,
    quantilesTDigestState(0.5, 0.95, 0.99)(connect_ms) AS connect_ms_state,
    avgState(connect_ms)                               AS connect_ms_avg_st,
    quantilesTDigestState(0.5, 0.95)(ttfb_ms)          AS ttfb_ms_state,
    avgState(throughput_mbps)                          AS throughput_avg_st
FROM sla.probe_raw
GROUP BY bucket, vantage, package, scenario;

-- Completeness check (the gate of step 4): fails unless every object exists with its
-- new definition, every table is empty and probe_1m_mv feeds probe_1m from probe_raw.
-- A run that stopped before the view would let workers write raw rows that never reach
-- probe_1m, and cmd/verify (raw chain + checkpoints) would not notice. Empty tables
-- catch an old ledger or checkpoints that survived a run stopped during the drops
-- (the workers are stopped, so nothing can have written to the new tables yet).
SELECT throwIf(
      countIf(name = 'probe_raw'          AND engine = 'MergeTree'            AND partition_key = 'toYYYYMM(ts)'     AND total_rows = 0)
    + countIf(name = 'events'             AND engine = 'MergeTree'            AND partition_key = 'toYYYYMM(ts)'     AND total_rows = 0)
    + countIf(name = 'probe_1m'           AND engine = 'AggregatingMergeTree' AND partition_key = 'toYYYYMM(bucket)' AND total_rows = 0)
    + countIf(name = 'ledger'             AND engine = 'MergeTree'                                                   AND total_rows = 0)
    + countIf(name = 'ledger_checkpoints' AND engine = 'MergeTree'                                                   AND total_rows = 0)
    + countIf(name = 'probe_1m_mv'        AND engine = 'MaterializedView'
              AND create_table_query LIKE '%TO sla.probe_1m %'
              AND create_table_query LIKE '%FROM sla.probe_raw %') != 6,
    'migration 004 incomplete: do not start the workers (see header, step 4)')
FROM system.tables
WHERE database = 'sla';
