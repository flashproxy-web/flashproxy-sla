# TODO

## Remove hardcoded real hostnames; make every website configurable

The code, templates, example configs and docs name real websites directly. Remove them and
read every hostname or URL from config, so a deployment never ships someone else's (or our
own live) hostnames by default. Keep the existing config conventions: JSON with `${ENV}`
expansion, and fail fast on a missing required field (see CLAUDE.md, "Conventions that matter").

### Code

- [ ] `cmd/worker/main.go`: the default probe targets `www.google.com`, `www.facebook.com`,
      `www.cloudflare.com`, `www.microsoft.com` and `www.wikipedia.org` (~202-203). Take them
      only from config, with no built-in list.
- [ ] `cmd/worker/main.go`: the Discord webhook hosts `discord.com` and `discordapp.com`
      (~292-293) in the URL redaction. Redact the path of any configured webhook URL instead of
      matching known hosts, then update `cmd/worker/redact_test.go`.
- [ ] Leave the standard identifiers (`schema.org`, `www.sitemaps.org`, `www.w3.org`) and the
      `gcr.io` base image in `Dockerfile` as they are; they are not websites we point users at.

### Example and demo configs (`config/`)

- [ ] `config/worker.example.json` and `config/worker.docker.json`: the connectivity-check
      pool (Firefox, gstatic, Google, Microsoft, Apple, Cloudflare, Ubuntu, Debian, GNOME) and
      the plain target list. Decide whether examples keep real public endpoints (they must
      resolve for the demo to work) or move to a documented, clearly opt-in list.

### Documents

- [ ] `LICENSE`: check whether the copyright holder in the copyright line should stay.
- [ ] `CLAUDE.md`: the Go module path and the source repo URL (lines 14-15) are identifiers,
      not links. Keep them unless the module is renamed.
