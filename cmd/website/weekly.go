package main

// /weekly: the last 7 days of every package as 84 blocks of 2 hours, each
// package's SLA figure (the current month's Monthly Availability, monthFigure: a
// 7-day percentage is not shown) and the newest Down/Degraded events.
//
// Why no SQL aggregation: the minute classification is stateful (the consecutive
// degraded run, per-package thresholds, the cross-vantage Down rule, warm-up) and
// lives in internal/slo, the same code the credit engine mirrors. The page takes
// the classified package bars from slo.RollupPackagesTrimAlts and only counts
// them here, so no second copy of the rule exists. Bars and vantage detail are
// dropped before the result is cached.

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flashproxy/flashproxy-status/internal/slo"
)

const (
	weeklyWindowMin    = 7 * 24 * 60 // minutes shown per package
	weeklyBlockMin     = 120         // minutes per block; 10080 / 120 = 84 blocks
	weeklyRefresh      = 5 * time.Minute
	weeklyFetchTimeout = 25 * time.Second // below the website profile's 30 s max_execution_time
	weeklyStaleAfter   = 15 * time.Minute // 3 missed refreshes: only adds the warning line
	weeklyCacheControl = "public, max-age=3600"
	weeklyMaxEvents    = 8
	weeklyTimeFmt      = "2006-01-02 15:04 MST"
)

const weeklyJSONLD = `[
{"@context":"https://schema.org","@type":"WebPage","name":"FlashProxy SLA - Last 7 Days","url":"{site_url}/weekly","description":"Availability of every FlashProxy product over the last 7 days in 2-hour blocks, with each product's monthly availability and the downtime and degradation events of the week."}
]`

// blockEvent is one incident's share of a block.
type blockEvent struct {
	Type    string // "down" | "degraded"
	Minutes int    // minutes of that incident inside the block
}

// weeklyBlock is up to weeklyBlockMin consecutive minutes of one package.
// Op+Deg+Down+NoData is the number of minutes in the block.
type weeklyBlock struct {
	Start, End            int64 // unix; End is exclusive (last minute + 60)
	Op, Deg, Down, NoData int
	Size                  int  // minutes in a full block; 0 = weeklyBlockMin
	Future                bool // calendar block not started yet: no minutes, not "no data"
	Label                 string
	Title                 string // tooltip
	Events                []blockEvent
}

type weeklyRow struct {
	Package, Name                          string
	HasData                                bool    // false = no data minute in the whole window
	UptimePct                              float64 // slo.PackageRollup.UptimePct, unchanged
	Uptime                                 string  // "99.98%" or "no data"
	OpMin, DegradedMin, DownMin, NoDataMin int
	DownEvents, DegradedEvents             int
	Blocks                                 []weeklyBlock
	Incidents                              []slo.Incident // oldest first, all of the period
	// Month is the SLA's Monthly Availability ((T − I) / T over every minute of
	// the calendar month); /monthly only, nil on /weekly.
	Month *slo.MonthAvailability
}

type weeklyEvent struct {
	Package, Name, Severity, SeverityLabel string
	Start, End, Duration, Worst            string
	Ongoing                                bool // reaches the newest kept minute
	BeganBefore                            bool // starts at the first kept minute
	start                                  int64
}

// weeklyData is what the cache holds. It is never changed after it is published.
type weeklyData struct {
	FetchedAt              time.Time // time of the last successful refresh ("data as of")
	MonthStart             int64     // /monthly: unix start of the month shown; 0 on /weekly
	MonthEnded             bool      // /monthly: the month had ended at the refresh
	MonthFinal             bool      // /monthly: the month was final (its end + slo.MonthFinalAfter) at the refresh
	MonthFinalAt           int64     // /monthly: unix time the month's figures become final
	WindowStart, WindowEnd int64
	Overall                string // uptime pooled by minute over all packages with data
	OverallHasData         bool
	Rows                   []weeklyRow
	Events                 []weeklyEvent // newest first, at most weeklyMaxEvents
	EventsTotal            int
}

// EventsMore is the number of events not listed.
func (d *weeklyData) EventsMore() int { return d.EventsTotal - len(d.Events) }

// blockLabel names a block by its worst content, first match wins: down,
// degraded, partial data (some or all minutes empty), operational. A block is
// never labelled "no data": that is reserved for a package with no data minute
// in the whole window (weeklyRow.HasData).
func blockLabel(down, deg, noData int) string {
	switch {
	case down > 0:
		return "down"
	case deg > 0:
		return "degraded"
	case noData > 0:
		return "partial data"
	}
	return "operational"
}

// bucketBars counts minute bars into blocks of size minutes. Blocks are aligned
// to the END of bars (the newest kept minute), not to clock hours: the newest
// block is always full and only the oldest can be short. With the 10080 bars the
// rollup returns, all 84 blocks hold exactly 120 minutes. A short oldest block
// just has fewer minutes; minutes before the window are not counted as no data.
func bucketBars(bars []slo.Bar, size int) []weeklyBlock {
	if size < 1 || len(bars) == 0 {
		return nil
	}
	n := (len(bars) + size - 1) / size
	out := make([]weeklyBlock, n)
	for k := range out {
		hi := len(bars) - size*(n-1-k)
		lo := max(hi-size, 0)
		b := weeklyBlock{Start: bars[lo].T, End: bars[hi-1].T + 60, Size: size}
		countBars(&b, bars[lo:hi])
		out[k] = b
	}
	return out
}

// countBars adds the minutes of bars to b and sets its label.
func countBars(b *weeklyBlock, bars []slo.Bar) {
	for _, m := range bars {
		switch m.Status {
		case "down":
			b.Down++
		case "degraded":
			b.Deg++
		case "no_data":
			b.NoData++
		default:
			b.Op++
		}
	}
	b.Label = blockLabel(b.Down, b.Deg, b.NoData)
}

// blockTitle is the tooltip, for example
// "2026-11-12 14:05-16:05 UTC: partial data - 112 ok, 3 degraded, 5 no data; events: degraded 3 min".
func blockTitle(b weeklyBlock) string {
	size := b.Size
	if size == 0 {
		size = weeklyBlockMin
	}
	span := fmt.Sprintf("%s-%s UTC", time.Unix(b.Start, 0).UTC().Format("2006-01-02 15:04"), time.Unix(b.End, 0).UTC().Format("15:04"))
	if b.Future {
		return span + ": not yet"
	}
	var parts []string
	add := func(n int, what string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, what))
		}
	}
	add(b.Op, "ok")
	add(b.Deg, "degraded")
	add(b.Down, "down")
	add(b.NoData, "no data")
	total := b.Op + b.Deg + b.Down + b.NoData
	if total == b.NoData {
		parts = []string{fmt.Sprintf("0 of %d minutes with data", total)}
	}
	s := fmt.Sprintf("%s: %s - %s", span, b.Label, strings.Join(parts, ", "))
	if total < size {
		s += fmt.Sprintf(" (%d of %d minutes)", total, size)
	}
	const shown = 3
	for i, e := range b.Events {
		switch {
		case i == 0:
			s += "; events: "
		case i == shown:
			return s + fmt.Sprintf(", +%d more", len(b.Events)-shown)
		default:
			s += ", "
		}
		s += fmt.Sprintf("%s %d min", e.Type, e.Minutes)
	}
	return s
}

// worstReading describes an incident from the package bars inside it. Degraded:
// the highest minute average (the best-vantage average the rule reads) and the
// package limit. Down: no vantage was reachable, so there is no reading.
func worstReading(bars []slo.Bar, inc slo.Incident, thresholdMs float64) string {
	if inc.Type == "down" {
		return "no vantage reachable"
	}
	var peak float64
	for _, b := range bars {
		if b.T >= inc.Start && b.T < inc.End && b.ResponseMsAvg > peak {
			peak = b.ResponseMsAvg
		}
	}
	return fmt.Sprintf("peak %s ms (limit %s)", fmtMs(peak), fmtMs(thresholdMs))
}

// buildWeeklyRow turns one package rollup into its row and its events.
func buildWeeklyRow(pr slo.PackageRollup, cfg Config) (weeklyRow, []weeklyEvent) {
	return buildRow(pr, cfg, bucketBars(pr.Bars, weeklyBlockMin), "ongoing at data end")
}

// buildRow turns one package rollup and its blocks (made from pr.Bars) into its
// row and its events. Incidents come from the same bars as the blocks
// (slo.IncidentsFromBars). openEnd is the End text of an incident that reaches the
// newest bar.
func buildRow(pr slo.PackageRollup, cfg Config, blocks []weeklyBlock, openEnd string) (weeklyRow, []weeklyEvent) {
	row := weeklyRow{
		Package: pr.Package, Name: cfg.DisplayName(pr.Package),
		UptimePct: pr.UptimePct, Uptime: "no data",
		Blocks: blocks,
	}
	for _, b := range row.Blocks {
		row.OpMin += b.Op
		row.DegradedMin += b.Deg
		row.DownMin += b.Down
		row.NoDataMin += b.NoData
	}
	// The rollup reports 100 for a package without data; that is never shown.
	if row.HasData = row.OpMin+row.DegradedMin+row.DownMin > 0; row.HasData {
		row.Uptime = fmt.Sprintf("%.2f%%", pr.UptimePct)
	}
	var events []weeklyEvent
	row.Incidents = slo.IncidentsFromBars(pr.Package, pr.Bars)
	for _, inc := range row.Incidents {
		if inc.Type == "down" {
			row.DownEvents++
		} else {
			row.DegradedEvents++
		}
		for i := range row.Blocks {
			b := &row.Blocks[i]
			if m := int((min(inc.End, b.End) - max(inc.Start, b.Start)) / 60); m > 0 {
				b.Events = append(b.Events, blockEvent{Type: inc.Type, Minutes: m})
			}
		}
		ev := weeklyEvent{
			Package: pr.Package, Name: row.Name, Severity: inc.Type, SeverityLabel: statusLabel[inc.Type],
			Start:    time.Unix(inc.Start, 0).UTC().Format(weeklyTimeFmt),
			End:      time.Unix(inc.End, 0).UTC().Format(weeklyTimeFmt),
			Duration: humanDur(inc.End - inc.Start),
			Worst:    worstReading(pr.Bars, inc, cfg.SLO.DegradedThresholdFor(pr.Package)),
			Ongoing:  inc.End == pr.Bars[len(pr.Bars)-1].T+60,
			// At the first bar: in progress before the window only when the minute
			// before had the same status, or when that minute is unknown.
			BeganBefore: inc.Start == pr.Bars[0].T && (pr.PrevStatus == "" || pr.PrevStatus == inc.Type),
			start:       inc.Start,
		}
		if ev.Ongoing {
			ev.End = openEnd
		}
		if ev.BeganBefore {
			ev.Start = "before " + ev.Start
			ev.Duration = "at least " + ev.Duration
		}
		events = append(events, ev)
	}
	for i := range row.Blocks {
		row.Blocks[i].Title = blockTitle(row.Blocks[i])
	}
	return row, events
}

// overallUptime pools the minutes of every package with data:
// (withData − Down − ½·Degraded) / withData over the minutes with data only. The
// pages use only whether any package has data (OverallHasData, for the banner);
// the percentage is not shown (the one SLA percentage is monthFigure's).
func overallUptime(rows []weeklyRow) (string, bool) {
	var withData, down, deg int
	for _, r := range rows {
		withData += r.OpMin + r.DegradedMin + r.DownMin
		down += r.DownMin
		deg += r.DegradedMin
	}
	if withData == 0 {
		return "no data", false
	}
	return fmt.Sprintf("%.2f%%", (float64(withData)-float64(down)-0.5*float64(deg))/float64(withData)*100), true
}

// buildWeekly collapses the rollups to what the page shows: per-block counts and
// events, the newest events and the pooled uptime. It is pure.
func buildWeekly(prs []slo.PackageRollup, cfg Config) *weeklyData {
	return buildPeriod(prs, cfg, buildWeeklyRow, weeklyMaxEvents)
}

// buildPeriod is buildWeekly with the row builder and the number of events listed
// as parameters (the monthly page uses it too).
func buildPeriod(prs []slo.PackageRollup, cfg Config, rowOf func(slo.PackageRollup, Config) (weeklyRow, []weeklyEvent), maxEvents int) *weeklyData {
	d := &weeklyData{Rows: make([]weeklyRow, 0, len(prs))}
	var events []weeklyEvent
	for _, pr := range prs {
		row, evs := rowOf(pr, cfg)
		d.Rows = append(d.Rows, row)
		events = append(events, evs...)
		if n := len(pr.Bars); n > 0 {
			if d.WindowStart == 0 || pr.Bars[0].T < d.WindowStart {
				d.WindowStart = pr.Bars[0].T
			}
			d.WindowEnd = max(d.WindowEnd, pr.Bars[n-1].T+60)
		}
	}
	d.Overall, d.OverallHasData = overallUptime(d.Rows)
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].start != events[j].start {
			return events[i].start > events[j].start
		}
		return events[i].Package < events[j].Package
	})
	d.EventsTotal = len(events)
	d.Events = events[:min(len(events), maxEvents)]
	return d
}

// weeklyCache holds the last good weeklyData. Requests only read it (get); the
// background loop is the only caller that queries. A failed refresh leaves the
// stored value as it is, so the page keeps showing the last good data with its
// "data as of" time. Before the first success there is no value and the handler
// answers 503.
type weeklyCache struct {
	now     func() time.Time
	name    string        // in log lines; "" = "weekly"
	timeout time.Duration // of one whole refresh; 0 = weeklyFetchTimeout

	running sync.Mutex // held for the length of one refresh
	mu      sync.RWMutex
	val     *weeklyData
	fails   int // consecutive failed refreshes
}

func (c *weeklyCache) get() (*weeklyData, bool) {
	if c == nil { // a server built without the cache answers "warming up"
		return nil, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.val, c.val != nil
}

// clock is c.now, or time.Now for a cache built without one (or a nil cache).
func (c *weeklyCache) clock() time.Time {
	if c == nil || c.now == nil {
		return time.Now()
	}
	return c.now()
}

// safeFetch runs fetch and turns a panic in it (the rollup or buildWeekly) into
// an error. refresh runs on the background goroutine, which the request
// middleware's recover does not cover: without this a panic there would end the
// whole website process.
func safeFetch(ctx context.Context, fetch func(context.Context) (*weeklyData, error)) (d *weeklyData, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("weekly refresh panic: %v\n%s", r, debug.Stack())
			d, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()
	return fetch(ctx)
}

// refresh runs fetch once and stores its result. A call made while another
// refresh is running returns at once without fetching, so one query runs at a
// time whoever calls. A fetch that panics counts as a failed refresh.
func (c *weeklyCache) refresh(ctx context.Context, fetch func(context.Context) (*weeklyData, error)) error {
	if !c.running.TryLock() {
		return nil
	}
	defer c.running.Unlock()
	timeout, name := c.timeout, c.name
	if timeout <= 0 {
		timeout = weeklyFetchTimeout
	}
	if name == "" {
		name = "weekly"
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	d, err := safeFetch(ctx, fetch)
	if err == nil && d == nil {
		err = errors.New("no data returned")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.fails++
		log.Printf("%s refresh failed (%d): %v", name, c.fails, err)
		return err
	}
	d.FetchedAt = c.clock()
	c.val, c.fails = d, 0
	return nil
}

// loop calls run on every tick until ctx ends. Runs are sequential: a tick that
// arrives during a run waits (a time.Ticker drops further ones).
func (c *weeklyCache) loop(ctx context.Context, tick <-chan time.Time, run func(context.Context)) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			run(ctx)
		}
	}
}

// refreshWeekly is the one place that queries ClickHouse for /weekly.
func (s *server) refreshWeekly(ctx context.Context) {
	_ = s.weekly.refresh(ctx, func(ctx context.Context) (*weeklyData, error) {
		prs, err := slo.RollupPackagesTrimAlts(ctx, s.ch, s.cfg.ClickHouse.DB, weeklyWindowMin, s.cfg.SLO, s.cfg.Packages)
		if err != nil {
			return nil, err
		}
		return buildWeekly(prs, s.cfg), nil
	})
}

// startWeekly fetches once and then refreshes every weeklyRefresh, in the
// background so the rest of the site does not wait for the first fetch.
func (s *server) startWeekly(ctx context.Context) {
	go func() {
		s.refreshWeekly(ctx)
		t := time.NewTicker(weeklyRefresh)
		defer t.Stop()
		s.weekly.loop(ctx, t.C, s.refreshWeekly)
	}()
}

type weeklyView struct {
	*weeklyData
	pageHead
	SiteURL   string
	AsOf      string
	WindowEnd string // "" when no package has a bar (the template then omits it)
	Stale     bool   // the weekly refresh failing for longer than weeklyStaleAfter, or the month's for longer than monthlyStale
	JSONLD    template.JS

	DegradedForMin int // degradedForMin, for the intro text

	// The figure beside each row: the current month's Monthly Availability
	// (monthFigure), keyed by package; a package without one shows none.
	Figures    map[string]*slo.MonthAvailability
	MonthTitle string // "December 2026"
	MonthShort string // "Dec"
	MonthPath  string // /monthly/2026-12
	MonthAsOf  string // refresh time of the month's data; "" when there is none
}

// monthFigures is every row's month figure from one snapshot of the month cache.
func monthFigures(snap *weeklyData, rows []weeklyRow, now time.Time) map[string]*slo.MonthAvailability {
	out := make(map[string]*slo.MonthAvailability, len(rows))
	for _, r := range rows {
		if m, ok := monthFigure(snap, r.Package, nil, now); ok {
			out[r.Package] = &m
		}
	}
	return out
}

// handleWeekly serves the cached value. It never queries.
func (s *server) handleWeekly(w http.ResponseWriter, r *http.Request) {
	d, ok := s.weekly.get()
	if !ok {
		w.Header().Set("Retry-After", "15")
		httpError(w, "weekly data is warming up", http.StatusServiceUnavailable)
		return
	}
	v := weeklyView{
		weeklyData: d, SiteURL: s.cfg.SiteURL,
		pageHead: pageHead{Active: "weekly", UpdatedAt: headTime(d.FetchedAt)},
		AsOf:     d.FetchedAt.UTC().Format(weeklyTimeFmt),
		Stale:    s.weekly.clock().Sub(d.FetchedAt) > weeklyStaleAfter,
		JSONLD:   s.cfg.ld(weeklyJSONLD),

		DegradedForMin: degradedForMin(s.cfg),
	}
	now := s.monthly.clock()
	cur := monthStart(now)
	// One read of the month cache: the figures, "as of" and the stale check all
	// come from this snapshot, even if a refresh lands while the page is built.
	md, _ := s.monthly.get()
	v.Figures = monthFigures(md, d.Rows, now)
	v.MonthTitle, v.MonthShort, v.MonthPath = cur.Format(monthlyTitleFmt), cur.Format("Jan"), monthPath(cur)
	if md != nil && md.MonthStart == cur.Unix() {
		v.MonthAsOf = md.FetchedAt.UTC().Format(weeklyTimeFmt)
		// The figures come from the month's cache: when its refresh is failing,
		// the page is stale too (warning, no-store), as /monthly is.
		if now.Sub(md.FetchedAt) > monthlyStale {
			v.Stale = true
		}
	}
	if d.WindowEnd != 0 { // zero = no rollup rows or no bars: no window to name
		v.WindowEnd = time.Unix(d.WindowEnd, 0).UTC().Format(weeklyTimeFmt)
	}
	cc := weeklyCacheControl
	if v.Stale {
		// Refresh is failing: the last good data is still served, but no cache
		// may keep this degraded page.
		cc = errorCacheControl
	}
	renderHTML(w, s.weeklyTmpl, v, cc, "weekly")
}
