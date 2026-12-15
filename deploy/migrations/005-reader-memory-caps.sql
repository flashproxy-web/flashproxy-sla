-- Migration 005 — memory caps on the two reader profiles (IT-176).
--
-- Why: the server is capped at 4 GiB (config.xml max_server_memory_usage), but
-- sla_website allowed 4 GB per query and had no per-user cap, and sla_public
-- (published on the internet) allowed 4 GB per user. Either reader could fill the
-- server alone and leave the worker's inserts (probe results, ledger) to fail.
--
-- Measured from system.query_log, 2026-12-02 .. 2026-12-15 (8.8 M queries):
--   login     p99/query  max/query  max concurrent sum
--   website   103 MB     442 MB     3.7 GB (2026-12-12 09:17 UTC: ~110 copies of the
--                                   per-vantage query in two bursts, 32 refused at 50
--                                   concurrent, 74 failed; worker p99 70 -> 365 ms)
--   public    111 MB     397 MB     1.0 GB
--   worker      8 MB      34 MB     0.7 GB (not capped)
-- New caps: 1 GB per query (2x the largest seen), 1.5 GB per user, for both readers.
-- 1.5 + 1.5 + the worker's 0.7 GB stays under the 4 GiB server cap. A reader burst
-- now fails fast with MEMORY_LIMIT_EXCEEDED for that reader only.
--
-- Online and idempotent: ALTER SETTINGS PROFILE applies to new queries, no restart.
-- It REPLACES the profile's whole settings list, so every setting is restated here
-- (the rest equal schema/roles.sql). Run as sla_admin on the ClickHouse host:
--   clickhouse-client --host ::1 --port 29000 --user sla_admin --password '<pw>' --multiquery \
--     < deploy/migrations/005-reader-memory-caps.sql

ALTER SETTINGS PROFILE sla_public SETTINGS
    readonly = 1,
    allow_ddl = 0,
    allow_introspection_functions = 0,
    max_concurrent_queries_for_user = 50,
    max_execution_time = 5,
    max_rows_to_read = 100000000,
    max_bytes_to_read = 2000000000,
    max_result_rows = 1000000,
    max_memory_usage = 1000000000,
    max_memory_usage_for_user = 1500000000,
    cancel_http_readonly_queries_on_client_close = 1;

ALTER SETTINGS PROFILE sla_website SETTINGS
    readonly = 1,
    allow_ddl = 0,
    allow_introspection_functions = 0,
    max_concurrent_queries_for_user = 50,
    max_execution_time = 30,
    max_memory_usage = 1000000000,
    max_memory_usage_for_user = 1500000000,
    cancel_http_readonly_queries_on_client_close = 1;

-- Verify (4 rows: each profile with max_memory_usage 1000000000 and
-- max_memory_usage_for_user 1500000000):
--   SELECT profile_name, setting_name, value FROM system.settings_profile_elements
--    WHERE profile_name IN ('sla_public', 'sla_website')
--      AND setting_name IN ('max_memory_usage', 'max_memory_usage_for_user')
--    ORDER BY profile_name, setting_name;
--   (or: SHOW CREATE SETTINGS PROFILE sla_public; SHOW CREATE SETTINGS PROFILE sla_website;)
-- Then watch for MEMORY_LIMIT_EXCEEDED (code 241) from either reader for a day:
--   SELECT user, count() FROM system.query_log
--    WHERE event_date >= today() - 1 AND exception_code = 241 GROUP BY user;
--
-- Rollback (the values before this migration, as set by migration 001):
--   ALTER SETTINGS PROFILE sla_public SETTINGS readonly = 1, allow_ddl = 0,
--     allow_introspection_functions = 0, max_concurrent_queries_for_user = 50,
--     max_execution_time = 5, max_rows_to_read = 100000000, max_bytes_to_read = 2000000000,
--     max_result_rows = 1000000, max_memory_usage = 2000000000,
--     max_memory_usage_for_user = 4000000000, cancel_http_readonly_queries_on_client_close = 1;
--   ALTER SETTINGS PROFILE sla_website SETTINGS readonly = 1, allow_ddl = 0,
--     allow_introspection_functions = 0, max_concurrent_queries_for_user = 50,
--     max_execution_time = 30, max_memory_usage = 4000000000,
--     cancel_http_readonly_queries_on_client_close = 1;
