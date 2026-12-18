-- Migration 007 — a separate read-only login for Grafana (staff dashboards).
--
-- Why: Grafana's SLA dashboards (opened from flash-staff-dash incidents) read this
-- server with the published flashproxy-status-public login. That broke twice:
--  1. Through ch.flash.io, the Cloudflare WAF (§7.1) admits only X-ClickHouse-User
--     header logins; the Grafana ClickHouse plugin sends Basic auth -> 403. Grafana
--     runs on this host, so it now reads 127.0.0.1:28123 directly (clickhouse-isp #84).
--  2. On loopback: the plugin's ClickHouse Go client sets max_execution_time on every
--     request, derived from the request's remaining deadline plus ~5 s (captured:
--     14 on the connection check with dialTimeout 10). The value varies per request,
--     so it can never equal a profile's fixed value, and readonly=1 refuses any
--     changed setting (Code 164 "Cannot modify 'max_execution_time' setting in
--     readonly mode").
-- Letting sla_public change max_execution_time would hand that to the internet, and a
-- WAF deny rule cannot reliably stop it (SETTINGS clause in the query, POST bodies,
-- compression). So Grafana gets its own reader whose profile allows exactly this one
-- setting to change, within bounds, and stays readonly=1 for everything else.
--
-- flashproxy-status-grafana:
--  - role sla_reader (SELECT on sla.* only, same as the website and public readers);
--  - HOST LOCAL (this host only; ClickHouse stores IP '127.0.0.1' as LOCAL anyway,
--    which matches every address of the host) and NOT on the WAF allow-list. The
--    tunnel's cloudflared also connects from 127.0.0.1, so the WAF rule, not HOST,
--    is what keeps it off ch.flash.io;
--  - max_execution_time 60 by default, changeable in readonly mode between 1 and 70
--    (the plugin sends at most queryTimeout + ~5; Grafana's queryTimeout is 60);
--  - the public reader's read caps (100M rows / 2 GB per query): a 70 s scan shares the
--    host's disk with other databases;
--  - memory 500 MB per query and per user: 1.5 (public) + 1.5 (website) + ~0.7 (worker)
--    + 0.5 stays under the 4 GiB max_server_memory_usage (migration 005);
--  - 20 concurrent queries (a dashboard fires one per panel).
--
-- ADDITIVE and ONLINE: one profile and one user; nothing existing is touched.
-- Fill in the Grafana password (FSM sla-grafana-ch-password; also rendered into Grafana's datasource by
-- clickhouse-isp deploy/grafana/setup-grafana.sh) with envsubst, limited to that one
-- variable (its SHELL-FORMAT argument), and run as sla_admin on the ClickHouse host
-- with --multiquery, keeping the plaintext out of argv and shell history.
-- Never write the variable in a comment here: envsubst fills comments too, the client
-- sends this leading comment block with the first statement, and system.query_log
-- keeps it in clear. The query_masking_rule in config.xml (§4) only redacts
-- IDENTIFIED ... BY '...'.

CREATE SETTINGS PROFILE IF NOT EXISTS sla_grafana SETTINGS
    readonly = 1,
    allow_ddl = 0,
    allow_introspection_functions = 0,
    max_concurrent_queries_for_user = 20,
    max_execution_time = 60 MIN 1 MAX 70 CHANGEABLE_IN_READONLY,
    max_rows_to_read = 100000000,
    max_bytes_to_read = 2000000000,
    max_result_rows = 1000000,
    max_memory_usage = 500000000,
    max_memory_usage_for_user = 500000000,
    cancel_http_readonly_queries_on_client_close = 1;

CREATE USER IF NOT EXISTS 'flashproxy-status-grafana'
    IDENTIFIED WITH sha256_password BY '${SLA_GRAFANA_PASSWORD}'
    HOST LOCAL
    SETTINGS PROFILE 'sla_grafana';
GRANT sla_reader TO 'flashproxy-status-grafana';

-- Tested 2026-12-17 on a throwaway 26.8.1 server with this server's
-- access_control_improvements: max_execution_time 14 and 65 accepted, 600 refused
-- (Code 452, also as a SETTINGS clause), any other setting and readonly=0 refused
-- (Code 164), INSERT refused (Code 497), Basic auth works.
--
-- Verify:
--   SHOW CREATE SETTINGS PROFILE sla_grafana;
--   SHOW CREATE USER 'flashproxy-status-grafana';
--   SHOW GRANTS FOR 'flashproxy-status-grafana';        -- GRANT sla_reader
-- As the new user over loopback (expect 1, then a Code 164 / constraint error, then
-- Code 164 for the write):
--   curl -s -H 'X-ClickHouse-User: flashproxy-status-grafana' -H "X-ClickHouse-Key: $PW" \
--     'http://127.0.0.1:28123/?max_execution_time=65' --data-binary 'SELECT 1'
--   ... '?max_execution_time=600' --data-binary 'SELECT 1'      -- above MAX 70: refused
--   ... --data-binary 'CREATE TABLE sla.x (a UInt8) ENGINE=Memory'  -- readonly: refused
-- Through the tunnel it must be refused by the WAF (use a FAKE password, §7.1):
--   curl -s -o /dev/null -w '%{http_code}\n' -H 'X-ClickHouse-User: flashproxy-status-grafana' \
--     -H 'X-ClickHouse-Key: fake' 'https://ch.flash.io/?query=SELECT%201'   -- 403
--
-- Rollback (Grafana's sla-clickhouse datasource stops working until it is pointed
-- elsewhere):
--   DROP USER IF EXISTS 'flashproxy-status-grafana';
--   DROP SETTINGS PROFILE IF EXISTS sla_grafana;
