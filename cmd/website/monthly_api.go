package main

// /api/monthly: one month's figure of every package over time, as JSON: the current
// month, or the one named with ?month=YYYY-MM (the months /monthly/YYYY-MM serves).
// The same cached rows as /monthly/YYYY-MM (weeklyData, blocks of 8 hours); it
// never queries. Each block carries the SLA's Monthly Availability as it stood at
// the block's end, so a client can draw the month without doing the SLA math.

import (
	"net/http"
	"time"

	"github.com/flashproxy/flashproxy-status/internal/slo"
)

// monthlyAPICacheControl is /api/monthly's header while the month can change; the cache
// behind it is refreshed every monthlyEvery. A final month has monthlyFinalCacheControl.
const monthlyAPICacheControl = "public, max-age=60"

// monthlyBlockView is one started block of a package.
type monthlyBlockView struct {
	Start       int64 `json:"start"` // unix
	End         int64 `json:"end"`   // unix, exclusive; the newest block's lies after data_end while it runs
	DownMin     int   `json:"down_minutes"`
	DegradedMin int   `json:"degraded_minutes"`
	NoDataMin   int   `json:"no_data_minutes"`
	// Pct is (T − I) / T × 100 with I = the impact minutes from the month's start
	// to this block's end, rounded down to 3 decimals. Not the block's own uptime.
	Pct string `json:"availability_pct"`
}

type monthlyPackageView struct {
	Package     string             `json:"package"`
	DisplayName string             `json:"display_name"`
	Month       *monthFigureView   `json:"month"`
	Blocks      []monthlyBlockView `json:"blocks"`
}

// monthlyBlocks are the started blocks of a row with the running figure. The page's
// blocks also count a minute still in progress, the SLA figure only completed ones
// (slo.MonthAvailabilityFromBars). That minute is always in the newest block, which
// therefore gets what the month has beyond the blocks before it: the blocks always
// add up to m, and the newest one's figure is m's.
func monthlyBlocks(blocks []weeklyBlock, m slo.MonthAvailability) []monthlyBlockView {
	out := []monthlyBlockView{}
	for _, b := range blocks {
		if b.Future {
			break // blocks are in time order: nothing after it has started
		}
		out = append(out, monthlyBlockView{Start: b.Start, End: b.End, DownMin: b.Down, DegradedMin: b.Deg, NoDataMin: b.NoData})
	}
	down, deg := 0, 0
	for i := range out {
		b := &out[i]
		if i == len(out)-1 {
			b.DownMin, b.DegradedMin = m.DownMin-down, m.DegradedMin-deg
		}
		down += b.DownMin
		deg += b.DegradedMin
		b.Pct = slo.MonthAvailability{TotalMin: m.TotalMin, Impact2: 2*down + deg}.PctText()
	}
	return out
}

// handleMonthlyAPI serves /api/monthly[?month=YYYY-MM] from the month's cache: 400 for a
// malformed month, 404 for one outside the served range, 503 until it is cached (after a
// start, the month's turn, or the first request for an older month), no-store while the
// refresh is failing (data_as_of then tells the age).
func (s *server) handleMonthlyAPI(w http.ResponseWriter, r *http.Request) {
	now := s.monthly.clock()
	start := monthStart(now)
	if q := r.URL.Query(); q.Has("month") {
		var ok bool
		if start, ok = parseMonth(q.Get("month")); !ok {
			httpError(w, "month must be YYYY-MM", http.StatusBadRequest)
			return
		}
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
	pkgs := make([]monthlyPackageView, 0, len(d.Rows))
	for _, row := range d.Rows {
		if row.Month == nil {
			continue
		}
		pkgs = append(pkgs, monthlyPackageView{
			Package: row.Package, DisplayName: row.Name,
			Month: newMonthFigureView(*row.Month), Blocks: monthlyBlocks(row.Blocks, *row.Month),
		})
	}
	cc := monthlyAPICacheControl
	switch {
	case d.MonthFinal:
		cc = monthlyFinalCacheControl
	case now.Sub(d.FetchedAt) > monthlyStale:
		cc = errorCacheControl
	}
	writeJSONCache(w, cc, map[string]any{
		"month":         start.Format(monthlyPathFmt),
		"start":         d.MonthStart,
		"end":           start.AddDate(0, 1, 0).Unix(),
		"data_as_of":    d.FetchedAt.UTC().Format(time.RFC3339),
		"block_minutes": monthlyBlockMin,
		"packages":      pkgs,
	})
}
