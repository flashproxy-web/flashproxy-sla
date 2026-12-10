package main

// Past months of /monthly/YYYY-MM. The current month has its own cache
// (s.monthly, refreshed every 5 minutes); every earlier month that is served has
// one here. A past month is refreshed every 5 minutes until it is final (its end +
// slo.MonthFinalAfter), gets one last refresh after that, and is then kept as it is:
// a final month never changes. Requests never query: the previous month is kept
// warm on every tick, an older month is built in the background the first time it
// is asked for (the request answers "warming up" until then), one per tick.
//
// The months served are [first, current]: first is the month of the earliest
// probe row, but never a month that began more than probeRetention ago (the TTL
// has deleted part of it, and its deleted minutes would count as available).

import (
	"context"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/flashproxy/flashproxy-status/internal/chstore"
	"github.com/flashproxy/flashproxy-status/internal/slo"
)

const (
	// probeRetention is probe_raw's TTL (schema/clickhouse.sql: ts + INTERVAL 400 DAY).
	probeRetention = 400 * 24 * time.Hour
	// monthlyFinalCacheControl is the header of a final month: it never changes.
	monthlyFinalCacheControl = "public, max-age=86400"
	// monthNavWidth is the number of month links the selector shows.
	monthNavWidth = 3
)

// monthArchive holds the past months' caches and the first month with data.
// A nil archive serves no past month.
type monthArchive struct {
	mu      sync.Mutex
	first   int64     // unix start of the month of the earliest probe row; 0 = no rows
	known   bool      // first has been read at least once
	checked time.Time // when first was last read
	months  map[int64]*weeklyCache
	want    map[int64]bool // past months asked for and not cached yet
}

func newMonthArchive() *monthArchive {
	return &monthArchive{months: map[int64]*weeklyCache{}, want: map[int64]bool{}}
}

// firstMonth returns the first month with data and whether it is known.
func (a *monthArchive) firstMonth() (int64, bool) {
	if a == nil {
		return 0, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.first, a.known
}

// cache returns the cache of the month starting at start, nil when none.
func (a *monthArchive) cache(start int64) *weeklyCache {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.months[start]
}

// request marks a past month as wanted: the next tick builds it.
func (a *monthArchive) request(start int64) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.months[start] == nil {
		a.want[start] = true
	}
}

// retentionStart is the first month that began within probeRetention of now: a
// month that began earlier has lost rows to the TTL.
func retentionStart(now time.Time) time.Time {
	cut := now.Add(-probeRetention)
	m := monthStart(cut)
	if m.Before(cut) {
		m = m.AddDate(0, 1, 0)
	}
	return m
}

// monthRange is the months served at now: [lo, cur] (month starts). known is
// false while the first month with data has not been read yet; lo is then cur.
func (s *server) monthRange(now time.Time) (lo, cur time.Time, known bool) {
	cur = monthStart(now)
	first, known := s.past.firstMonth()
	if !known || first == 0 {
		return cur, cur, known
	}
	lo = time.Unix(first, 0).UTC()
	if r := retentionStart(now); lo.Before(r) {
		lo = r
	}
	if lo.After(cur) {
		lo = cur
	}
	return lo, cur, true
}

// firstDataSQL reads the earliest probe row (from the parts' minmax indexes; an
// empty table gives 0).
func firstDataSQL(db string) string {
	return fmt.Sprintf(`SELECT toUInt32(toUnixTimestamp(min(ts))) AS first FROM %s.probe_raw`, db)
}

// checkFirst reads the first month with data, at most every monthlyEvery. A
// failed read keeps the last value.
func (s *server) checkFirst(ctx context.Context, now time.Time) {
	a := s.past
	a.mu.Lock()
	fresh := a.known && now.Sub(a.checked) < monthlyEvery
	a.mu.Unlock()
	if fresh {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, weeklyFetchTimeout)
	defer cancel()
	rows, err := s.ch.QueryJSON(ctx, firstDataSQL(s.cfg.ClickHouse.DB))
	var first int64 // unix seconds, int64 like every time in this repo (chstore.Int64)
	if err == nil && len(rows) > 0 {
		first = chstore.Int64(rows[0], "first", &err)
	}
	if err != nil {
		log.Printf("monthly first-month check failed: %v", err)
		return
	}
	var m int64
	if first > 0 {
		m = monthStart(time.Unix(first, 0)).Unix()
	}
	a.mu.Lock()
	a.first, a.known, a.checked = m, true, now
	a.mu.Unlock()
}

// pastDue reports whether a past month needs a refresh: not cached, or not final
// and older than monthlyEvery. A final month is never refreshed again.
func pastDue(c *weeklyCache, now time.Time) bool {
	d, ok := c.get()
	return !ok || (!d.MonthFinal && now.Sub(d.FetchedAt) >= monthlyEvery)
}

// refreshPast refreshes the past month starting at start when it is due.
func (s *server) refreshPast(ctx context.Context, start time.Time, now time.Time) {
	a := s.past
	a.mu.Lock()
	c := a.months[start.Unix()]
	if c == nil {
		c = &weeklyCache{now: s.monthly.clock, name: "monthly " + start.Format(monthlyPathFmt), timeout: monthlyFetchTimeout}
	}
	a.mu.Unlock()
	if !pastDue(c, now) {
		return
	}
	if err := c.refresh(ctx, s.fetchMonth(start)); err != nil {
		return
	}
	a.mu.Lock()
	a.months[start.Unix()] = c
	delete(a.want, start.Unix())
	a.mu.Unlock()
}

// refreshPastMonths runs after the current month's refresh on every tick: it
// drops months that left the range, keeps the previous month warm and builds the
// oldest wanted month.
func (s *server) refreshPastMonths(ctx context.Context) {
	if s.past == nil {
		return
	}
	now := s.monthly.clock()
	s.checkFirst(ctx, now)
	lo, cur, known := s.monthRange(now)
	if !known {
		return
	}
	a := s.past
	var wanted []int64
	a.mu.Lock()
	for m := range a.months {
		if m < lo.Unix() || m >= cur.Unix() {
			delete(a.months, m)
		}
	}
	for m := range a.want {
		if m < lo.Unix() || m >= cur.Unix() {
			delete(a.want, m)
		} else {
			wanted = append(wanted, m)
		}
	}
	a.mu.Unlock()

	if prev := cur.AddDate(0, -1, 0); !prev.Before(lo) {
		s.refreshPast(ctx, prev, now)
	}
	if len(wanted) > 0 {
		sort.Slice(wanted, func(i, j int) bool { return wanted[i] < wanted[j] })
		s.refreshPast(ctx, time.Unix(wanted[0], 0).UTC(), now)
	}
}

// monthNavItem is one month link of the selector.
type monthNavItem struct {
	Path    string // /monthly/YYYY-MM
	Label   string // "Nov", or "Dec 2025" when its year is not the shown month's
	Full    string // "November 2026"
	Current bool   // the month shown
}

// monthNav is the selector of the month shown: up to monthNavWidth months around
// it within [lo, cur], and the paths of the months before and after it ("" at
// either end of the range).
func monthNav(shown, lo, cur time.Time) (items []monthNavItem, prev, next string) {
	first := shown.AddDate(0, -(monthNavWidth / 2), 0)
	if last := first.AddDate(0, monthNavWidth-1, 0); last.After(cur) {
		first = cur.AddDate(0, -(monthNavWidth - 1), 0)
	}
	if first.Before(lo) {
		first = lo
	}
	for m, k := first, 0; !m.After(cur) && k < monthNavWidth; m, k = m.AddDate(0, 1, 0), k+1 {
		label := m.Format("Jan")
		if m.Year() != shown.Year() {
			label = m.Format("Jan 2006")
		}
		items = append(items, monthNavItem{Path: monthPath(m), Label: label, Full: m.Format(monthlyTitleFmt), Current: m.Equal(shown)})
	}
	if p := shown.AddDate(0, -1, 0); !p.Before(lo) {
		prev = monthPath(p)
	}
	if n := shown.AddDate(0, 1, 0); !n.After(cur) {
		next = monthPath(n)
	}
	return items, prev, next
}

// monthFigure is the SLA figure every page shows for a package: the current
// month's Monthly Availability, (T − I) / T, from the current month's cache
// (refreshed every 5 minutes), extended with tail when given (the overview's
// classified window, so the cards follow an outage within seconds). With no
// cached month for the current month yet (start, the month's turn) the tail alone
// is used when it reaches back to the month's start. ok is false when there is no
// figure to show: nothing cached and no such tail, or a tail that leaves a gap
// after the cached data (the cache refresh failing for longer than the window).
//
// snap is the month cache's value (s.monthly.get(); nil when none), read ONCE by
// the caller for a whole response: every figure, "as of" and stale check of a
// page then comes from the same snapshot, even when a refresh lands meanwhile.
func monthFigure(snap *weeklyData, pkg string, tail []slo.Bar, now time.Time) (slo.MonthAvailability, bool) {
	cur := monthStart(now)
	from, to := cur.Unix(), cur.AddDate(0, 1, 0).Unix()
	if d := snap; d != nil && d.MonthStart == from {
		for _, r := range d.Rows {
			if r.Package == pkg && r.Month != nil {
				if tail == nil {
					return *r.Month, true
				}
				return r.Month.WithTail(tail, now)
			}
		}
	}
	if len(tail) > 0 && tail[0].T <= from {
		return slo.MonthAvailabilityFromBars(tail, from, to, now), true
	}
	return slo.MonthAvailability{}, false
}

// monthFigureView is a package's month figure in /api/overview.
type monthFigureView struct {
	Month       string  `json:"month"`            // "2026-12"
	Label       string  `json:"label"`            // "December 2026"
	Short       string  `json:"short"`            // "Dec"
	Pct         string  `json:"availability_pct"` // (T − I) / T × 100, rounded down to 3 decimals
	Final       bool    `json:"final"`
	ImpactMin   float64 `json:"impact_minutes"`
	DownMin     int     `json:"down_minutes"`
	DegradedMin int     `json:"degraded_minutes"`
	TotalMin    int     `json:"total_minutes"`
	ElapsedMin  int     `json:"elapsed_minutes"`
	DataEnd     int64   `json:"data_end"` // unix: end of the newest minute counted
}

func newMonthFigureView(m slo.MonthAvailability) *monthFigureView {
	t := time.Unix(m.Start, 0).UTC()
	return &monthFigureView{
		Month: t.Format(monthlyPathFmt), Label: t.Format(monthlyTitleFmt), Short: t.Format("Jan"),
		Pct: m.PctText(), Final: m.Final, ImpactMin: m.ImpactMin(),
		DownMin: m.DownMin, DegradedMin: m.DegradedMin, TotalMin: m.TotalMin,
		ElapsedMin: m.ElapsedMin, DataEnd: m.DataEnd,
	}
}
