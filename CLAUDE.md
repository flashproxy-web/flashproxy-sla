# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

`flashproxy-status` is an open-source, independently-reproducible SLA monitor for proxy
services (the instrument behind FlashProxy's public SLA). Synthetic probes simulate real
proxy-user workloads, run each **through the proxy and direct (no-proxy baseline)**, and
write results to a ClickHouse that is itself **publicly readable** — so every number on
the status page can be reproduced by anyone. See `README.md` for the product framing and
the public DB credentials.

Note the naming split: the Go module is `github.com/flashproxy/flashproxy-status`, but the
published source URL referenced in code/docs is `github.com/flashproxy-web/flashproxy-sla`.

## Build, test, run

```bash
make build                  # builds bin/{origin,worker,website,verify,keygen} (CGO_ENABLED=0, -trimpath)
make origin|worker|website|verify|keygen   # one binary
make vet                    # go vet ./...
make test                   # go test ./...  (no tests: cmd/website, cmd/keygen, internal/model)
make test-race              # go test -race ./...  (what CI runs, on Go 1.25 and on go.mod's toolchain)
go test ./internal/slo -run TestEvaluator  # single test
go run ./cmd/keygen         # generate the Ed25519 ledger-signing keypair

make up                     # docker compose: own ClickHouse + origin + website (no real proxy)
make demo                   # adds a worker; needs ISP_PROXY_URL='http://user:pass@host:port'
```

Dependency-free Go 1.25+ (stdlib only — no `go.sum`; go.mod's `toolchain` line pins the Go
that builds production, an older local `go` downloads it once, then builds are offline;
bump it together with the `Dockerfile` image; the integrity ledger
uses `crypto/sha256` + `crypto/ed25519` from the stdlib, so the no-deps property holds).
ClickHouse is reached over its HTTP interface, never a driver. No lint config beyond `go vet`.

Tests do **not** need a live proxy or a live ClickHouse — `internal/ledger` and
`internal/slo` are pure logic (tamper-detection and the SLA verdict/uptime math), and
`internal/probe` exercises the probe logic directly. The worker measures network RTT with a
stdlib TCP dial (`internal/probe/ping.go` → `NetRTT`, scenario `net_rtt`); there is no
`ping`/ICMP shell-out, so it runs unprivileged in the distroless image.

## Architecture: a one-directional, role-split pipeline

```
origin ──▶ [proxy under test] ──▶ worker ──▶ ClickHouse ──▶ website ──▶ status page + /sla
           (+ direct baseline)   (writer)   (sla.probe_raw)  (reader)
```

Three binaries, strictly separated by what they touch:

- **`cmd/worker`** — the only component that touches a real proxy. Runs every scenario from
  one vantage, **twice per cycle** (through the proxy, and direct with `proxy==nil` → the
  `_direct` baseline), writes rows as the **writer** role, and appends one **integrity-ledger
  entry per flush batch**. Each scenario runs in its own ctx-aware goroutine (`runTarget`);
  `emit` is **non-blocking** (sheds + counts probes if the channel is full, so cadence stays
  accurate during a store outage). The `flusher` (`cmd/worker/flush.go`) **seals** a batch
  when its flush starts (size 200 or 3s tick): seq, rows, ledger entry and dedup tokens are
  computed once, then rows and ledger entry are inserted (in that order) and only then is the
  chain advanced. A failed sealed batch is **retried byte-identical** (an insert step that was
  already acked is not re-sent) until it commits; probes arriving meanwhile wait in a buffer
  for the next seq (sealed in chunks of <= 10000 rows). Flushes run in their own goroutine
  (`flushAsync`), so a slow insert does not stop intake: `flushMu` (TryLock) allows one flush in
  flight and owns the sealed batch (a trigger that finds it taken does nothing); `mu` guards
  only the unsealed buffer. Code that runs outside the flush goroutine must not read `sealed`
  (use `sealedSeqN`); the shutdown drain (`flushUntil`) takes `flushMu`. Run worker tests with
  `-race`. **Never rebuild or grow a batch at a
  seq that was already sent (KAN-260):** ClickHouse drops a re-insert with a seen token and
  acks it OK even if the content differs, so a client timeout after the server stored attempt
  1 used to leave row_count/batch_hash mismatches and chain breaks. For the same reason an ack
  is **not proof that the rows are stored** (IT-311: a server stop kept the token and lost the
  rows): when the rows took more than one attempt, and for the first batch after a start, the
  worker reads them back (`chstore.ProbesAt`) and compares `BatchHash` before it writes the
  ledger entry. Rows that are not there as sent get the next seq (`moveSealed`, once per batch,
  log line `BATCH NOT STORED`); the skipped seq is a gap for `verify`, not tampering. Events are
  not confirmed. The unsealed buffer is
  capped (`max_pending_rows`, default 300000; oldest unsealed rows dropped with a
  `PENDING BUFFER FULL` log line). It **drains on SIGTERM** (sealed batch first, then the
  buffer, 8 attempts) so deploys/outages don't lose data. Status-change events use the same
  rule (`eventLog`: a failed event keeps its seq and is retried each monitor tick before any
  newer event); the event insert's dedup token (`events:<seq>`) only works once `sla.events`
  has `non_replicated_deduplication_window` (migration `003`; without it a timed-out-but-stored
  event insert is stored twice on retry). **Exactly one worker per vantage** (vantage = ledger stream key → single-writer keeps
  the chain fork-free). `"monitor": true` on one worker runs `monitorLoop` (SLO eval every
  30s, debounced status-change events + Discord; a change to `down` pings @everyone, to `degraded` @here) and, if `ledger_signing_key` is set, the
  `checkpointLoop` that signs all chains' heads.
  **Restart reconciliation (KAN-254):** the monitor's state is in memory, so on the first
  observation of each package it reads the package's last `status_change` row from `sla.events`
  (`LastStatusMessages` + `seedConfirmed`) and continues from that status; a mismatch goes
  through the normal debounce and writes an ordinary `from -> to` row (e.g. `degraded ->
  operational` closing an episode that recovered while the worker was down). Same status = no
  row, no alert. No `startup` rows are written any more (old ones still parse). With no rows
  at all, a degraded/down package is treated as coming from `operational`.
  **`"adaptive_alert": true`** (default off; `internal/alertgate`) adds an *alert-only*
  per-package Discord threshold T for `operational <-> degraded` only: after the event is
  written, `fireTransition` asks the gate, which reads the package's `status_change` rows of
  the last 3 h from `sla.events` (parsing the message `"<prev> -> degraded (response
  Nms, X% ok)"`, `startup` rows excluded; N is an integer in new rows, old rows may hold
  decimals and parse rounded; stored messages are hashed as written and never rewritten).
  All gate ms values are `int`; the one exception is the incoming reading, passed as an
  unrounded `float32` so the `<= T` suppression check is not decided by rounding. With >= 5 issues, T rises to 5th-highest x 1.1 and
  a one-line raise announcement (old→new, count, top readings) replaces the alert; below T alerts are suppressed, and while T > base every `degraded -> operational` recovery is suppressed too. A 3 h recheck from each change lowers T (if the package is still in an open degraded episode, the 📉 post appends `, degraded (<ms>ms) since <date time>`; the episode start and its first reading are kept per package in memory, set on `operational -> degraded` and cleared on recovery or reset); while T > base a once-a-day summary
  goes out per package (10:00; 16:00 instead if a raise/lower was already posted that day and the last one is >= 3 h old, else skipped; Asia/Jerusalem). The daily state resets when T returns to base. A transition to `down`/`no_data` also resets the package's adaptive state. Issue counting is deliberately broader than the gate: every `* -> degraded` row (except from `startup`) counts, but only `operational <-> degraded` is gated. If the event write fails (only logged), the lookup misses the current issue, so that one decision counts one short; this fails safe. State is in memory (restart = base, no startup post; the next degraded event with >= 5 issues still in the window raises T again and announces it);
  a query error fails open. Events, ledger, website and SLA still use the package's Degraded threshold (`slo.degraded_avg_ms`, or its `target_ms` in the top-level `packages` list when set).
  Tunables: `adaptive_alert_tuning` (see `config/worker.example.json`).
- **`cmd/website`** — strictly **read-only** (reader role; never writes). Hardened
  `http.Server` (timeouts, panic recovery, security headers, TLS 1.2 min); server-renders
  `/`, `/<package>`, `/sla`, and `/incidents` (downtime & degradation history) from Go `html/template`
  files loaded at startup from the `web_dir` config path (`web/*.html.tmpl` — **not** embedded,
  so the `web/` dir must ship alongside the binary; all four templates, including
  `package.html.tmpl`, are parsed with `template.Must`, so the binary does not start without them);
  serves the JSON API; `/healthz` is a real
  ClickHouse readiness check, `/livez` is liveness; publishes the public CH key + SLO thresholds
  + ledger public key at `/api/meta`; `/api/ledger` exposes chain heads + checkpoints. Generic
  errors only (never echoes ClickHouse error text to clients). The `/incidents` page enumerates incidents from the **same cross-vantage
  rollup as the credit engine** and attaches optional operator-authored official statements
  (see incident statements below); it degrades gracefully when the statements table is absent.
  See "Public site" below for routing, caching and the page behaviour.
- **`cmd/origin`** — deterministic upstream (`/connect`, `/bytes/{n}`, `/small`, `/hold`) so
  payload metrics are pure SLA signal with no third-party variance. Bind dual-stack (`:8080`
  serves v4+v6) so IPv6 packages exercise v6 egress. `/bytes/{n}` above `-max-bytes` (default
  5 MiB) is not an error: it serves exactly the cap plus `X-Bytes-Capped: requested=<n>; served=<cap>`. The headline `connect` probe is
  **best-of-N** (`probe.ConnectBest`) over a **provider-diverse pool** (~10 connectivity-check
  endpoints across 8 providers — mozilla/google/microsoft/apple/cloudflare/ubuntu/debian/gnome).
  Each cycle it **stratifies**: the `origin`-group (or ungrouped) endpoints are ALWAYS probed
  (availability floor, so no *hard* external dependency and no all-blocked draw), plus one random
  endpoint from each of `GroupsPerCycle`=5 random provider groups. It records the BEST as
  scenario `connect` (lowest `ttfb` among successes; Down only if EVERY sampled target fails) —
  this isolates the proxy from target-side noise — and also emits every sampled target as a
  diagnostic `connect_probe` row. **The SLO reads only `connect`**, so `connect_probe` never
  changes a verdict. Any 2xx counts as success (the `generate_204` endpoints; a 200-only check
  once silently failed gstatic). An accepted same-host https redirect (per-target
  `accept_https_redirect`, default off; error_type `redirect_https`) is a success only on its
  `connect_probe` row; it never changes the `connect` row or the SLO. The payload scenarios (throughput etc.) use only our origin.
  The pool is per-target config `connect_targets: [{target, path, group}]` (`path: ""` ⇒ the
  tunnel itself is the signal, no GET); the singular `connect_target`/`origin_get` is the
  **legacy single-target fallback**, still honored. `docs/` holds forward-looking plans (e.g.
  multi-provider payload origins) — not current behavior. Whichever origin a package points at should be the
  one **co-located with that package's PROXY**, not the vantage's own origin — response time
  then isolates the proxy hop (vantage→proxy + proxy→co-located origin ≈ vantage→proxy).
- **`cmd/verify`** — standalone public auditor: recomputes every batch/entry hash and checks
  every checkpoint signature using only public read access. It reads in pages of whole
  batches (`-chunk-rows`, default 200000; `ORDER BY seq LIMIT n WITH TIES`, so a page never
  splits a batch), because the public profile's `max_result_rows` = 1M is below one stream's
  `probe_raw` size; don't raise that cap, keep paging. Each stream's ledger is read first and
  fixes the head; rows are read only up to it, so batches written during a run are skipped,
  not failed. Each row page is also bounded above (`ledgerBound`): it ends at the seq where
  the ledger's `row_count`s from its start reach `-chunk-rows`, so ClickHouse reads only that
  seq range through `probe_raw`'s `idx_seq` (migration `006`) instead of sorting the rest of
  the stream (unbounded pages took over the public profile's 5 s `max_execution_time` at ~25M
  rows, IT-12). The bound only narrows queries: pages still tile every seq from 0 to the head,
  so a wrong `row_count` changes the number of pages, never the rows read or the verdict.
  Any read error or inconsistent page (including a row past its page's bound) fails the run. Checkpoints are read
  **before** the ledgers and anchor them: every checkpoint must name an entry this run read
  and verified (the ledger has no TTL), so a ledger read short below the newest checkpoint
  fails the run, as does a listed stream with no entries; with `-pubkey`, an empty checkpoint
  read fails too. **`cmd/keygen`** mints the keypair.

Shared `internal/` packages:

- **`internal/probe`** — the scenarios. `openTunnel` is the core: with a proxy it does an
  HTTP `CONNECT` tunnel (`connect_ms` = proxy upstream establishment); with `proxy==nil` it
  does a direct TCP dial (the baseline). Connect and body phases have separate timeouts;
  throughput is measured over the transfer window (first→last byte).
- **`internal/slo`** — implements the **published SLA contract exactly, CROSS-VANTAGE**: a
  package is **Down only when ALL vantages are down that minute** (a single-vantage failure is
  NOT Down — it isolates one network path, not the proxy); **Degraded** = best-vantage
  **average round-trip response time (`ttfb_ms`)** > the package's Degraded threshold (`degraded_avg_ms`, 50, unless the package's `target_ms` in the `packages` list overrides it) for `degraded_for_min`
  (5) **consecutive** minutes; Impact I = Down + ½·Degraded. **The SLA figure is the Monthly
  Availability** (`MonthAvailability`, `MonthAvailabilityFromBars` in `internal/slo/month.go`):
  (T − I)/T × 100 with T = EVERY minute of the calendar month, UTC (44,640 for December); a minute
  without data counts as available (owner decision 2026-12-09; the monitoring is the evidence, no
  manual entries). Threshold comparisons are exact on integers (`AvailabilityBelow`, `Below`:
  `Impact2` = 2I is an integer; 99.9% of a 31-day month allows 44.64 impact minutes, so 44 down
  minutes pass and 45 fail); display rounds DOWN (`FloorPct`, 3 decimals), never before a
  comparison. A running month also has so-far (E − I)/E (E = classified minutes, month start to
  `DataEnd`, the end of the newest COMPLETED bar: the minute in progress, even with rows, and a
  race-dropped newest minute are not counted) and coverage (monitored / E, or / T once ended); a month is final at its end + 6 h
  (`MonthFinalAfter`). `WithTail(bars, now)` extends a running month with newer contiguous completed bars and refuses a gap.
  **One SLA percentage on every page (owner decision 2026-12-10):** the current month's (T − I)/T is
  the only percentage shown on the overview cards, the package pages and `/weekly`
  (`cmd/website` `monthFigure`: the current month's cache, plus, on the cards, the overview window's
  bars after its `DataEnd`), and `/monthly` shows it per month. Within a month it only goes down (late
  rows correcting a counted minute aside). No short-window percentage is shown; the rollups'
  `UptimePct` ((withData − Down − ½·Degraded)/withData) survives only as `uptime_pct` in
  `/api/overview` for API clients; never compare it with an SLA threshold. The SLA
  *latency* metric is the response time (`MinutesSQL` selects `avg(ttfb_ms)`), NOT connect-ms;
  availability/Down is still based on connect `success`. The **package** verdict, bars, uptime,
  incidents and alerts are best-vantage (home) based: the latency-Degraded verdict reads only the
  lowest-latency available vantage each minute. The **per-vantage detail** (`Vantages` in the
  rollup, shown by the card's vantage filter) is separate and does not change any of that: each
  vantage classifies its OWN minutes with its own `Evaluator` — down when its connect success is
  below `down_success_pct`, degraded when its own response time stays above the package threshold
  for `degraded_for_min` consecutive minutes, otherwise operational (so a far vantage measuring a
  product cross-region can read degraded there while the package stays operational).
  `RollupPackages()` is the authoritative cross-vantage implementation — the banner, the monitor's
  `Fetch`, and the uptime/credit accounting all derive from it; `rollupSeries` runs only on the
  synthetic best-vantage series; the per-vantage detail uses one `Evaluator` per vantage. `RollupIncidents()`/`IncidentsFromBars()` derive the `/incidents`
  history from those **same rollup bars**, so a listed incident matches what the credit engine
  bills. Thresholds published at `/api/meta` so the verdict is reproducible.
- **`internal/chstore`** — stdlib-only ClickHouse HTTP client. **Sends NO client-set settings on
  reads** — reader users are `readonly=1`, which rejects any setting with `Code 164: Cannot
  modify '…' in readonly mode` and 502s the whole site (this caused an outage). Query caps and
  cancel-on-disconnect live server-side on the reader *profiles*; timezone correctness relies on
  the **server** being UTC, not a per-query `session_timezone`. Bounds response size, returns
  errors (no silent truncation). `QueryJSON` decodes numbers as `json.Number` (never float64);
  integer columns are read with the exact, range-checked `Uint[T]`/`Int64` (JSON number, or
  JSON string for 64-bit), strict `Float64`/`Float32` for floats, lenient `Num` only for display floats.
  Inserts (writer role, not readonly) take a dedup token.
- **`internal/model`** — `ProbeResult` + `Event` and their **frozen `Canonical()`**
  serialization (the byte-exact form the ledger hashes and `cmd/verify` reproduces). Changing
  field order/format breaks verification of all historical data.
- **`internal/ledger`** — the hash chain (`Chain.Build`/`Commit`, `BatchHash`, `EntryHash`,
  `VerifyEntry`) and Ed25519 checkpoint sign/verify. Pure, stdlib-only, fully unit-tested
  (incl. tamper detection).

## Public site (`cmd/website`, `web/`)

**Help text is collapsed (2026-12-17, `feat/quiet-pages`).** On `/`, `/<package>`, `/weekly`, `/monthly`
and `/incidents` the explanations sit in closed `<details class="more">` blocks (`[+]` toggles, styles at
the end of `style.css`), so the data comes first; the text stays in the HTML. Each page has one fold row
(`div.more-row`), which alone sets the spacing (same gap above and below), placed between the main data
and what follows: `/` under the cards, `/<package>` between card and chart, `/weekly` and `/monthly`
between the bars and the incident list (on `/monthly` with the month selector `nav.mnav` in the same
row), `/incidents` above the filter. On `/weekly` and `/monthly` the toggle's summary is the page's
one-line description ending in "…"; the data time ("Data as of", the same refresh as the header's
"updated") and final/not final are inside it. Only the stale warning ("Refresh is failing") stays
visible above the data, as `p.lead`. `/sla` is the exception: its text is
the content and stays open. New help text goes into the page's `details.more`, not above the data.

Origin: the site listens on `127.0.0.1:8080` (`sla-website`). Public host: the site's public
hostname (`<public-host>` below), proxied through Cloudflare. **Cloudflare caching is enabled since
2026-12-10** by the Cache Rule below, on `<public-host>` only (other hostnames that serve the site are
not cached; the ClickHouse hostname must never be). It caches by the origin headers below.
- The rule: one Cache Rule on `<public-host>` only, cache eligible, Edge TTL **"Use cache-control
  header if present, bypass cache if not"** (API `edge_ttl.mode: bypass_by_default`). Not "use default
  Cloudflare caching behavior if not" (`respect_origin`): `/healthz`, `/livez`, `/robots.txt`,
  `/sitemap.xml` and `/llms.txt` answer 200 with no `Cache-Control`, and under that option Cloudflare
  would cache them with its default TTL, so a cached `/healthz` "ok" would hide a later ClickHouse
  failure. Responses that do send a header (e.g. `public, max-age=300` on a package page) follow it
  either way. Same rule, Browser TTL **"Respect origin"** (API `browser_ttl.mode: respect_origin`):
  left unset it follows the zone's Browser Cache TTL, which can raise a browser's TTL above the
  origin `max-age`. An error that cost a ClickHouse query is meant to be cached: 502
  `public, max-age=60` (`queryErrorCacheControl`), `/incidents` 300 (`incidentsErrorCacheControl`), and an
  unknown package (a valid single-segment name with no rows) 404 `public, max-age=60`
  (`negativeCacheControl`). Every other error is `no-store`. Do not add a rule that forces errors to bypass
  the cache or that overrides these headers; honouring the origin header already gives both behaviours.
- Check afterwards: `curl -sI https://<public-host>/<package>` twice, for a package that has probe
  rows. Both responses must be `HTTP 200` with `cache-control: public, max-age=300`, and the second
  must show `cf-cache-status: HIT` with an `age:` header. A `HIT` on a 404 proves nothing (an unknown
  package is a cacheable 404, see below). A 200 that is not a `HIT` is not always a failure: `no-cache`
  means the chip rollup succeeded but had no vantages for the package, and `max-age=60` means the
  rollup query failed. `no-store` is never stored. `no-cache` may be: with Origin Cache Control on
  (Cloudflare's default on Free, Pro and Business plans) Cloudflare stores the response and revalidates
  it on every request, so it shows `REVALIDATED` or `EXPIRED`, not `BYPASS`, and that is not a cache
  failure. `/nosuchthing.tmpl` and `/app.js` should never be a `HIT`.

- **`/`** is the status page: legend at the top, one card per product with a status square, the
  display name (`name` from the `packages` list, else the short key) as a stretched link to `/<package>`,
  vantage chips, the status pill, and the footer: `90m ago`, `marked degraded above N ms` (N = that
  package's effective Degraded threshold) and the month figure, e.g. `Dec 99.991% · now` (from the
  component's `month`; a link to `/monthly/YYYY-MM` above the stretched link, with the formula in its
  title; absent while the server has no figure). Row order: name,
  spacer, chips, status pill, so the pill is at the right and the chips sit left of it (the server-rendered first version has no chips; `app.js` adds them). Status labels
  are padded from the left to 11 characters so they right-align; chip milliseconds are right-aligned in
  4 characters plus `ms` using non-breaking spaces (values above 9999 are shown as they are). Chips never navigate;
  they drive the vantage filter below. The server renders a first version; `app.js`
  replaces it from `/api/overview`. The card code (`initCards`) is shared with the package page.
- **Overview window (`handleOverview`, `slo.RollupPackagesTrimAlts`, `trimRollup`).** The overview fetches
  blocks + DegradedForMin + 1 minutes (96 by default), classifies all of them (every Evaluator, package and
  per-vantage, runs over the full fetch, so the DegradedForMin warm-up minutes let a degraded run that began
  before the window show from the first displayed block) and then keeps the last 90 blocks of each package.
  If the NEWEST minute has no data (package bars), the newest block is dropped too (race), the rest from the
  oldest end. The same blocks are dropped from the package bars and from every
  vantage's bars. Status, age and `uptime_pct` (API only, not shown) of the package and of each vantage
  are recomputed from the 90 kept blocks (statuses are not re-classified). Only the overview bars use this: `/api/series`,
  `/api/scenarios`, `/incidents` (30 days), the SSR index (15 min) and the worker's Fetch are unchanged.
  **Owner rule:** the trim is for a RACE, not for data problems. The newest minute is dropped only because
  its data has not been filled yet. Every other empty minute is a real problem and is shown as no data,
  never hidden: a second empty minute at the end, empty minutes earlier in the window, a vantage that was
  down, lost connectivity, or no vantage running. The card hides no empty minute on the client (removed in
  e872db4). Goal: the graphs show real data; any miscalculation or race must be ruled out, not papered over.
- **Bar layout (`app.js` `barLayout` / `layoutBars`, `web/style.css`).** The card sizes its bars for
  the series length (90). Blocks are never stretched. The block width `b` and gap `g` are whole DEVICE
  pixels (devicePixelRatio aware) chosen from the bars container's current width: the gap is between
  10% and 25% of the pitch `b + g` (target about 20%), and the largest `b` that fits is used. Each block is
  placed absolutely at an exact device-pixel offset (`left`, `width` in CSS px = device px / ratio), and the
  row is centred with an even offset on each side (computed for the full series). Sizes are recalculated on a resize (ResizeObserver on the card list plus `resize`) or when the
  display scaling changes (`matchMedia` resolution query), not on the 15 s refresh (the layout is keyed on width, n, ratio and blocks
  drawn). Below about 180 px (90 x 1 px + 89 x 1 px gap) the blocks fall back to 1 px and the row scrolls
  sideways, newest block in view.
- **Vantage filter (cards on `/`).** By default a card's bars are the PACKAGE bars and the vantage
  chips are dimmed. Clicking a chip shows that vantage's bars; clicking the active chip clears the
  filter; clicking another chip switches. With a vantage selected each bar is split vertically with no
  gap: upper half = package status, lower half = that vantage's status (a thin border marks vantage
  data). The vantage status comes from the per-vantage verdict described under `internal/slo`. The
  package bars, the SLA verdict, uptime, incidents and alerts still follow the best-vantage (home)
  rule; the filter is display only. The choice is kept per card across the 15 s refresh.
- **Display names.** The website display name comes from the `name` field of the `packages` list (card,
  package page title and heading, incident chips and rows). Routes, `data-pkg`, `?package=` and
  thresholds use the short key.
- **`/<package>`** is a server-rendered detail page: title, canonical and og tags come from the
  package name; no intro paragraph. First the same product card as `/` (`#pkg-card`, filled by
  `initCards(pkgCard, pkg)` from `/api/overview` for this product, refreshed every 15 s), followed by a
  collapsed legend (`ul.keys` inside `details.more`, "how to read this card") explaining the status squares, bar colours, vantage chips and the filter,
  the split bar, the degraded rule, "down" and the best-vantage star. The first server-rendered version
  contains only the name, the degraded threshold and the legend; the status square, status pill, chips,
  bars and month figure appear once `app.js` loads; the legend explains the month figure. On this page the card's name is plain text (not a link) and
  a click on the bars does nothing. Then the response-time chart (proxy vs direct) with HTML axis
  labels, chart vantage chips and scenarios (last 10 min, proxy vs direct), unchanged; links to `/`
  and to `/incidents?package=<name>`.
- **Routing (`handleRoot`).** Exact routes win: `/sla`, `/incidents`, `/api/*`, `/healthz`, `/livez`,
  `/robots.txt`, `/sitemap.xml`, `/llms.txt`. Only `/app.js`, `/style.css`, `/favicon.svg` are served
  as files (`no-cache, no-store, must-revalidate`; errors `no-store`); templates are never served. Any other single
  path segment matching `pkgRe` (`^[a-zA-Z0-9_.-]{1,64}$`) gets one primary-key-style lookup in
  `probe_raw` (last 7 days): found = page; unknown package = 404 with `public, max-age=60` (negative answer, short TTL so a new package appears within a minute); other 404s are `no-store`; a failed lookup is a 502 with `public, max-age=60`. Two-segment paths, trailing slashes, names starting with `.`
  and names ending in `.tmpl` are 404 (no lookup). **Old-key redirect:** a request for `/<alt>`
  (an alt of the `packages` list that is not also a short key) returns `302` to `/<short>` with
  `Cache-Control: no-cache`, before any lookup. Website only.
- **Cache headers.** `/api/overview` `public, max-age=14`; `/api/series` and `/api/scenarios`
  `public, max-age=29` (success). **Errors:** one that cost a query is kept, so a failing ClickHouse is not asked again by every request: any failed query or page render 502 `public, max-age=60`, `/incidents` 300 (its query is the heaviest), unknown package 404 `public, max-age=60`; one that cost none (400, other 404s, warming up 503) and `/healthz` are `no-store`. A new handler that queries answers errors with `queryError` or `s.fail`, never `httpError`. Package page `public, max-age=300` when its
  vantage chips loaded, `no-cache` when the rollup had no chips for it, `public, max-age=60` (still 200) when the chip
  rollup query failed; other JSON endpoints `no-cache`. Also set in code: `/` `max-age=30`,
  `/sla` 300 (query or render failure = 502, no degraded 200 page), `/incidents`
  `public, max-age=60, s-maxage=60` (no in-process cache; failure = 502 with `max-age=300`). `/weekly` stale
  (refresh failing) is served 200 `no-store`; cold start 503 `no-store` + Retry-After 15. Pages are rendered
  into a buffer first (`renderHTML`). No cookies, no `Vary`. Cloudflare caches by them (Cache Rule above).
- **Timers (`web/app.js`).** The index refreshes `/api/overview` every 15 s; the detail page refreshes
  series and scenarios every 30 s. Intent: only while the tab is visible. Actual: both `setInterval`s keep
  ticking while the tab is hidden and the tick skips the request; a `visibilitychange` to visible reloads at once.
- **`/api/overview`** components carry `degraded_ms` (the effective threshold; 50 when unset) and
  `month` (`monthFigure`: `month`, `label`, `short`, `availability_pct` as text rounded down to 3
  decimals, `final`, impact/down/degraded/total/elapsed minutes, `data_end`), omitted while there is
  none: nothing cached for the current month and the window not reaching the month's start, or a gap
  between the cached month and the window (the monthly refresh failing for over ~85 min).
- **`/api/monthly`** (`cmd/website/monthly_api.go`): the current month, or `?month=YYYY-MM`, from the same
  caches as `/monthly/YYYY-MM` (`monthData`, so the same months), never a query. `public, max-age=60`, a final
  month `max-age=86400`, stale 200 `no-store`; errors `no-store`: malformed month 400, month not served 404, not
  built yet 503 + Retry-After 15 (an older month is built after its first request). Without `month` the answer
  changes at the month's turn, so it never gets the long header. A block's `availability_pct` is the running Monthly Availability at its end, never a
  short-window percentage. The newest block excludes the minute in progress, so the blocks add up to `month`.
- **`/api/weekly`** (`cmd/website/weekly_api.go`): the cached rows of `/weekly`, never a query: blocks aligned to
  the window's end and all incidents (`weeklyRow.Incidents`), no percentage. `public, max-age=60`, stale 200
  `no-store`, before the first refresh 503 `no-store` + Retry-After 15.
- **`/incidents`**: one toggle chip per package; dimmed = not in the filter, highlighted = in it, several
  may be on, none on = all rows. Filtering is client-side on each row's `data-pkg`. `?package=` is read
  by the JS and used only if it matches a chip; the server ignores it. Chips are sorted down first, then
  degraded (by whether the package has such an incident in the listed window), then the rest, by name.
- **`/monthly/YYYY-MM`** (`cmd/website/monthly.go`, past months `monthly_past.go`): one calendar month
  (UTC). Served for every month from the first month with data (month of `min(ts)` in `probe_raw`, read
  at most every 5 min) up to the current month, but never a month that began more than 400 days ago
  (`probeRetention`, the `probe_raw` TTL: part of it is deleted, and deleted minutes would count as
  available). Any other month, malformed or not (or `/monthly/`, a trailing slash, a deeper path) is a
  404 `no-store`; while the first month is not known yet (start, failing check) a month within the
  retention answers 503 instead. The URL names the month, so a page never changes meaning when the
  month turns; `/monthly` (the header link; a `302`, `no-cache`, query ignored, so old
  `?month=previous` links land on the current month) points at the current one. A selector in the fold row
  under the bars, `[<] [Oct] [Nov] [Dec] [>]` (`monthNav`: up to 3 months around the shown one, clamped to the
  range; the year is added to a month of another year; arrows are greyed spans at either end). Same rows,
  events and template parts as `/weekly` (`buildPeriod`/`buildRow`), with 8-hour blocks aligned to
  00/08/16 UTC (84-93 per row); blocks not started yet are `Future` (outlined, "not yet"), never no data.
  Each row's figure is the SLA's Monthly Availability (`slo.MonthAvailabilityFromBars` over the
  rollup's bars at the refresh time): the row shows only the month figure (T − I)/T and a grey footnote
  mark `¹` (`sup.fn`, also after the `/weekly` figure) linking to `/sla#monthly_availability`, whose
  tooltip says "not final until <end + 6 h>" while that applies; "so far" (E − I)/E while the month
  runs, the impact minutes and the coverage are in the figure's tooltip only; the
  collapsed help says "Not final until <end + 6 h> UTC" or "These figures are final." and gives the
  formula (the rows show "(not final)" themselves). No
  pooled "All products" percentage is shown (on `/weekly` neither). A running month lists its newest
  20 events and points at `/incidents` for the rest; an ended month lists every event (it is that
  month's record and may lie outside `/incidents`' 30 days); the page links to `/incidents` only while
  the month overlaps those 30 days (`InIncidents`), and calls it the "Full list" only while those 30
  days still hold the whole month for the page's cache lifetime (`IncidentsCover`, `incidentsCover`:
  false from the last day of a 31-day month, an hour early), else "Last 30 days". An event reaching the newest minute reads "ongoing at data end"
  while the month runs and "<month end> UTC (month end)" once it ended (`monthOpenEnd`). The formula is also published in
  `/api/meta` (`availability`, next to `slo`).
  Minutes come from `slo.RollupPackagesRange` (same classification, DegradedForMin warm-up minutes
  before the month cut, overview race rule while the month is open, its last minute included), fetched
  one package group (short + alt) at a time because a month is ~1M minute rows. Caches, all checked by
  one background tick every minute, in this order: the current month (refreshed every 5 min and at once
  when the month turns; until then the new month's page answers 503 "warming up"); the previous month,
  kept warm (refreshed every 5 min until final, one last refresh after its end + 6 h, then never
  again); then the oldest past month that a request asked for and that is not cached (the request
  answers 503 "warming up"; one such month per tick; a final month is kept for good). Requests never
  query. One refresh has `monthlyFetchTimeout` (2 min) in all, each query still capped by the
  ClickHouse client timeout; each success logs `monthly refresh YYYY-MM: N packages, Xs`. Headers: a
  final month `public, max-age=86400`; otherwise stale (older than 15 min) = warning line + `no-store`,
  else `public, max-age=3600`. The sitemap lists every served month. `weekly.js` lays out any number of
  blocks per row.

### Per-package configuration (`packages`)

- One list, `packages`, at the TOP LEVEL of `website.json` (and its example file) holds everything
  per product for the website. The worker reads `slo.package_degraded_ms` instead (a map keyed by
  probe name, old and new names both allowed); a worker config with a `packages` key refuses to
  start. The old `package_names` and `package_alts` maps are removed. Each entry:
  - `short`: the real key, used internally (routes, ledger, rollup, `data-pkg`, thresholds, alerts).
  - `alt`: the old live key, or `null`; its rows are merged into `short` during the cutover overlap.
  - `name`: display text; absent = the short key. Present but empty is a config error.
  - `target_ms`: Degraded threshold in whole ms, minimum 1; absent or invalid (below 1, not whole)
    falls back to `slo.degraded_avg_ms` (50 by default); absent is silent, only a nonzero invalid value logs.
  - `covered`: carried as data only; no verdict or page uses it.
- `target_ms` also sets the Discord adaptive gate's base per package (`alertgate` `PackageBase`, built
  in `cmd/worker` config load). Events, ledger, SLA credits and incidents use the same value through the
  same rollup (`SLO.ForPackage`); the card/page text uses `SLO.DegradedThresholdFor`.
- **Alt merge (website, `internal/slo` `MergeAlts`).** Per product, vantage and minute the
  short-key row wins; otherwise the alt-key row is used; never both. Identity pairs (`alt == short`,
  e.g. `mobile` in the examples; `isp` has `alt: null`) are no-ops. Chained aliases, an alt used by two entries, alts
  failing `pkgRe` and empty names stop the website and the worker at startup (`slo.CheckPackages`, called by both binaries; an empty name fails at parse in `Package.UnmarshalJSON`).
  Every website rollup (overview, package pages, `/sla`, weekly, monthly, incidents) goes through it.
  The worker does not merge and does not need to while the probes write a single key per product: its
  thresholds (`slo.package_degraded_ms`, `package_down_success_pct`) are keyed by the stored probe name,
  so live rows under an alt key (`resi`, `lite`, `mobile`) get their own threshold in events and alerts
  only if the map has that exact alt key (`residential` does not cover `resi` rows; unlisted = global default).
  What it lacks is the merge itself: its events and Discord alerts name the stored (alt) key, and once
  probes start writing the short keys (KAN-412, linked to KAN-403) it would judge the old and new key as
  two packages during the overlap. Give the worker the merge before moving the probes.
- The example configs list nine products. Examples set `target_ms` 50 for the first five, 1000 for
  `residential` and `residential-lite`, 2000 for `mobile` and `mobile_usa`.
- `config/worker.example.json` has example probe entries (`targets`) for residential, residential-lite,
  mobile and mobile_usa (`${RESI_PROXY_URL}`, `${LITE_PROXY_URL}`, `${MOBILE_PROXY_URL}`,
  `${MOBILE_US_PROXY_URL}`; names taken from the zest env template). They are not in the live worker config.
- **Per-package Down threshold (`slo.package_down_success_pct`).** A map in the `slo` block of BOTH
  configs (it is not part of the `packages` list): package key -> connect success % in (0, 100]; a
  vantage-minute below it is unavailable. Unlisted packages use `down_success_pct` (90). `ForPackage`
  applies it, so the rollup, per-vantage detail, events, alerts and `IncidentsSQL` all follow it; it is
  published in `/api/meta`'s `slo` block. The worker keys it by probe package name, the website by short
  key. Both binaries refuse to start on a bad key or value (`slo.CheckPackageDownSuccessPct`) and log each
  override. **Set the same map in `worker.json` and `website.json`, and while a product's probes still
  write its alt key, list both the short and the alt key with the same value** (e.g. `"residential": 50,
  "resi": 50`): the website uses only the short key and ignores the alt one, the worker uses only the
  stored (alt) key. With a key in only one file, the page
  (status, uptime, `/incidents`, `/sla` credits) and the worker's events and Discord alerts disagree on
  which minutes are Down. The examples set `mobile` to 50 (3 checks a minute: 2 failures = Down, 1 is not).
- The credit port in `flash-staff-dash` has carried the per-package thresholds since 2026-12-07
  (`1cff7b83`, SLA v2.2): `src/lib/sla/products.ts` `degradedMs` / `downSuccessPct` per product, probe
  keys short + alt, merged like `slo.MergeAlts`. They are **copied, not read** from the live configs
  (checked 2026-12-18: they match, resi/lite 1000 ms, mobile 2000 ms and Down 50 %, the rest 50 ms /
  90 %), so change `products.ts` with any override in `website.json` / `worker.json`.
- The staff Grafana SLA dashboard (`clickhouse-isp`) has the per-package thresholds copied into its
  queries: change it with them (Out-of-tree consumers, under Sibling repos).

### Known gaps

- The worker does not merge alt keys (KAN-412); harmless while probes write one key per product, see
  Per-package configuration.
- The overview trim is per package: each package decides on its own newest minute, so one package may
  drop its newest block while another keeps it.
- The live `website.json` (and the zest copy) must carry `operator_url`, `terms_url` and
  `contact_email` before a website built after the hostname change is deployed: the binary refuses to
  start without them.
- The live `/opt/flashproxy/sla` `website.json` and `worker.json` still need the `packages` list; they
  must be restarted and checked at deploy.
- The threshold text for the four new products is accurate only once their probes exist and their
  thresholds are set in the live configs.

## ClickHouse roles (the trust boundary)

`schema/clickhouse.sql` creates `sla.probe_raw` + `sla.events` (both UTC, **400-day TTL**,
carrying `stream`/`seq`), the append-only **`sla.ledger`** + **`sla.ledger_checkpoints`**, and
the `probe_1m` rollup. probe_raw/ledger/events set `non_replicated_deduplication_window` so retried
inserts are idempotent (events: migration `003`). `probe_raw` carries a minmax skip index on `seq` (`idx_seq`, migration `006`, IT-12): its sort key holds neither `stream` nor `seq`, so without it each `cmd/verify` page read the whole table and broke the public profile's 5 s `max_execution_time`. `schema/roles.sql` creates `sla_reader` (SELECT) and `sla_writer`
(SELECT+INSERT); the **public** user is published (resource-capped on every axis) so anyone
can reproduce the page, the **website** user renders, the **worker**
user writes, and the **grafana** user (`flashproxy-status-grafana`, migration `007`) serves the
staff Grafana on this host over loopback. Its profile `sla_grafana` is the one reader profile that
lets a client change a setting, only `max_execution_time` within 1-70 s (`CHANGEABLE_IN_READONLY`):
the Grafana plugin sets it on every request from the request's deadline, which a plain
`readonly=1` profile refuses (Code 164). It is not on the tunnel's WAF allow-list. The read/write split is the mechanism that makes the data trustworthy — keep it.
The public and website profiles are capped at 1 GB per query and 1.5 GB per user (migration `005`, IT-176),
`sla_grafana` at 0.5 GB for both (migration `007`): the
server's `max_server_memory_usage` is 4 GiB, and one website burst summed 3.7 GB on 2026-12-12. A cap
change needs a new migration as well as `roles.sql` (`IF NOT EXISTS` never alters a live profile), and
`ALTER SETTINGS PROFILE` replaces the whole list: restate every setting.

Passwords are `${ENV}` placeholders in the SQL; substitute at bootstrap. The Docker demo
shortcuts this with a single `sla` admin user — production uses the three scoped roles.

**Incident statements are editorial, NOT ledger data.** `sla.incident_statements`
(`ReplacingMergeTree`, 400-day TTL — migration `002`) holds operator-authored official
statements attached to incidents. It is deliberately **outside the integrity ledger** (empty
`body` = retracted). The internal dashboard **`flash-staff-dash`** publishes statements through
a fourth, narrow role — `sla_statements_writer` / user `flashproxy-status-statements` — that can
only SELECT/INSERT this one table, so it can **never forge measurements** the way the broad
`sla_writer` (probe_raw/events/ledger) could. `sla_reader` already covers `sla.*`, so the public
and website users read statements with no grant change.

## Conventions that matter

- **Config is JSON with `${ENV}` expansion** (`os.ExpandEnv` on the file bytes), so proxy
  credentials and DB passwords never live in the file. `config/*.docker.json` are the
  committed demo configs; `config/*.example.json` document the full shape. Both binaries
  **validate required fields and fail fast** (an unset `${ENV}` expands to `""`, which would
  otherwise silently mean an empty password) — keep that validation when adding fields.
- **No hostname is built in.** Every public link comes from `website.json` and is required
  (`checkSiteConfig`): `site_url` and `public_clickhouse.url` (scheme + host only, trailing slash
  trimmed), `operator_url`, `terms_url` (absolute http(s)), `contact_email` (plain address). Pages
  use `.SiteURL` / `.SiteHost`, `/sla` also `.TermsURL`, `.ContactEmail`, `.PublicCH`; JSON-LD
  constants hold `{site_url}`, `{site_host}`, `{operator_url}`, filled JSON-escaped by
  `Config.ld`. `TestPagesUseConfiguredHosts` fails if a page names a flashproxy/flash host itself
  (the source repo link aside). The only hostnames left in code are the source repo URL and the
  module path.
- **Never log proxy credentials.** `worker` runs `redactURL` (`url.Redacted()`) on any proxy
  URL before logging. Preserve this in any new log line that includes a proxy URL.
- **Scenario naming:** the direct baseline of scenario `X` is stored as `X_direct` (via
  `scn()`). Queries and the UI rely on this suffix to pair proxy vs baseline.
- **The integrity ledger constrains the write path.** Rows carry `(stream=vantage, seq)`; the
  flusher inserts rows then the ledger entry (dedup-token idempotent) and only then advances
  the chain (`Chain.Build` → write → `Commit`). One writer per vantage. `model.Canonical()`
  is **frozen** — changing field order/format invalidates every historical hash.
- **Timezone is UTC end-to-end, pinned on the SERVER (not per-query).** Columns are
  `DateTime('UTC')` and ClickHouse runs `<timezone>UTC</timezone>`. The client must NOT send
  `session_timezone` (or any setting) on reads — reader users are `readonly=1` and reject it.
- **Numeric helpers:** read every integer column with `chstore.Uint[T]`/`Int64` sized to
  the column (they error on missing/malformed/out-of-range, first error kept in `*errp`);
  `cmd/verify` must return that error (fail closed). Floats that feed a verdict, alert or
  credit (slo `response_ms_avg`/`success_pct`) use strict `Float64`/`Float32`. Lenient `Num`
  (malformed -> 0) is only for pure display values (website `/api/series`); never narrow
  `Num` into an integer type.
- **Probe volume is a cost line, not just a knob.** Every payload byte is billed egress on a
  metered host — on the former AWS fleet the `streaming` scenario alone (proxy + `_direct`,
  every vantage) once ran at its 5 MB /120s default and was ~90% of a data-transfer bill that
  was ~83% of total AWS spend. Prod pins `"scenarios": {"streaming_bytes": 524288,
  "streaming_interval_ms": 600000}` in `/opt/flashproxy/sla/worker.json` (512 KB /600s — still
  past TCP slow-start, so Mbps stays meaningful). **`config/worker.example.json` still
  documents the expensive defaults** — don't copy it to a metered host verbatim, and price any
  new payload scenario or cadence change (bytes × 2 for the baseline × vantages × cycles/day)
  before shipping it.
- **No new dependencies.** The dependency-free property is load-bearing (offline, reproducible
  builds). The ledger crypto is stdlib (`crypto/ed25519`,
  `crypto/sha256`) precisely to preserve this.

## Versioning

- **The version comes from the git tag and is set by the build; there is no `VERSION` file.**
  `deploy/version.sh` is the one source: `1.0.5` on a commit tagged `v1.0.5` (with several tags on
  the commit the highest, a release above its `-rc`), `git describe` otherwise (`1.0.5-3-gabc1234`,
  `-dirty` for modified or untracked files, as Go's `vcs.modified`; `0.0.0-<sha>` without tags). `release.yml` builds the tag's own
  version, after checking the tag names the checked-out commit. Every
  build path passes it as `-ldflags "-X github.com/flashproxy/flashproxy-status/internal/version.version=<v>"`:
  the Makefile (`VERSION ?=`, override `make build VERSION=x`; `make version` prints it),
  `deploy/build-deb.sh` (`-v`, same value for the packages and their binaries), the
  Dockerfile (`ARG VERSION`, set by `make up`/`demo` through compose; `.git` is not in the build
  context) and the workflows. A new build path must pass it too. Without the flag a binary falls back
  to the module version Go stamps from the tag, then `0.0.0-dev`.
- `internal/version`: `Version`, `Revision` (Go's build info), `IsRelease` (a tagged version, not a
  describe/pseudo/dirty one), `SourceURL`, `String`, `Flag`/`Exit` for `-version`. Every binary has
  `-version` and logs `version.String` at startup; the website adds `version`/`revision` to
  `/api/meta` and a `v<version>` footer link (template funcs `version`, `sourceURL`, registered in
  `parsePage`: parse page templates with `parsePage`, a bare `template.ParseFiles` fails on the
  footer). The link goes to the GitHub release for a release build, else to the commit.
- **Releases are built by GitHub Actions, not by hand.** Pushing a tag `v<MAJOR.MINOR.PATCH>[-pre]`
  runs `.github/workflows/release.yml`: vet + race tests on the tag, then `package.yml` builds both
  debs (`flashproxy-sla`, `flashproxy-sla-dev`, amd64, `go.mod`'s toolchain), checks that every packaged binary's
  `-version` equals the tag, and the files plus `SHA256SUMS` are attached to the tag's GitHub release
  (created with generated notes, marked pre-release for a `-pre` tag, if it does not exist yet;
  re-uploads replace the files). `workflow_dispatch` with `tag` re-runs it for an existing tag.
  `ci.yml` runs `package.yml` on every run too (artifact `debs`), so packaging is tested before a
  tag. Tags are created by the owner: do not create tags or releases unasked.

## Deploy

- **Current deployment: everything runs on the ClickHouse box from `/opt/flashproxy/sla`**,
  under systemd: `sla-worker` (monitor worker), `sla-website` (`127.0.0.1:8080`; needs `web/`
  next to the binary) and, on probe nodes, `sla-origin` (port 980). The AWS fleet (Ashburn,
  Frankfurt, Dallas) and `deploy/terraform/` were removed on 2026-11-02 (commit `88738a7`);
  nothing runs on AWS. Live configs are `/opt/flashproxy/sla/worker.json` and `website.json`;
  secrets are in root-only env files there (`.env`, `worker.env`, `website.env`, `ledger.env`)
  — never print, copy or commit them, and never put secrets in git.
- **The website binary and `web/` are one unit: deploy and roll back both together.** Templates are
  parsed at startup, so a mismatched pair stops the whole site, not one page: since 1.0.0 the shared
  footer calls the `version` template func (an older binary cannot parse the new `web/`) and the binary
  requires `monthly.html.tmpl` (it cannot start with an older `web/`). Keep the previous `web/` next to
  the previous binary.
- **Packages:** the release's `flashproxy-sla_<v>_amd64.deb` installs the binaries and `web/` under
  `/opt/flashproxy/sla` (one unit, as required above); `deploy/build-deb.sh` builds both (one script,
  `-p sla|sla-dev|all`, `-a amd64|arm64`; `make debs`, `make deb`, `make deb-dev`) locally. **Packages only
  put files in place, they never reload systemd or restart a service** (zest in `dev/config` does, once,
  after all packages are installed), so do not add a postinst or postrm: dpkg runs both on every upgrade.
  The only script is the prerm of `flashproxy-sla-dev`, which stops and disables its unit on removal; dpkg
  runs prerm on upgrades too, so it must check for `remove`. After an install by hand run
  `systemctl daemon-reload` (the dev package ships a unit file) and restart the units yourself. **Manual deploy:** `make build` in the repo, copy the binaries and `web/` to
  `/opt/flashproxy/sla`, restart the unit. Website checklist (do not run unasked):
  1. Build the website binary (`make website`).
  2. Copy the whole `web/` directory, including `package.html.tmpl`, next to the binary.
  3. Restart `sla-website` (it exits at startup if any template is missing).
  4. Smoke test: `/`, `/<a real package>`, `/<unknown name>` (expect 404), `/app.js`, `/style.css`,
     `/favicon.svg`, `/sla`, `/api/overview` (check `degraded_ms` is present), `/healthz`,
     `/index.html.tmpl` (expect 404); then a browser check of `/` and a package page at 500 px wide. **Config changes are hot-patched on the box**
  (edit the live json, restart the unit), then the same change is made in whichever config
  repo is canonical (config-as-code is moving to `/root/dev/config`, zest) so a rebuild
  doesn't silently revert it.
- **`deploy/CLICKHOUSE-SETUP.md`** — the full human tutorial for standing up the datastore on
  a new box: install, config (incl. **system-log TTLs + `keep_free_space_bytes`**, whose absence
  caused the 2026-08-14 outage), schema, migrations, roles, Cloudflare tunnel, a security
  verification checklist, and day-2 ops (disk alerting, backups, truncation rules).
  Start here; the prompt file below is the same deployment addressed to an agent.
- **`deploy/clickhouse-deploy-prompt.md`** + **`deploy/bootstrap-roles.sh`** — runbook + script
  for the self-hosted ClickHouse: loopback bind, UTC timezone, `select_from_system_db_requires_grant`
  + query masking (so the published reader can't read `system.*`), the schema incl. the ledger,
  the scoped roles, exposed only via a Cloudflare tunnel on the ClickHouse public hostname.

### Operating the live deployment (hard-won)

- **Migrate ClickHouse BEFORE deploying new binaries.** Admin is loopback-only on the CH box, so
  migrations (`deploy/migrations/*.sql`, additive/online ALTERs) run THERE, not from a dev box.
  The new worker reads `sla.ledger` / writes `stream`,`seq` on startup → it **crash-loops** on an
  un-migrated schema. (Old code is forward-compatible with the migrated schema, so migrate first
  is always safe.) Note: existing MergeTree sort keys can't be ALTERed (e.g. adding `vantage`),
  so the live table keeps its old `ORDER BY` — that's only a pruning optimization.
- **The admin is kept off the tunnel by Cloudflare, not by ClickHouse.** A loopback `<networks>`
  entry (`127.0.0.1` or `::1`) allows every address of the host, and cloudflared connects from
  `127.0.0.1`, so the tunnel matches it (verified 2026-12-09). The boundary is the WAF custom rule
  on the ClickHouse public hostname `ch.flash.io` (checked 2026-12-15 with a fake `sla_admin`
  password: Cloudflare 403) (`deploy/CLICKHOUSE-SETUP.md` §7.1): only `X-ClickHouse-User` logins of
  `flashproxy-status-public` and `flashproxy-status-statements` pass. A new user that must use the
  tunnel, or a new hostname routed to this ClickHouse, needs the rule changed. Test it only with
  fake passwords (§8 #4).
- **The ClickHouse box fills up, and `system.*` is what fills it.** On 2026-08-14 the page
  went dark for hours: all three workers healthy, every insert rejected with
  `Code: 243 … NOT_ENOUGH_SPACE`. Probe data was only ~2 months old (nowhere near the 400-day
  TTL) — the space went to un-TTL'd ClickHouse **log tables**, which grow with query volume,
  not data volume. Fixes live in `deploy/CLICKHOUSE-SETUP.md` §4.4. Two things to know when
  it happens: the workers **self-heal** once space is freed (they retain the sealed batch and retry
  it on every flush trigger — restarting them *discards* the sealed batch and the buffer), and the built-in monitor **cannot alert**,
  because it writes its events to the same full database. Disk alerting must live outside
  this stack.
- **Truncating / resetting data:** STOP the workers → `TRUNCATE` → START the workers. The chain
  head (next `seq` + prev `entry_hash`) lives in worker memory, so truncating under a running
  worker leaves the new ledger starting mid-chain and `cmd/verify` reports a break.
  **`resumeChain` derives the head from `MAX(seq)` in `probe_raw`, NOT from the ledger**
  (`cmd/worker/main.go` — it guards against seq reuse after a crash). Consequences when you
  reset (verified the hard way during the 2026-08-14 hostname cutover):
  - Truncating **`sla.ledger` only** (keeping `probe_raw`, e.g. to preserve recovered rows) does
    NOT reset seq to 1. The worker resumes at `probe_raw`'s max seq and re-roots the chain there
    with `prev = GenesisHash`. That still **passes `cmd/verify` provided `sla.ledger_checkpoints`
    is truncated too** (see below) — `verifyStream` roots every
    chain at Genesis against its *first present* entry and does not require seq to start at 1 —
    the chain just carries a cosmetically high starting seq. The pre-reset rows below the new
    head become uncovered-by-ledger (honest data-loss gap), which is fine.
  - To genuinely reset to seq 1 you must truncate **both** `probe_raw` and `ledger` (you lose the
    data). Only the `events` stream resets to 1 on a ledger-only truncate, because its
    `ProbeMaxSeq` reads `probe_raw WHERE stream='events'`, which is always empty.
  - **Also truncate `sla.ledger_checkpoints`.** Old checkpoints attest heads of the pre-reset
    chain; the `checkpointLoop` re-signs current heads within `checkpoint_every_sec`. Leftover
    checkpoints after a ledger reset make `cmd/verify` FAIL immediately: every checkpoint must
    name an entry in the current ledger (checkpoints anchor the chain), and one at a seq the
    new chain re-reaches with a different entry_hash is reported as tampering.

## Sibling repos

This repo is one of several under `~/dev/` (see `/root/CLAUDE.md` for the workspace map).
It is independent of `flash-riptide-isp` / `riptide-autodeploy` — it *monitors* a proxy
endpoint as an external input, and shares no code with them.

### Out-of-tree consumers of the SLA data (keep in step)

Code in other repos reads clickhouse-sla or re-implements the SLO math. A change here to the SLO
definitions (`internal/slo`), the thresholds (`packages[].target_ms`, `slo.*` in `website.json` /
`worker.json`), the probe package keys, or the `probe_raw` columns needs a matching change in each:

- **Staff Grafana, `clickhouse-isp` `deploy/grafana/dashboards/sla.json`** (live copy
  `/var/lib/grafana/dashboards/staff/sla.json`, opened from staff-dash incidents through
  grafana-gate). Datasource `sla-clickhouse` in `deploy/grafana/provisioning/datasources/obs.yaml.tmpl`:
  loopback `127.0.0.1:28123` as `flashproxy-status-grafana` (migration `007`; not through the
  `ch.flash.io` tunnel, whose WAF refuses the plugin's Basic auth). Its four SLO panels
  (Availability, SLO rollup, Cross-vantage up %, Failing minutes) recompute Down / Degraded from
  `probe_raw` in SQL, with the per-package thresholds **written into each query** as `transform()`
  over the probe keys (`resi`/`lite` 1000 ms, `mobile` 2000 ms and Down below 50 %, others 50 ms /
  90 %). They do not read `/api/meta`, so a threshold changed in the zest configs is wrong in Grafana
  until `sla.json` is edited too (it showed ~55 % for resi/lite/mobile until 2026-12-18, when it still
  used 50 ms / 90 % for everything). Impact minutes match the site; the percentage differs on
  purpose (minutes with data vs the calendar month).
- **`flash-staff-dash` `src/lib/sla/slo.ts` + `products.ts`**: the credit / incident port, with its
  own copy of the per-product thresholds and probe keys (see Per-package configuration and
  `IncidentsSQL`).
- **`flash-platform` `apps/api` proxy-health**: reads `ch.flash.io` with header logins (FSM `sla-ch-user`),
  so it needs a user on the WAF allow-list (see `deploy/CLICKHOUSE-SETUP.md` §7.1).
