// Command website serves the public status page and JSON API. It is STRICTLY
// READ-ONLY: it connects to ClickHouse as flashproxy-status-website (sla_reader
// role) and never writes. Workers write the data; the website only renders it.
//
// It publishes everything needed to reproduce the page independently: the public
// read-only ClickHouse credentials, the SLO thresholds, and the integrity-ledger
// public key + canonicalization spec — all at /api/meta.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/flashproxy/flashproxy-status/internal/chstore"
	"github.com/flashproxy/flashproxy-status/internal/slo"
	"github.com/flashproxy/flashproxy-status/internal/version"
)

type chConn struct {
	URL      string `json:"url"`
	DB       string `json:"db"`
	User     string `json:"user"`
	Password string `json:"password"`
}

// publicCH is what we advertise at /api/meta — the published read-only key.
type publicCH struct {
	URL  string `json:"url"`
	DB   string `json:"db"`
	User string `json:"user"`
	// Password is the PUBLIC key, intentionally published.
	Password string `json:"password"`
	Note     string `json:"note"`
}

type Config struct {
	Listen  string `json:"listen"`
	WebDir  string `json:"web_dir"`
	SiteURL string `json:"site_url"` // public base URL of this site, required (canonical links, sitemap, JSON-LD); no trailing slash
	// The operator's own links, required: no hostname is built in (checkSiteConfig).
	OperatorURL      string   `json:"operator_url"`  // the operator's main website (JSON-LD Organization)
	TermsURL         string   `json:"terms_url"`     // Terms of Service the SLA is part of (/sla)
	ContactEmail     string   `json:"contact_email"` // address for SLA disputes (/sla)
	TLSCertFile      string   `json:"tls_cert_file"`
	TLSKeyFile       string   `json:"tls_key_file"`
	ClickHouse       chConn   `json:"clickhouse"`
	PublicClickHouse publicCH `json:"public_clickhouse"`
	SLO              slo.SLO  `json:"slo"`
	LedgerPubKey     string   `json:"ledger_pubkey"` // base64 Ed25519 public key, published for verification
	// Packages is the per-package configuration, one entry per product (optional):
	// short = the internal key (URLs, data-pkg and API parameters always use it),
	// alt = the old key its probe rows may also be stored under, name = the text
	// shown on the site, target_ms = its Degraded threshold, covered = carried only.
	// The site shows one product under the short key: per vantage and minute the
	// short-key row is used when one exists, otherwise the alt-key row
	// (slo.MergeAlts). The loader copies the thresholds into SLO.PackageDegradedMs.
	Packages []slo.Package `json:"packages"`
	// DevExcludeTargets: probe targets the dev build's all-probes rule leaves out
	// (slo availability.go). Only a dev build (-tags dev) accepts it.
	DevExcludeTargets []string `json:"dev_exclude_targets"`
}

// checkSiteConfig validates the site's public links and normalises them (no
// trailing slash). Every one is required: the binary names no real hostname of its
// own, so a deployment never publishes someone else's links by default.
func checkSiteConfig(c *Config) error {
	c.SiteURL = strings.TrimRight(c.SiteURL, "/")
	c.PublicClickHouse.URL = strings.TrimRight(c.PublicClickHouse.URL, "/")
	if err := checkBaseURL("site_url", c.SiteURL); err != nil {
		return err
	}
	if err := checkBaseURL("public_clickhouse.url", c.PublicClickHouse.URL); err != nil {
		return err
	}
	if c.PublicClickHouse.User == "" || c.PublicClickHouse.DB == "" {
		return fmt.Errorf("public_clickhouse db/user must be set")
	}
	for _, f := range []struct{ name, v string }{{"operator_url", c.OperatorURL}, {"terms_url", c.TermsURL}} {
		if err := checkAbsURL(f.name, f.v); err != nil {
			return err
		}
	}
	if c.ContactEmail == "" {
		return fmt.Errorf("contact_email must be set")
	}
	if a, err := mail.ParseAddress(c.ContactEmail); err != nil || a.Address != c.ContactEmail || a.Name != "" {
		return fmt.Errorf("contact_email %q is not a plain address (user@host)", c.ContactEmail)
	}
	return nil
}

// checkAbsURL requires an absolute http(s) URL with a hostname ("https://:8080"
// parses with Host ":8080" but no hostname, so Host alone is not enough).
func checkAbsURL(name, v string) error {
	if v == "" {
		return fmt.Errorf("%s must be set", name)
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return fmt.Errorf("%s %q is not an absolute http(s) URL", name, v)
	}
	return nil
}

// checkBaseURL is checkAbsURL for a base URL that paths are appended to: scheme
// and host only (no path, query or fragment).
func checkBaseURL(name, v string) error {
	if err := checkAbsURL(name, v); err != nil {
		return err
	}
	u, _ := url.Parse(v)
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.HasSuffix(v, "?") || strings.HasSuffix(v, "#") {
		return fmt.Errorf("%s %q must be scheme and host only (no path, query or fragment)", name, v)
	}
	return nil
}

// SiteHost is the host part of site_url, for text that names the site.
func (c Config) SiteHost() string {
	if u, err := url.Parse(c.SiteURL); err == nil {
		return u.Host
	}
	return ""
}

// ld fills a JSON-LD template: {site_url}, {site_host} and {operator_url} become
// the configured values, JSON-escaped (json.Marshal also escapes <, > and &, so the
// result is safe inside a <script> element).
func (c Config) ld(tmpl string) template.JS {
	esc := func(v string) string {
		b, _ := json.Marshal(v)
		return string(b[1 : len(b)-1])
	}
	return template.JS(strings.NewReplacer(
		"{site_url}", esc(c.SiteURL),
		"{site_host}", esc(c.SiteHost()),
		"{operator_url}", esc(c.OperatorURL),
	).Replace(tmpl))
}

// altKey returns the alternate probe key for pkg, or "" when none applies (not
// configured, null, identical to pkg, or not a valid package name, so it is always
// safe to place in a query the way a pkgRe-checked package is).
func (c Config) altKey(pkg string) string {
	p, ok := slo.FindPackage(c.Packages, pkg)
	if !ok {
		return ""
	}
	alt := p.AltKey()
	if !pkgRe.MatchString(alt) {
		return ""
	}
	return alt
}

// shortKey returns the short key that the stored key pkg is shown under: pkg
// itself unless it is the alt of a configured pair (and not a short key itself).
// Same pairing as slo.MergeAlts.
func (c Config) shortKey(pkg string) string {
	if len(c.Packages) == 0 {
		return pkg
	}
	if _, ok := slo.FindPackage(c.Packages, pkg); ok {
		return pkg
	}
	shorts := make([]string, 0, len(c.Packages))
	for _, p := range c.Packages {
		shorts = append(shorts, p.Short)
	}
	sort.Strings(shorts)
	for _, short := range shorts {
		if c.altKey(short) == pkg {
			return short
		}
	}
	return pkg
}

// checkPackageAlts validates the "packages" list (slo.CheckPackages): short keys
// valid and unique; every non-null alt a valid package name, not the short key of
// another entry (no chains), and not shared by two entries. Identity pairs
// (alt == short) mean "no alt key" and are allowed.
func checkPackageAlts(pkgs []slo.Package) error {
	return slo.CheckPackages(pkgs)
}

// pkgWhere returns the probe_raw condition selecting pkg's rows. Without an alt
// key it is the plain package match. With one it selects both keys, taking an
// alt-key row only when the short key has no row for the same scenario, vantage
// and minute within the window (the slo.MergeAlts rule, applied to raw rows).
// The subquery's cutoff is a whole minute, so the oldest minute of the window is
// compared in full and cannot be counted under both keys.
// pkg must match pkgRe; window is a ClickHouse interval such as "10 MINUTE".
func (s *server) pkgWhere(pkg, window string) string {
	alt := s.cfg.altKey(pkg)
	if alt == "" {
		return fmt.Sprintf("package = '%s'", pkg)
	}
	return fmt.Sprintf(`(package = '%[1]s' OR (package = '%[2]s' AND (scenario, vantage, toStartOfMinute(ts)) NOT IN (
  SELECT scenario, vantage, toStartOfMinute(ts) FROM %[3]s.probe_raw
  WHERE package = '%[1]s' AND ts >= toStartOfMinute(now() - INTERVAL %[4]s))))`, pkg, alt, s.cfg.ClickHouse.DB, window)
}

// DisplayName returns the configured display name for pkg, or pkg itself when
// none is set (or it is empty).
func (c Config) DisplayName(pkg string) string {
	if p, ok := slo.FindPackage(c.Packages, pkg); ok && p.Name != "" {
		return p.Name
	}
	return pkg
}

var pkgRe = slo.PackageKeyRe // ^[a-zA-Z0-9_.-]{1,64}$

type server struct {
	cfg     Config
	ch      *chstore.Client
	tmpl    *template.Template
	slaTmpl *template.Template
	incTmpl *template.Template
	pkgTmpl *template.Template

	weekly     *weeklyCache
	weeklyTmpl *template.Template

	monthly     *weeklyCache  // /monthly/YYYY-MM: the current month
	past        *monthArchive // /monthly/YYYY-MM: the months before it (nil = none)
	monthlyTmpl *template.Template

	readyMu sync.Mutex
	readyAt time.Time
	readyOK bool
}

func main() {
	cfgPath := flag.String("config", defaultConfigPath(), "config path")
	showVersion := version.Flag()
	flag.Parse()
	version.Exit("website", *showVersion)

	cfg := loadConfig(*cfgPath)
	s := &server{
		cfg:     cfg,
		ch:      chstore.New(cfg.ClickHouse.URL, cfg.ClickHouse.DB, cfg.ClickHouse.User, cfg.ClickHouse.Password),
		tmpl:    parsePage(cfg.WebDir, "index.html.tmpl"),
		slaTmpl: parsePage(cfg.WebDir, "sla.html.tmpl"),
		incTmpl: parsePage(cfg.WebDir, "incidents.html.tmpl"),
		pkgTmpl: parsePage(cfg.WebDir, "package.html.tmpl"),

		weekly:     &weeklyCache{now: time.Now},
		weeklyTmpl: parsePage(cfg.WebDir, "weekly.html.tmpl"),

		monthly:     newMonthlyCache(time.Now),
		past:        newMonthArchive(),
		monthlyTmpl: parsePage(cfg.WebDir, "monthly.html.tmpl"),
	}
	s.startWeekly(context.Background()) // no graceful shutdown: ends with the process
	s.startMonthly(context.Background())

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.middleware(s.routes()),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second, // > chstore's 15s client timeout
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}

	if cfg.TLSCertFile != "" && cfg.TLSKeyFile != "" {
		log.Printf("%s (read-only, TLS) listening on %s as ch-user=%q", version.String("website"), cfg.Listen, cfg.ClickHouse.User)
		log.Fatal(srv.ListenAndServeTLS(cfg.TLSCertFile, cfg.TLSKeyFile))
	}
	log.Printf("%s (read-only) listening on %s as ch-user=%q", version.String("website"), cfg.Listen, cfg.ClickHouse.User)
	log.Fatal(srv.ListenAndServe())
}

// parsePage parses one page template together with the shared header and footer
// (partials.html.tmpl). The page file comes first, so Execute renders the page.
func parsePage(webDir, page string) *template.Template {
	return template.Must(template.New(page).Funcs(pageFuncs).ParseFiles(filepath.Join(webDir, page), filepath.Join(webDir, "partials.html.tmpl")))
}

// pageFuncs are the functions every page template may call. version is the
// version the footer shows and sourceURL its link: the GitHub release for a
// release build, else the commit (internal/version).
var pageFuncs = template.FuncMap{
	"version":   version.Version,
	"sourceURL": version.SourceURL,
	"dev":       func() bool { return slo.DevBuild }, // red [DEV] in the header of a -tags dev build
}

// pageHead is what the shared header needs from a page. Every page data struct
// embeds it.
type pageHead struct {
	Crumb     string // page name shown after "FlashProxy SLA / "; "" for none
	Active    string // "weekly" | "monthly" | "incidents": the bracket link shown bold; "" for none
	UpdatedAt string // time of the data on the page, headTimeFmt in UTC
}

const headTimeFmt = "2006-01-02 15:04 MST" // UTC times: "2026-11-13 17:17 UTC"

func headTime(t time.Time) string { return t.UTC().Format(headTimeFmt) }

// degradedForMin is the effective number of consecutive minutes above the
// threshold that make a package degraded, as the pages describe it: the
// configured slo.degraded_for_min, or 5 (slo's withDefaults value) when unset.
// The SLA page and its FAQ data state 5 as contract text and do not use it.
func degradedForMin(cfg Config) int {
	if cfg.SLO.DegradedForMin <= 0 {
		return 5
	}
	return cfg.SLO.DegradedForMin
}

// routes registers every route. An exact pattern wins over the "/" subtree, so a
// package named like a route cannot take it over.
func (s *server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/overview", s.handleOverview)
	mux.HandleFunc("/api/monthly", s.handleMonthlyAPI)
	mux.HandleFunc("/api/weekly", s.handleWeeklyAPI)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/series", s.handleSeries)
	mux.HandleFunc("/api/scenarios", s.handleScenarios)
	mux.HandleFunc("/api/events", s.handleEvents)
	mux.HandleFunc("/api/ledger", s.handleLedger)
	mux.HandleFunc("/api/meta", s.handleMeta)
	mux.HandleFunc("/healthz", s.handleReady) // readiness: checks ClickHouse
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	mux.HandleFunc("/robots.txt", s.handleRobots)
	mux.HandleFunc("/sitemap.xml", s.handleSitemap)
	mux.HandleFunc("/llms.txt", s.handleLLMs)
	mux.HandleFunc("/sla", s.handleSLA)
	mux.HandleFunc("/incidents", s.handleIncidents)
	mux.HandleFunc("/weekly", s.handleWeekly)
	mux.HandleFunc("/monthly", s.handleMonthlyRedirect)
	mux.HandleFunc("/monthly/", s.handleMonthly)
	mux.HandleFunc("/", s.handleRoot) // SSR for "/", three static files, /<package> detail pages
	return mux
}

// middleware adds panic recovery and baseline security headers to every response.
func (s *server) middleware(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				log.Printf("panic %s %s: %v", r.Method, r.URL.Path, v)
				// Overrides any success Cache-Control the handler set before it
				// panicked (it has no effect once the header was written).
				httpError(w, "internal error", http.StatusInternalServerError)
			}
		}()
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		if r.TLS != nil {
			hd.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		}
		h.ServeHTTP(w, r)
	})
}

// A dev build (-tags dev) installs beside the published one: its binary is
// website-dev, its pages web-dev/ and its config website-dev.json (package
// flashproxy-sla-dev, deploy/build-deb.sh -p sla-dev), so its defaults never pick up
// the published site's files.
func defaultWebDir() string {
	if slo.DevBuild {
		return "web-dev"
	}
	return "web"
}

func defaultConfigPath() string {
	if slo.DevBuild {
		return "config/website-dev.json"
	}
	return "config/website.json"
}

func loadConfig(p string) Config {
	b, err := os.ReadFile(p)
	if err != nil {
		log.Fatalf("read config: %v", err)
	}
	b = []byte(os.ExpandEnv(string(b)))
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		log.Fatalf("parse config: %v", err)
	}
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if err := checkSiteConfig(&c); err != nil {
		log.Fatalf("config: %v (check for unset ${ENV})", err)
	}
	if c.WebDir == "" {
		c.WebDir = defaultWebDir()
	}
	if c.ClickHouse.URL == "" || c.ClickHouse.User == "" || c.ClickHouse.DB == "" {
		log.Fatalf("config: clickhouse url/db/user must be set (check for unset ${ENV})")
	}
	if err := checkPackageAlts(c.Packages); err != nil {
		log.Fatalf("config: %v", err)
	}
	if err := slo.SetDevExcludeTargets(c.DevExcludeTargets); err != nil {
		log.Fatalf("config: %v", err)
	}
	if slo.DevBuild {
		log.Printf("DEV BUILD: availability counts every through-proxy probe per vantage-minute (excluded targets %q); NOT the published SLA rule", c.DevExcludeTargets)
	}
	c.SLO.PackageDegradedMs = slo.PackageTargets(c.Packages)
	if err := slo.CheckPackageDegradedMs(c.SLO.PackageDegradedMs); err != nil {
		log.Fatalf("config: packages target_ms: %v", err)
	}
	_, ignored := slo.UsableTargets(c.SLO.PackageDegradedMs)
	for _, pkg := range ignored {
		log.Printf("config: packages[%q]: target_ms %v is not a whole number >= 1, ignored (global degraded_avg_ms applies)", pkg, c.SLO.PackageDegradedMs[pkg])
	}
	// slo.package_down_success_pct: per-package Down threshold, same check as the
	// worker. Both configs must carry the same map, or the page (status, uptime,
	// incidents, credits) and the worker's events and alerts disagree on Down.
	if err := slo.CheckPackageDownSuccessPct(c.SLO.PackageDownSuccessPct); err != nil {
		log.Fatalf("config: %v", err)
	}
	downPkgs := make([]string, 0, len(c.SLO.PackageDownSuccessPct))
	for pkg := range c.SLO.PackageDownSuccessPct {
		downPkgs = append(downPkgs, pkg)
	}
	sort.Strings(downPkgs)
	for _, pkg := range downPkgs {
		log.Printf("config: package %q Down threshold %v%% connect success (global %v%%)", pkg, c.SLO.PackageDownSuccessPct[pkg], c.SLO.DownSuccessPct)
	}
	return c
}

// errorCacheControl is the Cache-Control of an error that cost no query (a bad
// parameter, a page not served, data still warming up) and of /healthz: no
// browser or CDN may keep it, so the next request asks the origin again.
const errorCacheControl = "no-store"

// queryErrorCacheControl is the Cache-Control of an error that did cost a query.
// The CDN keeps it for a minute, so a failing ClickHouse is not asked again by
// every request. A heavier query has a longer one (incidentsErrorCacheControl).
const queryErrorCacheControl = "public, max-age=60"

// negativeCacheControl is the Cache-Control of the unknown-package 404: a
// negative answer that may be cached briefly, so a package that starts
// reporting data appears within a minute.
const negativeCacheControl = "public, max-age=60"

// httpError is http.Error with Cache-Control: no-store, for an error that cost no
// query. One that did goes through queryError (or unknownPackage).
func httpError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Cache-Control", errorCacheControl)
	http.Error(w, msg, code)
}

// queryError is the 502 of a request that has already queried ClickHouse, with
// the negative cache time its query deserves.
func queryError(w http.ResponseWriter, msg, cacheControl string) {
	w.Header().Set("Cache-Control", cacheControl)
	http.Error(w, msg, http.StatusBadGateway)
}

// errorNoStoreWriter sets Cache-Control: no-store on any error status. It wraps
// http.ServeFile, which (Go 1.23+) deletes Cache-Control before writing an error,
// so a missing static file would otherwise be a 404 with no Cache-Control.
type errorNoStoreWriter struct{ http.ResponseWriter }

func (w errorNoStoreWriter) WriteHeader(code int) {
	if code >= 400 {
		w.Header().Set("Cache-Control", errorCacheControl)
	}
	w.ResponseWriter.WriteHeader(code)
}

// notFound is http.NotFound with Cache-Control: no-store.
func notFound(w http.ResponseWriter) {
	httpError(w, "404 page not found", http.StatusNotFound)
}

// unknownPackage is the 404 for a well-formed package name with no probe rows:
// same body as notFound, but cacheable for negativeCacheControl.
func unknownPackage(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", negativeCacheControl)
	http.Error(w, "404 page not found", http.StatusNotFound)
}

// fail logs the real error server-side and returns a generic message — never leak
// ClickHouse SQL/schema/hostnames to the public.
func (s *server) fail(w http.ResponseWriter, where string, err error) {
	log.Printf("%s: %v", where, err)
	queryError(w, "upstream query failed", queryErrorCacheControl)
}

// renderHTML executes tmpl into a buffer first, so the success headers are set
// only on a complete page. A render error is logged and answered with a 502
// (queryErrorCacheControl: most pages have queried by then, generic body); no
// partial page is written.
func renderHTML(w http.ResponseWriter, tmpl *template.Template, data any, cacheControl, where string) {
	renderHTMLOr(w, tmpl, data, cacheControl, queryErrorCacheControl, where)
}

// renderHTMLOr is renderHTML with the Cache-Control of the 502.
func renderHTMLOr(w http.ResponseWriter, tmpl *template.Template, data any, cacheControl, errCacheControl, where string) {
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		log.Printf("render %s: %v", where, err)
		queryError(w, "page temporarily unavailable", errCacheControl)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", cacheControl)
	w.Write(buf.Bytes())
}

func (s *server) handleStatus(w http.ResponseWriter, r *http.Request) {
	rows, err := slo.FetchAlts(r.Context(), s.ch, s.cfg.ClickHouse.DB, s.cfg.SLO, false, s.cfg.Packages)
	if err != nil {
		s.fail(w, "status query", err)
		return
	}
	writeJSON(w, map[string]any{"generated_at": nowRFC(), "packages": rows})
}

// component is one package: headline from its best vantage + the per-vantage detail.
type component struct {
	Package        string  `json:"package"`
	DisplayName    string  `json:"display_name"` // name to show; equals Package when unmapped
	Status         string  `json:"status"`
	DefaultVantage string  `json:"default_vantage"`
	ResponseMsAvg  float64 `json:"response_ms_avg"`
	SuccessPct     float64 `json:"success_pct"`
	Samples        uint64  `json:"samples"`
	UptimePct      float64 `json:"uptime_pct"`  // the window's minutes with data only; not shown, not the SLA figure
	DegradedMs     float64 `json:"degraded_ms"` // effective Degraded threshold (display)
	// Month is the SLA figure shown on the card: the current month's (T − I) / T
	// (monthFigure), absent while there is none.
	Month    *monthFigureView `json:"month,omitempty"`
	Bars     []slo.Bar        `json:"bars"`
	Vantages []vantageView    `json:"vantages"`
}

type vantageView struct {
	Vantage       string    `json:"vantage"`
	Status        string    `json:"status"`
	ResponseMsAvg float64   `json:"response_ms_avg"`
	SuccessPct    float64   `json:"success_pct"`
	Samples       uint64    `json:"samples"`
	AgeSeconds    int64     `json:"age_seconds"`
	UptimePct     float64   `json:"uptime_pct"`
	Bars          []slo.Bar `json:"bars"`
}

func (s *server) handleOverview(w http.ResponseWriter, r *http.Request) {
	// windowMin is the number of minute blocks every overview value uses. The window is
	// fetched and classified with DegradedForMin warm-up minutes before the window and
	// one spare minute after it, then each package is trimmed to exactly windowMin
	// blocks: the newest block is dropped if it has no data yet (race), the rest from
	// the oldest end (slo.RollupPackagesTrimAlts). Package and vantage bars of a
	// component are the same blocks; align them by each bar's t.
	const windowMin = 90
	// Cross-vantage rollup: a package is Down only when ALL vantages are down. The
	// bars/status/uptime are the package-level (cross-vantage) values; per-vantage
	// detail is still returned for the UI toggle.
	prs, err := slo.RollupPackagesTrimAlts(r.Context(), s.ch, s.cfg.ClickHouse.DB, windowMin, s.cfg.SLO, s.cfg.Packages)
	if err != nil {
		s.fail(w, "overview query", err)
		return
	}
	comps := make([]component, 0, len(prs))
	statuses := make([]string, 0, len(prs))
	now := s.monthly.clock()
	snap, _ := s.monthly.get() // one snapshot for every card's month figure
	for _, pr := range prs {
		views := make([]vantageView, len(pr.Vantages))
		for i, vr := range pr.Vantages {
			views[i] = vantageView{
				Vantage: vr.Vantage, Status: vr.Current.Status,
				ResponseMsAvg: vr.Current.ResponseMsAvg, SuccessPct: vr.Current.SuccessPct,
				Samples: vr.Current.Samples, AgeSeconds: vr.Current.AgeSeconds,
				UptimePct: vr.UptimePct, Bars: vr.Bars,
			}
		}
		comps = append(comps, component{
			Package: pr.Package, DisplayName: s.cfg.DisplayName(pr.Package),
			Status: pr.Status, DefaultVantage: pr.BestVantage,
			ResponseMsAvg: pr.ResponseMsAvg, SuccessPct: pr.SuccessPct,
			Samples: pr.Samples, UptimePct: pr.UptimePct, Bars: pr.Bars, Vantages: views,
			DegradedMs: s.cfg.SLO.DegradedThresholdFor(pr.Package),
		})
		if m, ok := monthFigure(snap, pr.Package, pr.Bars, now); ok {
			comps[len(comps)-1].Month = newMonthFigureView(m)
		}
		statuses = append(statuses, pr.Status)
	}
	status, label := slo.Overall(statuses)
	writeJSONCache(w, "public, max-age=14", map[string]any{
		"generated_at":   nowRFC(),
		"window_minutes": windowMin,
		"bucket_seconds": 60,
		"overall":        map[string]string{"status": status, "label": label},
		"components":     comps,
	})
}

func (s *server) handleSeries(w http.ResponseWriter, r *http.Request) {
	pkg := r.URL.Query().Get("package")
	if !pkgRe.MatchString(pkg) {
		httpError(w, "bad package", http.StatusBadRequest)
		return
	}
	mins := 360
	if v := r.URL.Query().Get("minutes"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 60*24*7 { // cap at 7 days
			mins = n
		}
	}
	vantageFilter := ""
	if v := r.URL.Query().Get("vantage"); v != "" {
		if !pkgRe.MatchString(v) {
			httpError(w, "bad vantage", http.StatusBadRequest)
			return
		}
		vantageFilter = fmt.Sprintf(" AND vantage = '%s'", v)
	}
	// Response time (round-trip through the proxy to the nearest origin and back =
	// ttfb_ms): via proxy vs the direct no-proxy baseline. Two series keyed by scenario.
	sql := fmt.Sprintf(`SELECT scenario,
  toUInt32(toUnixTimestamp(toStartOfMinute(ts))) AS t,
  round(avg(ttfb_ms), 1) AS value
FROM %s.probe_raw
WHERE scenario IN ('connect', 'connect_direct') AND %s%s AND ts > now() - INTERVAL %d MINUTE
GROUP BY scenario, t ORDER BY scenario, t`, s.cfg.ClickHouse.DB, s.pkgWhere(pkg, fmt.Sprintf("%d MINUTE", mins)), vantageFilter, mins)
	rows, err := s.ch.QueryJSON(r.Context(), sql)
	if err != nil {
		s.fail(w, "series query", err)
		return
	}
	series := map[string][]map[string]any{}
	for _, m := range rows {
		sc := chstore.Str(m, "scenario")
		series[sc] = append(series[sc], map[string]any{"t": chstore.Num(m, "t"), "value": chstore.Num(m, "value")})
	}
	writeJSONCache(w, "public, max-age=29", map[string]any{"package": pkg, "minutes": mins, "series": series})
}

// handleScenarios returns per-archetype-scenario stats for one package (optionally
// one vantage) over the last 10 minutes.
func (s *server) handleScenarios(w http.ResponseWriter, r *http.Request) {
	pkg := r.URL.Query().Get("package")
	if !pkgRe.MatchString(pkg) {
		httpError(w, "bad package", http.StatusBadRequest)
		return
	}
	vf := ""
	if v := r.URL.Query().Get("vantage"); v != "" {
		if !pkgRe.MatchString(v) {
			httpError(w, "bad vantage", http.StatusBadRequest)
			return
		}
		vf = fmt.Sprintf(" AND vantage = '%s'", v)
	}
	sql := fmt.Sprintf(`SELECT scenario,
  toUInt32(count())                      AS samples,
  round(100 * sum(success) / count(), 2) AS success_pct,
  round(avg(connect_ms), 1)              AS connect_ms_avg,
  round(avg(dial_ms), 1)                 AS dial_ms_avg,
  round(quantile(0.5)(connect_ms), 1)    AS connect_ms_median,
  round(quantile(0.5)(ttfb_ms), 1)       AS ttfb_ms_median,
  round(avg(throughput_mbps), 1)         AS throughput_mbps_avg,
  round(quantile(0.5)(total_ms), 1)      AS total_ms_median
FROM %s.probe_raw
WHERE %s%s AND ts > now() - INTERVAL 10 MINUTE
GROUP BY scenario ORDER BY scenario`, s.cfg.ClickHouse.DB, s.pkgWhere(pkg, "10 MINUTE"), vf)
	rows, err := s.ch.QueryJSON(r.Context(), sql)
	if err != nil {
		s.fail(w, "scenarios query", err)
		return
	}
	writeJSONCache(w, "public, max-age=29", map[string]any{"package": pkg, "scenarios": rows})
}

func (s *server) handleEvents(w http.ResponseWriter, r *http.Request) {
	rows, err := s.ch.QueryJSON(r.Context(), fmt.Sprintf(
		`SELECT toUInt32(toUnixTimestamp(ts)) AS t, type, package, message, stream, toUInt64(seq) AS seq FROM %s.events ORDER BY ts DESC LIMIT 100`,
		s.cfg.ClickHouse.DB))
	if err != nil {
		s.fail(w, "events query", err)
		return
	}
	writeJSON(w, map[string]any{"events": rows})
}

// handleLedger exposes the integrity ledger's current state: per-stream chain heads
// and the most recent signed checkpoints, so anyone can spot-check the chain or run
// the full verifier (cmd/verify).
func (s *server) handleLedger(w http.ResponseWriter, r *http.Request) {
	heads, err := s.ch.LedgerHeads(r.Context())
	if err != nil {
		s.fail(w, "ledger heads", err)
		return
	}
	cps, err := s.ch.QueryJSON(r.Context(), fmt.Sprintf(
		`SELECT stream, toUInt64(seq) AS seq, entry_hash, toUInt32(toUnixTimestamp(ts)) AS ts, pubkey_id, signature
		 FROM %s.ledger_checkpoints ORDER BY signed_at DESC LIMIT 50`, s.cfg.ClickHouse.DB))
	if err != nil {
		s.fail(w, "ledger checkpoints", err)
		return
	}
	hs := map[string]map[string]any{}
	for stream, h := range heads {
		hs[stream] = map[string]any{"seq": h.Seq, "entry_hash": h.EntryHash}
	}
	writeJSON(w, map[string]any{
		"heads":          hs,
		"checkpoints":    cps,
		"pubkey":         s.cfg.LedgerPubKey,
		"verify_command": "go run github.com/flashproxy/flashproxy-status/cmd/verify@latest -ch <public-ch-url> -user <public-user> -pass <public-pass>",
	})
}

func (s *server) handleMeta(w http.ResponseWriter, r *http.Request) {
	// Per-package keys and effective Degraded thresholds, published with the global
	// thresholds so the verdict stays reproducible from data alone.
	type metaPkg struct {
		Short    string  `json:"short"`
		Alt      string  `json:"alt,omitempty"` // old key merged into short, when one applies
		TargetMs float64 `json:"target_ms"`     // effective Degraded threshold (ms)
	}
	pkgs := make([]metaPkg, 0, len(s.cfg.Packages))
	for _, p := range s.cfg.Packages {
		pkgs = append(pkgs, metaPkg{Short: p.Short, Alt: s.cfg.altKey(p.Short), TargetMs: s.cfg.SLO.DegradedThresholdFor(p.Short)})
	}
	pub := s.cfg.SLO
	pub.PackageDegradedMs = nil // published per package in "packages" below
	meta := map[string]any{
		"version":           version.Version(),  // build version (deploy/version.sh; release tag v<version>)
		"revision":          version.Revision(), // git commit of the build, "" when unknown
		"public_clickhouse": s.cfg.PublicClickHouse,
		"slo":               pub,
		// The SLA's Monthly Availability ((T − I) / T over every minute of the
		// calendar month) and how /monthly shows it; the short windows use the
		// minutes-with-data uptime instead.
		"availability": slo.MonthAvailabilityDefinition,
		"packages":     pkgs,
		"integrity": map[string]any{
			"pubkey":            s.cfg.LedgerPubKey,
			"ledger_table":      "sla.ledger",
			"checkpoints_table": "sla.ledger_checkpoints",
			"row_canonical":     "ts_unix|vantage|package|scenario|proto|target|ip_version|success|error_type|dial_ms|connect_ms|ttfb_ms|total_ms|bytes|throughput_mbps(3dp)",
			"batch_hash":        "sha256( sort(canonical rows) joined by '\\n' )",
			"entry_hash":        "sha256( stream|seq|prev_hash|batch_hash|ts_first|ts_last|row_count )",
			"checkpoint_sig":    "ed25519 over 'ckpt|stream|seq|entry_hash|ts'",
			"note":              "Tamper-evidence: any altered/deleted/reordered row breaks the recomputed hashes vs the signed checkpoints. Run cmd/verify to check independently.",
		},
	}
	if slo.DevBuild { // only a dev build says so; the published API is unchanged
		meta["dev_build"] = true
		// The dev rule's target filter, so a dev verdict is reproducible from /api/meta.
		ex := slo.DevExcludeTargets()
		if ex == nil {
			ex = []string{} // [] not null: "nothing excluded" is explicit
		}
		meta["dev_exclude_targets"] = ex
	}
	writeJSON(w, meta)
}

// --- SEO / GEO: server-side rendered home + crawler files ---

type idxProduct struct {
	Name        string // raw package key (URL, data-pkg)
	DisplayName string
	Status      string
	StatusLabel string
	AvgMs       int
	Vantage     string
	DegradedMs  string // effective Degraded threshold, formatted for display
}

type idxData struct {
	pageHead
	SiteURL       string
	OverallStatus string
	OverallLabel  string
	Updated       string
	Products      []idxProduct
	JSONLD        template.JS
	VantageCount  int    // distinct vantages currently reporting
	VantagesText  string // human list, e.g. "Ashburn, Dallas and Frankfurt"
}

// vantageList collects the distinct vantage labels currently in the data (aws-
// prefix stripped, capitalized, sorted) and a human-readable join, so copy that
// names the vantages stays accurate as the fleet changes — no hardcoded cities.
func vantageList(prs []slo.PackageRollup) (int, string) {
	seen := map[string]bool{}
	var names []string
	for _, pr := range prs {
		for _, v := range pr.Vantages {
			n := strings.TrimPrefix(v.Vantage, "aws-")
			if n == "" || seen[n] {
				continue
			}
			seen[n] = true
			if r := []rune(n); len(r) > 0 { // capitalize first letter
				r[0] = unicode.ToUpper(r[0])
				n = string(r)
			}
			names = append(names, n)
		}
	}
	sort.Strings(names)
	switch len(names) {
	case 0:
		return 0, "multiple regions"
	case 1:
		return 1, names[0]
	case 2:
		return 2, names[0] + " and " + names[1]
	default:
		return len(names), strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
	}
}

const jsonLD = `[
{"@context":"https://schema.org","@type":"Organization","name":"FlashProxy","url":"{operator_url}","description":"High-performance HTTP and SOCKS5 proxies with Shared ISP, Datacenter, IPv6 Datacenter, and IPv6 Residential IP options."},
{"@context":"https://schema.org","@type":"WebSite","name":"FlashProxy SLA","url":"{site_url}"},
{"@context":"https://schema.org","@type":"FAQPage","mainEntity":[
{"@type":"Question","name":"Is FlashProxy operational right now?","acceptedAnswer":{"@type":"Answer","text":"FlashProxy's live operational status, uptime, and latency are published on {site_host} and updated continuously from US and EU vantage points."}},
{"@type":"Question","name":"What proxy products does FlashProxy offer?","acceptedAnswer":{"@type":"Answer","text":"FlashProxy offers Shared ISP proxies (USA and EU), Datacenter proxies, IPv6 Datacenter proxies, and IPv6 Residential proxies, over HTTP and SOCKS5."}},
{"@type":"Question","name":"How is FlashProxy uptime and latency measured?","acceptedAnswer":{"@type":"Answer","text":"Synthetic probes run continuously from multiple regions, measuring round-trip response time through the proxy, gateway network round-trip, throughput, success rate, and a direct no-proxy baseline for each product. The methodology is open source and the measurements are integrity-protected by a signed, hash-chained ledger."}}
]}
]`

var statusLabel = map[string]string{
	"operational": "Operational", "degraded": "Degraded",
	"down": "Down", "no_data": "No data",
}

const slaJSONLD = `[
{"@context":"https://schema.org","@type":"Organization","name":"FlashProxy","url":"{operator_url}"},
{"@context":"https://schema.org","@type":"WebPage","name":"FlashProxy Service Level Agreement","url":"{site_url}/sla","description":"FlashProxy's 100% uptime guarantee with automatic, proportional compensation, independently verifiable via open-source monitoring and a public, integrity-protected metrics database."},
{"@context":"https://schema.org","@type":"FAQPage","mainEntity":[
{"@type":"Question","name":"Does FlashProxy offer an uptime SLA?","acceptedAnswer":{"@type":"Answer","text":"Yes. FlashProxy guarantees 100% availability on Datacenter, IPv6 Datacenter, Shared ISP USA, IPv6 Residential, Shared ISP EU, Residential, Residential Lite, and Mobile, with automatic, proportional compensation for any qualifying downtime or degradation."}},
{"@type":"Question","name":"How does FlashProxy compensate for downtime?","acceptedAnswer":{"@type":"Answer","text":"Per-GB plans receive automatic account credits scaled to monthly availability. The time-based Unlimited tiers of covered products receive an automatic SLA credit based on total plan cost; the separate Unlimited Residential and Premium Unlimited Residential products are not covered. Degradation (best-vantage average round-trip response time above the product's Degraded threshold for 5 consecutive minutes: 50 ms for most products, 1000 ms for Residential and Residential Lite, 2000 ms for Mobile) counts at half weight."}},
{"@type":"Question","name":"Is FlashProxy's SLA independently verifiable?","acceptedAnswer":{"@type":"Answer","text":"Yes. The monitoring system is fully open source, and the ClickHouse metrics database that powers {site_host} is publicly readable and integrity-protected by a signed, hash-chained ledger, so anyone can reproduce every availability figure and confirm the data has not been tampered with."}}
]}
]`

// buildIndex computes a current snapshot (best vantage per product) for SSR. It
// returns an error when the rollup query fails; callers answer 502 (no-store)
// instead of serving an "Awaiting Data" page. An empty but successful rollup is
// not an error.
func (s *server) buildIndex(r *http.Request) (idxData, error) {
	// One clock reading for the header and the body: the time this snapshot was taken.
	now := headTime(time.Now())
	d := idxData{pageHead: pageHead{UpdatedAt: now}, SiteURL: s.cfg.SiteURL, OverallStatus: "no_data", OverallLabel: "Awaiting Data", Updated: "Updated " + now, JSONLD: s.cfg.ld(jsonLD)}
	prs, err := slo.RollupPackagesShown(r.Context(), s.ch, s.cfg.ClickHouse.DB, 15, s.cfg.SLO, s.cfg.Packages)
	if err != nil {
		return d, err
	}
	statuses := []string{}
	for _, pr := range prs {
		d.Products = append(d.Products, idxProduct{
			Name: pr.Package, DisplayName: s.cfg.DisplayName(pr.Package),
			Status: pr.Status, StatusLabel: statusLabel[pr.Status],
			AvgMs: int(pr.ResponseMsAvg + 0.5), Vantage: strings.TrimPrefix(pr.BestVantage, "aws-"),
			DegradedMs: fmtMs(s.cfg.SLO.DegradedThresholdFor(pr.Package)),
		})
		statuses = append(statuses, pr.Status)
	}
	if len(statuses) > 0 {
		d.OverallStatus, d.OverallLabel = slo.Overall(statuses)
	}
	d.VantageCount, d.VantagesText = vantageList(prs)
	return d, nil
}

func fmtMs(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// --- Package detail page (/<package>) ---

type pkgVantage struct {
	Vantage string
	Short   string // "aws-" prefix stripped
	Best    bool
}

type pkgData struct {
	pageHead
	SiteURL        string
	Package        string
	Name           string // display name
	DegradedMs     string
	DegradedForMin int
	DefaultVantage string
	Vantages       []pkgVantage
}

// packageExists reports whether pkg has any probe row in the last 7 days, under
// its own key or its configured alt key (packages[].alt). pkg must already match
// pkgRe (no quotes), the same rule the API handlers rely on; altKey checks the alt.
func (s *server) packageExists(ctx context.Context, pkg string) (bool, error) {
	match := fmt.Sprintf("package = '%s'", pkg)
	if alt := s.cfg.altKey(pkg); alt != "" {
		match = fmt.Sprintf("package IN ('%s', '%s')", pkg, alt)
	}
	rows, err := s.ch.QueryJSON(ctx, fmt.Sprintf(
		`SELECT 1 AS ok FROM %s.probe_raw WHERE %s AND ts > now() - INTERVAL 7 DAY LIMIT 1`,
		s.cfg.ClickHouse.DB, match))
	if err != nil {
		return false, err
	}
	return len(rows) > 0, nil
}

func (s *server) handlePackage(w http.ResponseWriter, r *http.Request, pkg string) {
	ok, err := s.packageExists(r.Context(), pkg)
	if err != nil {
		s.fail(w, "package lookup", err)
		return
	}
	if !ok {
		// Well-formed name with no probe rows: 404 with a short public TTL (a
		// negative answer; a new package appears within a minute).
		unknownPackage(w)
		return
	}
	d := pkgData{
		// SSR time; app.js replaces it on every overview refresh.
		pageHead: pageHead{Crumb: s.cfg.DisplayName(pkg), UpdatedAt: headTime(time.Now())},
		SiteURL:  s.cfg.SiteURL, Package: pkg, Name: s.cfg.DisplayName(pkg),
		DegradedMs:     fmtMs(s.cfg.SLO.DegradedThresholdFor(pkg)),
		DegradedForMin: degradedForMin(s.cfg),
	}
	// Vantage chips: names only, from the same rollup "/" renders. Best-effort: on
	// error (or no recent data) the page renders without chips and charts all vantages.
	prs, rollupErr := slo.RollupPackagesAlts(r.Context(), s.ch, s.cfg.ClickHouse.DB, 15, s.cfg.SLO, s.cfg.Packages)
	if rollupErr != nil {
		log.Printf("package vantages: %v", rollupErr)
	} else {
		for _, pr := range prs {
			if pr.Package != pkg {
				continue
			}
			for _, v := range pr.Vantages {
				best := v.Vantage == pr.BestVantage
				if best {
					d.DefaultVantage = v.Vantage
				}
				d.Vantages = append(d.Vantages, pkgVantage{Vantage: v.Vantage, Short: strings.TrimPrefix(v.Vantage, "aws-"), Best: best})
			}
		}
	}
	cc := "public, max-age=300"
	switch {
	case rollupErr != nil:
		// Degraded best-effort page: the rollup failed, so it is kept as
		// briefly as an error of that query.
		cc = queryErrorCacheControl
	case len(d.Vantages) == 0:
		// The rollup had nothing for this package: revalidate, do not keep the
		// chip-less page.
		cc = "no-cache"
	}
	renderHTML(w, s.pkgTmpl, d, cc, "package")
}

func (s *server) handleRoot(w http.ResponseWriter, r *http.Request) {
	switch p := r.URL.Path; p {
	case "/":
	case "/app.js", "/bars.js", "/weekly.js", "/style.css", "/favicon.svg":
		// Only these files are public; the templates in web_dir are not served.
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		http.ServeFile(errorNoStoreWriter{w}, r, filepath.Join(s.cfg.WebDir, p[1:]))
		return
	default:
		// Exactly one segment that is a valid package name, else 404. Dot-leading
		// names and web_dir template names are never packages.
		name := p[1:]
		if !pkgRe.MatchString(name) || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".tmpl") {
			notFound(w)
			return
		}
		// Old (alt) key of a package: temporary redirect to its short key, before
		// the package page. Identity pairs have no alt key and are not redirected.
		if short := s.cfg.shortKey(name); short != name {
			w.Header().Set("Cache-Control", "no-cache")
			http.Redirect(w, r, "/"+short, http.StatusFound)
			return
		}
		s.handlePackage(w, r, name)
		return
	}
	d, err := s.buildIndex(r)
	if err != nil {
		s.fail(w, "buildIndex", err)
		return
	}
	renderHTML(w, s.tmpl, d, "public, max-age=30", "index")
}

// slaData is the /sla page: the index snapshot plus the configured links the
// agreement names.
type slaData struct {
	idxData
	SiteHost     string
	TermsURL     string
	ContactEmail string
	PublicCH     publicCH
}

func (s *server) handleSLA(w http.ResponseWriter, r *http.Request) {
	d, err := s.buildIndex(r)
	if err != nil {
		s.fail(w, "buildIndex (sla)", err)
		return
	}
	d.JSONLD = s.cfg.ld(slaJSONLD)
	d.Crumb = "Service Level Agreement"
	v := slaData{idxData: d, SiteHost: s.cfg.SiteHost(), TermsURL: s.cfg.TermsURL, ContactEmail: s.cfg.ContactEmail, PublicCH: s.cfg.PublicClickHouse}
	renderHTML(w, s.slaTmpl, v, "public, max-age=300", "sla")
}

// --- Past incidents (human-facing downtime/degradation history) ---

type incidentView struct {
	Package       string // raw package key (data-pkg, filtering)
	Name          string // display name
	Severity      string // "down" | "degraded"
	SeverityLabel string
	Start         string // "2006-01-02 15:04 UTC"
	End           string // formatted, or "ongoing"
	Duration      string
	Ongoing       bool
	// Optional operator-authored official statement (from sla.incident_statements,
	// published via the internal dashboard). Empty when none is attached.
	Statement   string
	StatementBy string
	StatementAt string // publish date, "2006-01-02"
}

// statementRow is one published, de-duplicated editorial statement.
type statementRow struct {
	pkg             string
	start, end, pub int64
	body, author    string
}

type incidentsData struct {
	pageHead
	SiteURL    string
	Incidents  []incidentView
	Packages   []string  // filter chips: overview packages + any package with an incident
	Chips      []pkgChip // Packages in the same order, with display names
	Total      int
	WindowDays int
	JSONLD     template.JS

	DegradedForMin int // degradedForMin, for the intro text
}

// pkgChip is one filter chip: raw key for data-pkg, display name for the label.
type pkgChip struct {
	Package string
	Name    string
}

const incidentsJSONLD = `[
{"@context":"https://schema.org","@type":"WebPage","name":"FlashProxy SLA — Past Incidents","url":"{site_url}/incidents","description":"History of FlashProxy proxy downtime and degradation incidents, detected automatically by an open-source prober and committed to a public, signed, hash-chained integrity ledger."}
]`

func humanDur(sec int64) string {
	if sec < 60 {
		if sec < 1 {
			sec = 1
		}
		return fmt.Sprintf("%ds", sec)
	}
	m := sec / 60
	if m < 60 {
		return fmt.Sprintf("%dm", m)
	}
	h := m / 60
	m %= 60
	if h < 24 {
		if m > 0 {
			return fmt.Sprintf("%dh %dm", h, m)
		}
		return fmt.Sprintf("%dh", h)
	}
	dd := h / 24
	h %= 24
	if h > 0 {
		return fmt.Sprintf("%dd %dh", dd, h)
	}
	return fmt.Sprintf("%dd", dd)
}

// incidentsWindowMin bounds how far back /incidents enumerates incidents. They are
// computed in ClickHouse by slo.FetchIncidentsAlts (slo.IncidentsSQL over probe_raw),
// which mirrors slo.RollupIncidentsAlts — the SAME cross-vantage rollup, minute
// rounding and thresholds the credit engine (flash-staff-dash) uses — so a given
// outage yields an identical (type, window) in both, rather than the monitor's
// coarser, debounced event log. Only the incident rows leave ClickHouse, not the
// per-minute series.
const incidentsWindowMin = 30 * 24 * 60 // 30 days

// incidentsQueryTimeout bounds the incident query of one request, below the
// website profile's 30 s max_execution_time.
const incidentsQueryTimeout = 25 * time.Second

// Cache-Control of /incidents. The page is not cached in the process: every
// request queries ClickHouse, and the CDN (Cloudflare) caches the 200 response.
// The data changes minute by minute (ongoing incidents, durations), so 60 s is
// the freshness target for browsers (max-age) and shared caches (s-maxage).
const incidentsCacheControl = "public, max-age=60, s-maxage=60"

// incidentsErrorCacheControl is the Cache-Control of a failed /incidents. Its query
// reads the whole window and may run for incidentsQueryTimeout, the heaviest of any
// request, so a failure is kept longer than a page.
const incidentsErrorCacheControl = "public, max-age=300"

// buildIncidents enumerates Down/Degraded incidents over the window (rolled up in
// ClickHouse from probe_raw by the published cross-vantage SLA contract), newest
// first, and attaches any operator-authored official statement. It returns an
// error only when the incident query fails; chips and statements are best-effort.
func (s *server) buildIncidents(r *http.Request) (incidentsData, error) {
	d := incidentsData{
		pageHead:       pageHead{Active: "incidents", UpdatedAt: headTime(time.Now())},
		SiteURL:        s.cfg.SiteURL,
		WindowDays:     incidentsWindowMin / (24 * 60),
		DegradedForMin: degradedForMin(s.cfg),
		JSONLD:         s.cfg.ld(incidentsJSONLD),
	}
	ctx, cancel := context.WithTimeout(r.Context(), incidentsQueryTimeout)
	incs, err := slo.FetchIncidentsAlts(ctx, s.ch, s.cfg.ClickHouse.DB, incidentsWindowMin, s.cfg.SLO, s.cfg.Packages)
	cancel()
	if err != nil {
		return d, err
	}
	// Filter chips come from the overview component list (same 90 min window), so a
	// package without incidents still gets one. Best-effort.
	seenPkg := map[string]bool{}
	if prs, err := slo.RollupPackagesAlts(r.Context(), s.ch, s.cfg.ClickHouse.DB, 90, s.cfg.SLO, s.cfg.Packages); err != nil {
		log.Printf("buildIncidents packages: %v", err)
	} else {
		for _, pr := range prs {
			if !seenPkg[pr.Package] {
				seenPkg[pr.Package] = true
				d.Packages = append(d.Packages, pr.Package)
			}
		}
	}
	for _, in := range incs {
		if !seenPkg[in.Package] {
			seenPkg[in.Package] = true
			d.Packages = append(d.Packages, in.Package)
		}
	}
	// Chip order: packages with a down incident, then degraded-only, then the rest;
	// by name within each group, so the order is the same on every render.
	pkgRank := map[string]int{}
	for _, in := range incs {
		switch in.Type {
		case "down":
			pkgRank[in.Package] = 2
		case "degraded":
			if pkgRank[in.Package] < 1 {
				pkgRank[in.Package] = 1
			}
		}
	}
	sort.SliceStable(d.Packages, func(i, j int) bool {
		a, b := d.Packages[i], d.Packages[j]
		if pkgRank[a] != pkgRank[b] {
			return pkgRank[a] > pkgRank[b]
		}
		return a < b
	})
	for _, p := range d.Packages {
		d.Chips = append(d.Chips, pkgChip{Package: p, Name: s.cfg.DisplayName(p)})
	}
	sort.Slice(incs, func(i, j int) bool { return incs[i].Start > incs[j].Start })
	nowMin := time.Now().UTC().Unix()
	nowMin -= nowMin % 60
	stmts := s.loadStatements(r.Context())
	for _, in := range incs {
		ongoing := in.End >= nowMin // last impacted minute is the current minute
		endStr := time.Unix(in.End, 0).UTC().Format("2006-01-02 15:04 MST")
		dur := in.End - in.Start
		if ongoing {
			endStr = "ongoing"
			dur = nowMin + 60 - in.Start
		}
		v := incidentView{
			Package:       in.Package,
			Name:          s.cfg.DisplayName(in.Package),
			Severity:      in.Type,
			SeverityLabel: statusLabel[in.Type],
			Start:         time.Unix(in.Start, 0).UTC().Format("2006-01-02 15:04 MST"),
			End:           endStr,
			Duration:      humanDur(dur),
			Ongoing:       ongoing,
		}
		if st := bestStatement(stmts, in.Package, in.Start, in.End); st != nil {
			v.Statement = st.body
			v.StatementBy = st.author
			if st.pub > 0 {
				v.StatementAt = time.Unix(st.pub, 0).UTC().Format("2006-01-02")
			}
		}
		d.Incidents = append(d.Incidents, v)
	}
	d.Total = len(d.Incidents)
	return d, nil
}

// loadStatements reads published, de-duplicated editorial statements. It is
// best-effort: if the table is absent (pre-migration) or the query errors, it logs
// and returns nil so the page still renders incidents without statements.
func (s *server) loadStatements(ctx context.Context) []statementRow {
	rows, err := s.ch.QueryJSON(ctx, fmt.Sprintf(
		`SELECT package,
		        toUInt32(toUnixTimestamp(argMax(period_start, updated_at))) AS pstart,
		        toUInt32(toUnixTimestamp(argMax(period_end, updated_at)))   AS pend,
		        argMax(body, updated_at)   AS body,
		        argMax(author, updated_at) AS author,
		        toUInt32(toUnixTimestamp(argMax(published_at, updated_at))) AS pub
		 FROM %s.incident_statements
		 GROUP BY dedupe_key, package
		 HAVING body != ''`,
		s.cfg.ClickHouse.DB))
	if err != nil {
		log.Printf("incident statements (non-fatal): %v", err)
		return nil
	}
	out := make([]statementRow, 0, len(rows))
	for _, m := range rows {
		out = append(out, statementRow{
			pkg:    s.cfg.shortKey(chstore.Str(m, "package")), // incidents carry the short key
			start:  chstore.Int64(m, "pstart", &err),
			end:    chstore.Int64(m, "pend", &err),
			body:   chstore.Str(m, "body"),
			author: chstore.Str(m, "author"),
			pub:    chstore.Int64(m, "pub", &err),
		})
	}
	if err != nil {
		log.Printf("incident statements (non-fatal): %v", err)
		return nil
	}
	return out
}

// statementMatchTolerance: the dashboard and the monitor detect the same outage
// independently, so their incident windows differ by seconds-to-minutes at the
// edges (and can be adjacent rather than overlapping). Attach a statement to the
// nearest incident of the same package within this gap. Incidents for one package
// are normally spaced far apart, so this won't cross-link distinct incidents.
const statementMatchTolerance = int64(30 * 60)

// bestStatement returns the statement for pkg closest in time to the incident
// [start,end] (gap 0 when they overlap), within statementMatchTolerance; ties broken
// by most-recently published. Returns nil if none is close enough.
func bestStatement(stmts []statementRow, pkg string, start, end int64) *statementRow {
	var best *statementRow
	bestGap := int64(1) << 62
	for i := range stmts {
		st := &stmts[i]
		if st.pkg != pkg {
			continue
		}
		gap := int64(0) // distance between the two intervals; 0 if they overlap
		if st.start > end {
			gap = st.start - end
		} else if start > st.end {
			gap = start - st.end
		}
		if gap > statementMatchTolerance {
			continue
		}
		if gap < bestGap || (gap == bestGap && best != nil && st.pub > best.pub) {
			bestGap, best = gap, st
		}
	}
	return best
}

// handleIncidents renders the page into a buffer first (renderHTML), so the
// success Cache-Control is set only on a complete page; a query or render
// failure is a 502 with a generic body, never an empty page.
func (s *server) handleIncidents(w http.ResponseWriter, r *http.Request) {
	d, err := s.buildIncidents(r)
	if err != nil {
		log.Printf("buildIncidents: %v", err)
		incidentsError(w)
		return
	}
	renderHTMLOr(w, s.incTmpl, d, incidentsCacheControl, incidentsErrorCacheControl, "incidents")
}

func incidentsError(w http.ResponseWriter) {
	queryError(w, "incidents temporarily unavailable", incidentsErrorCacheControl)
}

// handleReady is a readiness probe: it confirms ClickHouse is reachable (cached for
// a few seconds so a load balancer polling it can't hammer the DB), so a degraded
// instance is pulled out of rotation instead of serving 502s.
func (s *server) handleReady(w http.ResponseWriter, r *http.Request) {
	s.readyMu.Lock()
	fresh := time.Since(s.readyAt) < 5*time.Second
	ok := s.readyOK
	s.readyMu.Unlock()
	if !fresh {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		_, err := s.ch.QueryJSON(ctx, "SELECT 1 AS ok")
		cancel()
		ok = err == nil
		if err != nil {
			log.Printf("readiness: clickhouse unreachable: %v", err)
		}
		s.readyMu.Lock()
		s.readyAt, s.readyOK = time.Now(), ok
		s.readyMu.Unlock()
	}
	if !ok {
		httpError(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	fmt.Fprint(w, "ok")
}

func (s *server) handleRobots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, `User-agent: *
Allow: /

# AI / answer engines (explicitly welcomed for GEO)
User-agent: GPTBot
Allow: /
User-agent: OAI-SearchBot
Allow: /
User-agent: ChatGPT-User
Allow: /
User-agent: ClaudeBot
Allow: /
User-agent: PerplexityBot
Allow: /
User-agent: Google-Extended
Allow: /
User-agent: CCBot
Allow: /

Sitemap: %s/sitemap.xml
`, s.cfg.SiteURL)
}

func (s *server) handleSitemap(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	today := time.Now().UTC().Format("2006-01-02")
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>%s/</loc><lastmod>%s</lastmod><changefreq>hourly</changefreq><priority>1.0</priority></url>
  <url><loc>%s/sla</loc><lastmod>%s</lastmod><changefreq>monthly</changefreq><priority>0.9</priority></url>
  <url><loc>%s/incidents</loc><lastmod>%s</lastmod><changefreq>hourly</changefreq><priority>0.7</priority></url>
  <url><loc>%s/weekly</loc><lastmod>%s</lastmod><changefreq>hourly</changefreq><priority>0.6</priority></url>
%s</urlset>
`, s.cfg.SiteURL, today, s.cfg.SiteURL, today, s.cfg.SiteURL, today, s.cfg.SiteURL, today, s.monthlySitemap(today))
}

// monthlySitemap lists every month page served, newest first: the current month
// changes hourly, past months at most until they are final.
func (s *server) monthlySitemap(today string) string {
	lo, cur, _ := s.monthRange(s.monthly.clock())
	var b strings.Builder
	for m := cur; !m.Before(lo); m = m.AddDate(0, -1, 0) {
		freq, prio := "hourly", "0.6"
		if !m.Equal(cur) {
			freq, prio = "monthly", "0.4"
		}
		fmt.Fprintf(&b, "  <url><loc>%s%s</loc><lastmod>%s</lastmod><changefreq>%s</changefreq><priority>%s</priority></url>\n", s.cfg.SiteURL, monthPath(m), today, freq, prio)
	}
	return b.String()
}

func (s *server) handleLLMs(w http.ResponseWriter, r *http.Request) {
	d, err := s.buildIndex(r)
	if err != nil {
		s.fail(w, "buildIndex (llms)", err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "# FlashProxy SLA\n\n")
	fmt.Fprintf(w, "> Live uptime and latency for FlashProxy's proxy network, measured continuously by synthetic probes from %d global vantage points (%s).\n\n", d.VantageCount, d.VantagesText)
	fmt.Fprintf(w, "Current overall status: %s (%s).\n\n", d.OverallLabel, d.Updated)
	fmt.Fprintf(w, "## Products monitored\n\n")
	for _, p := range d.Products {
		fmt.Fprintf(w, "- %s: %s, ~%dms avg connect (best vantage: %s)\n", p.Name, p.StatusLabel, p.AvgMs, p.Vantage)
	}
	fmt.Fprintf(w, "\n## What is measured\n\nPer product, per vantage: average round-trip response time (the time the proxy takes to establish the upstream connection), gateway network round-trip (TCP connect RTT), throughput (streaming and large-object), high-frequency small-payload setup, broad scraping reachability, long-session stability, and a direct (no-proxy) baseline for comparison.\n\n")
	fmt.Fprintf(w, "## Integrity\n\nEvery measurement is committed to a public, append-only, Ed25519-signed hash-chained ledger, so anyone can verify the data has not been tampered with.\n\n")
	fmt.Fprintf(w, "## SLA\n\nFlashProxy backs these products with a 100%% uptime guarantee and automatic, proportional compensation. Full terms: %s/sla\n\n", s.cfg.SiteURL)
	fmt.Fprintf(w, "## Source\n\nThis status page is open source and fully reproducible: %s — and the metrics database is publicly readable.\n", "https://github.com/flashproxy-web/flashproxy-sla")
}

func writeJSON(w http.ResponseWriter, v any) { writeJSONCache(w, "no-cache", v) }

// writeJSONCache is writeJSON with an explicit Cache-Control. It is only called on
// success; error responses go through httpError / s.fail, which set no-store.
func writeJSONCache(w http.ResponseWriter, cacheControl string, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", cacheControl)
	_ = json.NewEncoder(w).Encode(v)
}

func nowRFC() string { return time.Now().UTC().Format(time.RFC3339) }
