package main

// /monthly: one calendar month (UTC) of every package, the current month by
// default and the previous one with ?month=previous. The same rows, blocks and
// events as /weekly (buildPeriod), with blocks of 8 hours aligned to the month:
// 00:00, 08:00 and 16:00 UTC each day, 84 to 93 blocks. Blocks of the current
// month that have not started yet are drawn empty ("not yet"), not as no data.
//
// The minutes come from slo.RollupPackagesRange, which classifies them with the
// same code as the overview and /weekly, fetching one package at a time (a month
// is about a million minute rows). Both months are cached and refreshed in the
// background; requests never query.

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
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

// monthlyCache returns the cache of the current or the previous month.
func (s *server) monthlyCache(previous bool) *weeklyCache {
	if previous {
		return s.monthPrev
	}
	return s.monthCur
}

// fetchMonth is the fetch function of one month's cache.
func (s *server) fetchMonth(start time.Time) func(context.Context) (*weeklyData, error) {
	return func(ctx context.Context) (*weeklyData, error) {
		from, to := start.Unix(), start.AddDate(0, 1, 0).Unix()
		now := s.monthCur.clock()
		prs, err := slo.RollupPackagesRange(ctx, s.ch, s.cfg.ClickHouse.DB, from, to, now, s.cfg.SLO, s.cfg.Packages)
		if err != nil {
			return nil, err
		}
		openEnd := monthlyCurOpenEnd
		if now.Unix() >= to {
			openEnd = "continues into " + time.Unix(to, 0).UTC().Format(monthlyTitleFmt)
		}
		rowOf := func(pr slo.PackageRollup, cfg Config) (weeklyRow, []weeklyEvent) {
			return buildRow(pr, cfg, bucketMonth(pr.Bars, from, to, monthlyBlockMin), openEnd)
		}
		d := buildPeriod(prs, s.cfg, rowOf, monthlyMaxEvents)
		d.MonthStart = from
		return d, nil
	}
}

// monthDue reports whether a month's cache needs a refresh: nothing cached yet,
// a different month cached (the month changed), or the value is older than every.
func monthDue(c *weeklyCache, start time.Time, every time.Duration) bool {
	d, ok := c.get()
	return !ok || d.MonthStart != start.Unix() || c.clock().Sub(d.FetchedAt) >= every
}

// refreshMonthly refreshes whichever month is due. A failed refresh is retried at
// the next tick (one minute).
func (s *server) refreshMonthly(ctx context.Context) {
	cur := monthStart(s.monthCur.clock())
	if monthDue(s.monthCur, cur, monthlyCurEvery) {
		_ = s.monthCur.refresh(ctx, s.fetchMonth(cur))
	}
	prev := monthStart(cur.Add(-time.Second))
	if monthDue(s.monthPrev, prev, monthlyPrevEvery) {
		_ = s.monthPrev.refresh(ctx, s.fetchMonth(prev))
	}
}

// startMonthly fetches both months once and then checks every minute which one is
// due, in the background.
func (s *server) startMonthly(ctx context.Context) {
	go func() {
		s.refreshMonthly(ctx)
		t := time.NewTicker(monthlyTick)
		defer t.Stop()
		s.monthCur.loop(ctx, t.C, s.refreshMonthly)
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
	Canonical string // path and query of this page
	Title     string // "November 2026"
	Previous  bool
	Months    []monthLink // previous, current
	Blocks    int         // blocks per row
	AsOf      string
	WindowEnd string
	Stale     bool
	JSONLD    template.JS
}

// handleMonthly serves the cached month. It never queries. Only ?month=previous
// and ?month=current (or no month) are pages; any other value is a 404.
func (s *server) handleMonthly(w http.ResponseWriter, r *http.Request) {
	var previous bool
	switch r.URL.Query().Get("month") {
	case "", "current":
	case "previous":
		previous = true
	default:
		notFound(w)
		return
	}
	c := s.monthlyCache(previous)
	d, ok := c.get()
	if !ok {
		w.Header().Set("Retry-After", "15")
		httpError(w, "monthly data is warming up", http.StatusServiceUnavailable)
		return
	}
	start := time.Unix(d.MonthStart, 0).UTC()
	staleAfter := monthlyCurStale
	path := "/monthly"
	if previous {
		staleAfter, path = monthlyPrevStale, "/monthly?month=previous"
	}
	// Labels of the switcher come from the cached months themselves, so a page
	// is never named after a month it does not show.
	curStart := monthStart(c.clock())
	if cd, ok := s.monthCur.get(); ok {
		curStart = time.Unix(cd.MonthStart, 0).UTC()
	}
	prevStart := monthStart(curStart.Add(-time.Second))
	if pd, ok := s.monthPrev.get(); ok {
		prevStart = time.Unix(pd.MonthStart, 0).UTC()
	}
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
	v := monthlyView{
		weeklyData: d, SiteURL: s.cfg.SiteURL, Canonical: path, Title: title, Previous: previous,
		pageHead: pageHead{Active: "monthly", UpdatedAt: headTime(d.FetchedAt)},
		Months: []monthLink{
			{Href: "/monthly?month=previous", Label: prevStart.Format(monthlyTitleFmt), Active: previous},
			{Href: "/monthly", Label: curStart.Format(monthlyTitleFmt), Active: !previous},
		},
		Blocks: blocks,
		AsOf:   d.FetchedAt.UTC().Format(weeklyTimeFmt),
		Stale:  c.clock().Sub(d.FetchedAt) > staleAfter,
		JSONLD: template.JS(ld),
	}
	if d.WindowEnd != 0 {
		v.WindowEnd = time.Unix(d.WindowEnd, 0).UTC().Format(weeklyTimeFmt)
	}
	cc := weeklyCacheControl
	if v.Stale {
		cc = errorCacheControl
	}
	renderHTML(w, s.monthlyTmpl, v, cc, "monthly")
}
