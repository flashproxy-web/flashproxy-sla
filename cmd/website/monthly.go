package main

// /monthly/YYYY-MM: one calendar month (UTC) of every package. Each URL names one
// month and never changes meaning, so a page cannot become wrong when the month
// turns; /monthly (the header link) and the unlinked /monthly?month=previous are
// redirects to the month they mean at the time of the request. Months from
// monthlyFirst up to the current one exist; anything else is a 404. The same rows,
// blocks and events as /weekly (buildPeriod), with blocks of 8 hours aligned to
// the month: 00:00, 08:00 and 16:00 UTC each day, 84 to 93 blocks. Blocks of the
// current month that have not started yet are drawn empty ("not yet"), not as no
// data.
//
// The minutes come from slo.RollupPackagesRange, which classifies them with the
// same code as the overview and /weekly, fetching one package at a time (a month
// is about a million minute rows). Every month is cached and refreshed in the
// background; requests never query.

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/flashproxy/flashproxy-status/internal/slo"
)

const (
	monthlyBlockMin   = 8 * 60 // 3 blocks a day
	monthlyTick       = time.Minute
	monthlyCurEvery   = 5 * time.Minute // current month: same cadence as /weekly
	monthlyPrevEvery  = time.Hour       // previous month: settled, refreshed rarely
	monthlyCurStale   = 15 * time.Minute
	monthlyPrevStale  = 3 * time.Hour
	monthlyMaxEvents  = 20
	monthlyTitleFmt   = "January 2006"
	monthlyCurOpenEnd = "ongoing at data end"
	// An event that reaches the last minute of a closed month: the rollup reads
	// no minute after the month, so it says nothing about what came next.
	monthlyClosedOpenEnd = "ongoing at month end"
)

// monthStart is the first instant of t's calendar month in UTC.
func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// bucketMonth counts minute bars into calendar blocks of size minutes from start
// to end (unix, end exclusive). Each bar goes to the block its minute falls in;
// bars outside [start, end) are ignored. A block that no bar reached is Future (it
// lies after the newest bar: the rollup gives every minute up to its newest one a
// bar, with or without data). Future means "no kept minutes yet": either the block
// has not started, or it is the block that started this minute and that minute was
// dropped by the race rule (its rows not landed yet); both read "not yet".
// The last block may be shorter than size when the
// month does not divide evenly (it never does with 8 hours: every month is whole
// days).
func bucketMonth(bars []slo.Bar, start, end int64, size int) []weeklyBlock {
	step := int64(size) * 60
	if size < 1 || end <= start {
		return nil
	}
	n := int((end - start + step - 1) / step)
	out := make([]weeklyBlock, n)
	for k := range out {
		bs := start + int64(k)*step
		out[k] = weeklyBlock{Start: bs, End: min(bs+step, end), Size: int(min(step, end-bs) / 60)}
	}
	lo := 0
	for k := range out {
		hi := lo
		for hi < len(bars) && bars[hi].T < out[k].End {
			hi++
		}
		// Skip bars before the block (only before start: bars are time ordered).
		first := lo
		for first < hi && bars[first].T < out[k].Start {
			first++
		}
		if first == hi {
			out[k].Future = true
			out[k].Label = "future"
		} else {
			countBars(&out[k], bars[first:hi])
		}
		lo = hi
	}
	return out
}

// monthlyFirst is the first month with a page. Earlier months 404.
var monthlyFirst = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// monthPathRe is the month segment of /monthly/YYYY-MM.
var monthPathRe = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}$`)

const (
	monthlyPathFmt = "2006-01"
	monthlySettle  = 24 * time.Hour // a closed month is refetched hourly this long after it ends
	monthlyFrozen  = "public, max-age=86400"
	// monthlyFetchTimeout bounds one whole month refresh: a discovery query and
	// one query per package group, one after another. Each query is still bounded
	// by the ClickHouse client's own timeout, so one slow query cannot take it all.
	monthlyFetchTimeout = 2 * time.Minute
)

// monthPath is the page of the month starting at start.
func monthPath(start time.Time) string { return "/monthly/" + start.UTC().Format(monthlyPathFmt) }

// monthCaches holds one cache per month, created on first refresh.
type monthCaches struct {
	now func() time.Time
	mu  sync.Mutex
	m   map[int64]*weeklyCache
}

func newMonthCaches(now func() time.Time) *monthCaches {
	return &monthCaches{now: now, m: map[int64]*weeklyCache{}}
}

// clock is c.now, or time.Now.
func (c *monthCaches) clock() time.Time {
	if c == nil || c.now == nil {
		return time.Now()
	}
	return c.now()
}

// get returns the month's cache, nil if it has none yet (a nil cache answers
// "warming up").
func (c *monthCaches) get(start time.Time) *weeklyCache {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[start.Unix()]
}

// ensure returns the month's cache, creating it.
func (c *monthCaches) ensure(start time.Time) *weeklyCache {
	c.mu.Lock()
	defer c.mu.Unlock()
	wc := c.m[start.Unix()]
	if wc == nil {
		wc = &weeklyCache{now: c.now, name: "monthly " + start.UTC().Format(monthlyPathFmt), timeout: monthlyFetchTimeout}
		c.m[start.Unix()] = wc
	}
	return wc
}

// monthsAvailable lists the months that have a page at now, newest first: the
// current month back to monthlyFirst.
func monthsAvailable(now time.Time) []time.Time {
	var out []time.Time
	for m := monthStart(now); !m.Before(monthlyFirst); m = m.AddDate(0, -1, 0) {
		out = append(out, m)
	}
	return out
}

// fetchMonth is the fetch function of one month's cache.
func (s *server) fetchMonth(start time.Time) func(context.Context) (*weeklyData, error) {
	return func(ctx context.Context) (*weeklyData, error) {
		from, to := start.Unix(), start.AddDate(0, 1, 0).Unix()
		now := s.months.clock()
		t0 := time.Now()
		prs, err := slo.RollupPackagesRange(ctx, s.ch, s.cfg.ClickHouse.DB, from, to, now, s.cfg.SLO, s.cfg.Packages)
		if err != nil {
			return nil, err
		}
		log.Printf("monthly refresh %s: %d packages, %.1fs", start.UTC().Format(monthlyPathFmt), len(prs), time.Since(t0).Seconds())
		openEnd := monthlyCurOpenEnd
		if now.Unix() >= to {
			openEnd = monthlyClosedOpenEnd
		}
		rowOf := func(pr slo.PackageRollup, cfg Config) (weeklyRow, []weeklyEvent) {
			return buildRow(pr, cfg, bucketMonth(pr.Bars, from, to, monthlyBlockMin), openEnd)
		}
		d := buildPeriod(prs, s.cfg, rowOf, monthlyMaxEvents)
		d.MonthStart = from
		return d, nil
	}
}

// monthState says how far a cached month is: closed (the month has ended),
// fetchedOpen (the value was fetched before it ended, so it still shows it as
// open) and settled (fetched at least monthlySettle after the end: final).
type monthState struct{ closed, fetchedOpen, settled bool }

func monthStateOf(d *weeklyData, start, now time.Time) monthState {
	end := start.AddDate(0, 1, 0)
	st := monthState{closed: !now.Before(end)}
	if d != nil {
		st.fetchedOpen = d.FetchedAt.Before(end)
		st.settled = !d.FetchedAt.Before(end.Add(monthlySettle))
	}
	return st
}

// monthDue reports whether a month's cache needs a refresh. The current month:
// nothing cached or older than monthlyCurEvery. A closed month: nothing cached,
// fetched while still open (refresh at once to close it), or not settled and
// older than monthlyPrevEvery. A settled month is never refreshed.
func monthDue(c *weeklyCache, start time.Time) bool {
	d, ok := c.get()
	if !ok {
		return true
	}
	now := c.clock()
	st := monthStateOf(d, start, now)
	switch {
	case !st.closed:
		return now.Sub(d.FetchedAt) >= monthlyCurEvery
	case st.fetchedOpen:
		return true
	case st.settled:
		return false
	}
	return now.Sub(d.FetchedAt) >= monthlyPrevEvery
}

// refreshMonthly refreshes every month that is due, newest first. A failed
// refresh is retried at the next tick (one minute).
func (s *server) refreshMonthly(ctx context.Context) {
	for _, m := range monthsAvailable(s.months.clock()) {
		c := s.months.ensure(m)
		if monthDue(c, m) {
			_ = c.refresh(ctx, s.fetchMonth(m))
		}
	}
}

// startMonthly fetches every month once and then checks every minute which one
// is due, in the background.
func (s *server) startMonthly(ctx context.Context) {
	go func() {
		s.refreshMonthly(ctx)
		t := time.NewTicker(monthlyTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.refreshMonthly(ctx)
			}
		}
	}()
}

// monthLink is one entry of the month switcher.
type monthLink struct {
	Href, Label string
	Active      bool
}

type monthlyView struct {
	*weeklyData
	pageHead
	SiteURL   string
	Canonical string      // path of this page, /monthly/YYYY-MM
	Title     string      // "November 2026"
	Closed    bool        // the month has ended
	Settled   bool        // closed and refetched after monthlySettle: final
	Months    []monthLink // previous, this, next (those that have a page)
	Blocks    int         // blocks per row
	AsOf      string
	WindowEnd string
	Stale     bool
	JSONLD    template.JS

	DegradedForMin int // degradedForMin, for the intro text
}

// handleMonthlyRedirect serves /monthly: a 302 to the current month, or with
// ?month=previous to the one before (not linked from the site; a 404 while that
// month is before monthlyFirst). ?month=current is the same as no month; any
// other value is a 404. The redirect is no-cache: it changes when the month does.
func (s *server) handleMonthlyRedirect(w http.ResponseWriter, r *http.Request) {
	target := monthStart(s.months.clock())
	switch r.URL.Query().Get("month") {
	case "", "current":
	case "previous":
		target = target.AddDate(0, -1, 0)
	default:
		notFound(w)
		return
	}
	if target.Before(monthlyFirst) {
		notFound(w)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.Redirect(w, r, monthPath(target), http.StatusFound)
}

// handleMonthly serves /monthly/YYYY-MM from the month's cache. It never
// queries. A malformed month, one before monthlyFirst or one after the current
// month is a 404; a month not fetched yet answers "warming up".
func (s *server) handleMonthly(w http.ResponseWriter, r *http.Request) {
	seg := strings.TrimPrefix(r.URL.Path, "/monthly/")
	if !monthPathRe.MatchString(seg) {
		notFound(w)
		return
	}
	start, err := time.Parse(monthlyPathFmt, seg)
	now := s.months.clock()
	if err != nil || start.Before(monthlyFirst) || start.After(monthStart(now)) {
		notFound(w)
		return
	}
	c := s.months.get(start)
	d, ok := c.get()
	if !ok {
		w.Header().Set("Retry-After", "15")
		httpError(w, "monthly data is warming up", http.StatusServiceUnavailable)
		return
	}
	st := monthStateOf(d, start, now)
	stale := false
	switch {
	case !st.closed:
		stale = now.Sub(d.FetchedAt) > monthlyCurStale
	case st.fetchedOpen: // ended, but the value still shows it open
		stale = true
	case !st.settled:
		stale = now.Sub(d.FetchedAt) > monthlyPrevStale
	}
	path := monthPath(start)
	title := start.Format(monthlyTitleFmt)
	ld, _ := json.Marshal([]map[string]string{{
		"@context": "https://schema.org", "@type": "WebPage",
		"name": "FlashProxy SLA - " + title, "url": s.cfg.SiteURL + path,
		"description": fmt.Sprintf("Availability of every FlashProxy product in %s in 8-hour blocks, with the monthly uptime and the downtime and degradation events of the month.", title),
	}})
	blocks := 0
	if len(d.Rows) > 0 {
		blocks = len(d.Rows[0].Blocks)
	}
	var months []monthLink
	for _, m := range []time.Time{start.AddDate(0, -1, 0), start, start.AddDate(0, 1, 0)} {
		if !m.Before(monthlyFirst) && !m.After(monthStart(now)) {
			months = append(months, monthLink{Href: monthPath(m), Label: m.Format(monthlyTitleFmt), Active: m.Equal(start)})
		}
	}
	v := monthlyView{
		weeklyData: d, SiteURL: s.cfg.SiteURL, Canonical: path, Title: title, Closed: st.closed, Settled: st.settled,
		pageHead: pageHead{Active: "monthly", UpdatedAt: headTime(d.FetchedAt)},
		Months:   months,
		Blocks:   blocks,
		AsOf:     d.FetchedAt.UTC().Format(weeklyTimeFmt),
		Stale:    stale,
		JSONLD:   template.JS(ld),

		DegradedForMin: degradedForMin(s.cfg),
	}
	if d.WindowEnd != 0 {
		v.WindowEnd = time.Unix(d.WindowEnd, 0).UTC().Format(weeklyTimeFmt)
	}
	cc := weeklyCacheControl
	switch {
	case stale:
		cc = errorCacheControl
	case st.settled:
		cc = monthlyFrozen
	}
	renderHTML(w, s.monthlyTmpl, v, cc, "monthly")
}
