# TODO

## Remove hardcoded real hostnames; make every website configurable

The code, templates, example configs and docs name real websites directly. Remove them and
read every hostname or URL from config, so a deployment never ships someone else's (or our
own live) hostnames by default. Keep the existing config conventions: JSON with `${ENV}`
expansion, and fail fast on a missing required field (see CLAUDE.md, "Conventions that matter").

### Code

- [x] `cmd/website/main.go`: `status.flashproxy.com` (line ~273, the page/JSON-LD metadata at
      ~646-666, `/incidents` at ~879) and `flashproxy.com`. Build these from a configured public
      base URL and operator name/URL.
- [x] `cmd/website/weekly.go`: `status.flashproxy.com/weekly` (~41). Use the same base URL.
- [x] `cmd/verify/main.go`: `status.flashproxy.com/api/meta` and `ch.flashproxy.com` (~9, 11,
      33). Require them as flags with no real-host default.
- [ ] `cmd/worker/main.go`: the default probe targets `www.google.com`, `www.facebook.com`,
      `www.cloudflare.com`, `www.microsoft.com` and `www.wikipedia.org` (~202-203). Take them
      only from config, with no built-in list.
- [ ] `cmd/worker/main.go`: the Discord webhook hosts `discord.com` and `discordapp.com`
      (~292-293) in the URL redaction. Redact the path of any configured webhook URL instead of
      matching known hosts, then update `cmd/worker/redact_test.go`.
- [ ] Leave the standard identifiers (`schema.org`, `www.sitemaps.org`, `www.w3.org`) and the
      `gcr.io` base image in `Dockerfile` as they are; they are not websites we point users at.

### Templates (`web/`)

- [x] `web/sla.html.tmpl`: links to `status.flashproxy.com`, `ch.flashproxy.com`,
      `flashproxy.com/terms` and `flashproxy.io`. Render them from config (public site URL,
      public ClickHouse URL, terms URL, operator site).

### Example and demo configs (`config/`)

- [x] `config/website.example.json`: `status.flashproxy.com`. Use a placeholder
      (`https://status.example.com`).
- [ ] `config/worker.example.json` and `config/worker.docker.json`: the connectivity-check
      pool (Firefox, gstatic, Google, Microsoft, Apple, Cloudflare, Ubuntu, Debian, GNOME) and
      the plain target list. Decide whether examples keep real public endpoints (they must
      resolve for the demo to work) or move to a documented, clearly opt-in list.

### Documents

- [x] `README.md` (now names the flash.io hosts; the public DB pointer stays on purpose): `status.flashproxy.com`, `ch.flashproxy.com`, `flashproxy.com`,
      `flashproxy.io`. Note: the README publishes the public read-only DB host on purpose
      (anyone can reproduce the numbers), so decide where that pointer lives before removing it.
- [x] `deploy/CLICKHOUSE-SETUP.md`, `deploy/clickhouse-deploy-prompt.md`: `ch.flashproxy.com`.
      Use a placeholder host. `packages.clickhouse.com` is an install source; keep it or point
      to the upstream install docs.
- [ ] `LICENSE`: `flashproxy.com` in the copyright line. Check whether it should stay.
- [ ] `CLAUDE.md`: the Go module path and the source repo URL (lines 14-15) are identifiers,
      not links. Keep them unless the module is renamed.
