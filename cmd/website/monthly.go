package main

// /monthly/YYYY-MM: the current calendar month (UTC) of every package. Only
// the current month has a page (the database keeps 400 days, but past months are
// not served yet); the URL still names the month, so a page cannot
// change meaning when the month turns: after the turn the old month's URL is a
// 404 and /monthly (the header link, a redirect) points at the new one. The same
// rows, blocks and events as /weekly (buildPeriod), with blocks of 8 hours
// aligned to the month: 00:00, 08:00 and 16:00 UTC each day, 84 to 93 blocks.
// Blocks that have not started yet are drawn empty ("not yet"), not as no data.
//
// The minutes come from slo.RollupPackagesRange, which classifies them with the
// same code as the overview and /weekly, fetching one package at a time (a month
// is about a million minute rows). The month is cached and refreshed in the
// background; requests never query.
//
// Each row's figure is the SLA's Monthly Availability (slo.MonthAvailability):
// (T − I) / T with T = every minute of the month and I = Down + ½·Degraded, a
// minute without data counting as available; while the month runs also the
// figure so far, (E − I) / E, and the coverage. Figures are rounded down for
// display and are not final until the month's end + slo.MonthFinalAfter. The
// pooled "All products" line stays the minutes-with-data summary.

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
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
	monthlyMaxEvents  = 20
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
			row, evs := buildRow(pr, cfg, bucketMonth(pr.Bars, from, to, monthlyBlockMin), monthlyCurOpenEnd)
			ma := slo.MonthAvailabilityFromBars(pr.Bars, from, to, now)
			row.Month = &ma
			return row, evs
		}
		d := buildPeriod(prs, s.cfg, rowOf, monthlyMaxEvents)
		d.MonthStart = from
		ma := slo.MonthAvailabilityFromBars(nil, from, to, now)
		d.MonthEnded, d.MonthFinal, d.MonthFinalAt = ma.Ended, ma.Final, ma.FinalAt
		return d, nil
	}
}

// monthDue reports whether the cache needs a refresh: nothing cached, another
// month cached (the month turned), or older than monthlyEvery.
func monthDue(c *weeklyCache, start time.Time) bool {
	d, ok := c.get()
	return !ok || d.MonthStart != start.Unix() || c.clock().Sub(d.FetchedAt) >= monthlyEvery
}

// refreshMonthly refreshes the current month when it is due. A failed refresh is
// retried at the next tick (one minute).
func (s *server) refreshMonthly(ctx context.Context) {
	cur := monthStart(s.monthly.clock())
	if monthDue(s.monthly, cur) {
		_ = s.monthly.refresh(ctx, s.fetchMonth(cur))
	}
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
}

// handleMonthlyRedirect serves /monthly: a 302 to the current month, no-cache (it
// changes when the month does). The query is ignored.
func (s *server) handleMonthlyRedirect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	http.Redirect(w, r, monthPath(monthStart(s.monthly.clock())), http.StatusFound)
}

// handleMonthly serves /monthly/YYYY-MM from the cache. It never queries. Any
// month but the current one (malformed, past or future) is a 404; the current
// month not fetched yet (after a start or the month's turn) answers "warming up".
func (s *server) handleMonthly(w http.ResponseWriter, r *http.Request) {
	seg := strings.TrimPrefix(r.URL.Path, "/monthly/")
	now := s.monthly.clock()
	start := monthStart(now)
	if !monthPathRe.MatchString(seg) || seg != start.Format(monthlyPathFmt) {
		notFound(w)
		return
	}
	d, ok := s.monthly.get()
	if !ok || d.MonthStart != start.Unix() {
		w.Header().Set("Retry-After", "15")
		httpError(w, "monthly data is warming up", http.StatusServiceUnavailable)
		return
	}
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
		Stale:    now.Sub(d.FetchedAt) > monthlyStale,
		JSONLD:   template.JS(ld),

		DegradedForMin: degradedForMin(s.cfg),

		TotalMin: int((start.AddDate(0, 1, 0).Unix() - start.Unix()) / 60),
		FinalAt:  time.Unix(d.MonthFinalAt, 0).UTC().Format(weeklyTimeFmt),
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
