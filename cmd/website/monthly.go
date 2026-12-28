package main

// /monthly/YYYY-MM: one calendar month (UTC) of every package. Served for every
// month from the first month with data up to the current one (monthly_past.go);
// any other month is a 404. The URL names the month, so a page never changes
// meaning when the month turns: /monthly (the header link, a redirect) points at
// the current month. A selector under the header links the neighbouring months.
// The same rows, blocks and events as /weekly (buildPeriod), with blocks of 8
// hours aligned to the month: 00:00, 08:00 and 16:00 UTC each day, 84 to 93
// blocks. Blocks that have not started yet are drawn empty ("not yet"), not as no
// data.
//
// The minutes come from slo.RollupPackagesRange, which classifies them with the
// same code as the overview and /weekly, fetching one package at a time (a month
// is about a million minute rows). Every month is cached and refreshed in the
// background; requests never query.
//
// Each row's figure is the SLA's Monthly Availability (slo.MonthAvailability):
// (T − I) / T with T = every minute of the month and I = Down + ½·Degraded, a
// minute without data counting as available; while the month runs also the
// figure so far, (E − I) / E, and the coverage. Figures are rounded down for
// display and are not final until the month's end + slo.MonthFinalAfter; a past
// month is refreshed until then and kept as it is afterwards. The current month's
// rows are also the base of the figure every other page shows (monthFigure).

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/flashproxy/flashproxy-status/internal/slo"
)

const (
	monthlyBlockMin   = 8 * 60 // 3 blocks a day
	monthlyTick       = time.Minute
	monthlyEvery      = 5 * time.Minute // same cadence as /weekly
	monthlyStale      = 15 * time.Minute
	monthlyMaxEvents  = 20 // while the month runs; an ended month lists every event
	monthlyTitleFmt   = "January 2006"
	monthlyPathFmt    = "2006-01"
	monthlyCurOpenEnd = "ongoing at data end"
	// monthlyFetchTimeout bounds one whole month refresh: a discovery query and
	// one query per package group, one after another. Each query is still bounded
	// by the ClickHouse client's own timeout, so one slow query cannot take it all.
	monthlyFetchTimeout = 2 * time.Minute
)

// monthPathRe is the month segment of /monthly/YYYY-MM.
var monthPathRe = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}$`)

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

// monthPath is the page of the month starting at start.
func monthPath(start time.Time) string { return "/monthly/" + start.UTC().Format(monthlyPathFmt) }

// newMonthlyCache is the cache of the current month's page.
func newMonthlyCache(now func() time.Time) *weeklyCache {
	return &weeklyCache{now: now, name: "monthly", timeout: monthlyFetchTimeout}
}

// fetchMonth is the fetch function of the month starting at start.
func (s *server) fetchMonth(start time.Time) func(context.Context) (*weeklyData, error) {
	return func(ctx context.Context) (*weeklyData, error) {
		from, to := start.Unix(), start.AddDate(0, 1, 0).Unix()
		now := s.monthly.clock()
		t0 := time.Now()
		prs, err := slo.RollupPackagesRange(ctx, s.ch, s.cfg.ClickHouse.DB, from, to, now, s.cfg.SLO, s.cfg.Packages)
		if err != nil {
			return nil, err
		}
		log.Printf("monthly refresh %s: %d packages, %.1fs", start.UTC().Format(monthlyPathFmt), len(prs), time.Since(t0).Seconds())
		rowOf := func(pr slo.PackageRollup, cfg Config) (weeklyRow, []weeklyEvent) {
			row, evs := buildRow(pr, cfg, bucketMonth(pr.Bars, from, to, monthlyBlockMin), monthOpenEnd(to, now))
			ma := slo.MonthAvailabilityFromBars(pr.Bars, from, to, now)
			row.Month = &ma
			return row, evs
		}
		// An ended month is the record of that month and may lie outside
		// /incidents' 30 days: every event is listed. A running month keeps the cap
		// and points at /incidents for the rest.
		maxEvents := monthlyMaxEvents
		if now.Unix() >= to {
			maxEvents = math.MaxInt
		}
		d := buildPeriod(prs, s.cfg, rowOf, maxEvents)
		d.MonthStart = from
		ma := slo.MonthAvailabilityFromBars(nil, from, to, now)
		d.MonthEnded, d.MonthFinal, d.MonthFinalAt = ma.Ended, ma.Final, ma.FinalAt
		return d, nil
	}
}

// monthOpenEnd is the End text of an event that reaches a month's newest minute:
// still going on while the month runs; once it ended, the month's end (the event
// is cut there: its minutes after it belong to the next month's page, and whether
// it went on is not known from this month's data).
func monthOpenEnd(to int64, now time.Time) string {
	if now.Unix() < to {
		return monthlyCurOpenEnd
	}
	return time.Unix(to, 0).UTC().Format(weeklyTimeFmt) + " (month end)"
}

// monthDue reports whether the cache needs a refresh: nothing cached, another
// month cached (the month turned), or older than monthlyEvery.
func monthDue(c *weeklyCache, start time.Time) bool {
	d, ok := c.get()
	return !ok || d.MonthStart != start.Unix() || c.clock().Sub(d.FetchedAt) >= monthlyEvery
}

// refreshMonthly refreshes the current month when it is due, then the past
// months (refreshPastMonths). A failed refresh is retried at the next tick (one
// minute).
func (s *server) refreshMonthly(ctx context.Context) {
	cur := monthStart(s.monthly.clock())
	if monthDue(s.monthly, cur) {
		_ = s.monthly.refresh(ctx, s.fetchMonth(cur))
	}
	s.refreshPastMonths(ctx)
}

// startMonthly fetches the month once and then checks every minute whether it is
// due, in the background.
func (s *server) startMonthly(ctx context.Context) {
	go func() {
		s.refreshMonthly(ctx)
		t := time.NewTicker(monthlyTick)
		defer t.Stop()
		s.monthly.loop(ctx, t.C, s.refreshMonthly)
	}()
}

type monthlyView struct {
	*weeklyData
	pageHead
	SiteURL   string
	Canonical string // path of this page, /monthly/YYYY-MM
	Title     string // "December 2026"
	Blocks    int    // blocks per row
	AsOf      string
	WindowEnd string
	Stale     bool
	JSONLD    template.JS

	DegradedForMin int // degradedForMin, for the intro text

	TotalMin int    // minutes in the month (T)
	FinalAt  string // when the month's figures become final, "2027-01-01 06:00 UTC"

	Months             []monthNavItem // the selector's month links
	PrevPath, NextPath string         // the months before and after; "" at either end

	// InIncidents: the month overlaps /incidents' window (the last 30 days), so
	// the page may point there for events and statements.
	InIncidents bool
	// IncidentsCover: /incidents holds the whole month, so a capped list may call
	// it the full list. False from the last day of a 31-day month on, and on that
	// day already monthlyPageMaxAge early: a copy cached at render time must not
	// still say "full list" once the month's start has left the window.
	IncidentsCover bool
}

// monthlyPageMaxAge is the longest a running month's page may be served from a
// cache (weeklyCacheControl, max-age=3600).
const monthlyPageMaxAge = time.Hour

// incidentsCover reports whether /incidents' window still holds the month that
// starts at start for as long as a page rendered at now may be served.
func incidentsCover(start, now time.Time) bool {
	return !start.Before(now.Add(monthlyPageMaxAge - incidentsWindowMin*time.Minute))
}

// handleMonthlyRedirect serves /monthly: a 302 to the current month, no-cache (it
// changes when the month does). The query is ignored.
func (s *server) handleMonthlyRedirect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	http.Redirect(w, r, monthPath(monthStart(s.monthly.clock())), http.StatusFound)
}

// parseMonth reads a strict YYYY-MM (UTC).
func parseMonth(v string) (time.Time, bool) {
	if !monthPathRe.MatchString(v) {
		return time.Time{}, false
	}
	t, err := time.Parse(monthlyPathFmt, v)
	return t, err == nil
}

// monthData is the cached month starting at start, for the page and the API. served
// is false for a month outside the served range (a 404). d is nil while a served
// month is not cached yet (a 503); a past one is then built on the next tick.
func (s *server) monthData(start, now time.Time) (d *weeklyData, served bool) {
	lo, cur, known := s.monthRange(now)
	if start.After(cur) || (start.Before(lo) && (known || start.Before(retentionStart(now)))) {
		return nil, false
	}
	ok := false
	if start.Equal(cur) {
		d, ok = s.monthly.get()
	} else if known {
		if c := s.past.cache(start.Unix()); c != nil {
			d, ok = c.get()
		} else {
			s.past.request(start.Unix())
		}
	}
	if !ok || d.MonthStart != start.Unix() {
		return nil, true
	}
	return d, true
}

// handleMonthly serves /monthly/YYYY-MM from the caches. It never queries. A
// month outside [first month with data, current month] or malformed is a 404; a
// month in range that is not cached yet (after a start, the month's turn, or the
// first request for an older month) answers "warming up". While the first month
// with data is not known yet, an earlier month within the retention answers
// "warming up" too.
func (s *server) handleMonthly(w http.ResponseWriter, r *http.Request) {
	now := s.monthly.clock()
	start, ok := parseMonth(strings.TrimPrefix(r.URL.Path, "/monthly/"))
	if !ok {
		notFound(w)
		return
	}
	d, served := s.monthData(start, now)
	if !served {
		notFound(w)
		return
	}
	if d == nil {
		warmingUp(w)
		return
	}
	lo, cur, _ := s.monthRange(now)
	path := monthPath(start)
	title := start.Format(monthlyTitleFmt)
	ld, _ := json.Marshal([]map[string]string{{
		"@context": "https://schema.org", "@type": "WebPage",
		"name": "FlashProxy SLA - " + title, "url": s.cfg.SiteURL + path,
		"description": fmt.Sprintf("Availability of every FlashProxy product in %s in 8-hour blocks, with the monthly availability and the downtime and degradation events of the month.", title),
	}})
	blocks := 0
	if len(d.Rows) > 0 {
		blocks = len(d.Rows[0].Blocks)
	}
	v := monthlyView{
		weeklyData: d, SiteURL: s.cfg.SiteURL, Canonical: path, Title: title,
		pageHead: pageHead{Active: "monthly", UpdatedAt: headTime(d.FetchedAt)},
		Blocks:   blocks,
		AsOf:     d.FetchedAt.UTC().Format(weeklyTimeFmt),
		Stale:    !d.MonthFinal && now.Sub(d.FetchedAt) > monthlyStale,
		JSONLD:   template.JS(ld),

		DegradedForMin: degradedForMin(s.cfg),

		TotalMin:       int((start.AddDate(0, 1, 0).Unix() - start.Unix()) / 60),
		InIncidents:    start.AddDate(0, 1, 0).After(now.Add(-incidentsWindowMin * time.Minute)),
		IncidentsCover: incidentsCover(start, now),
		FinalAt:        time.Unix(d.MonthFinalAt, 0).UTC().Format(weeklyTimeFmt),
	}
	if !start.Before(lo) {
		v.Months, v.PrevPath, v.NextPath = monthNav(start, lo, cur)
	}
	if d.WindowEnd != 0 {
		v.WindowEnd = time.Unix(d.WindowEnd, 0).UTC().Format(weeklyTimeFmt)
	}
	cc := weeklyCacheControl
	switch {
	case d.MonthFinal:
		cc = monthlyFinalCacheControl
	case v.Stale:
		cc = errorCacheControl
	}
	renderHTML(w, s.monthlyTmpl, v, cc, "monthly")
}

// warmingUp is the 503 of a month in range whose page is not built yet.
func warmingUp(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "15")
	httpError(w, "monthly data is warming up", http.StatusServiceUnavailable)
}
