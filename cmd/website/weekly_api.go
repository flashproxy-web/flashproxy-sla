package main

// /api/weekly: the last 7 days of every package as JSON, from the same cached rows as
// /weekly; it never queries. Blocks carry minute counts, incidents their exact minutes,
// so a client can merge incidents of several packages without counting a minute twice.

import (
	"net/http"
	"time"
)

// weeklyAPICacheControl is /api/weekly's header; the cache behind it is refreshed every
// weeklyRefresh.
const weeklyAPICacheControl = "public, max-age=60"

type weeklyBlockView struct {
	Start       int64 `json:"start"` // unix
	End         int64 `json:"end"`   // unix, exclusive
	DownMin     int   `json:"down_minutes"`
	DegradedMin int   `json:"degraded_minutes"`
	NoDataMin   int   `json:"no_data_minutes"`
}

// weeklyIncidentView is a run of Down or Degraded minutes inside the window.
type weeklyIncidentView struct {
	Type  string `json:"type"`  // "down" | "degraded"
	Start int64  `json:"start"` // unix, first minute
	End   int64  `json:"end"`   // unix, exclusive
}

type weeklyPackageView struct {
	Package     string               `json:"package"`
	DisplayName string               `json:"display_name"`
	Blocks      []weeklyBlockView    `json:"blocks"`
	Incidents   []weeklyIncidentView `json:"incidents"` // oldest first, all of the window
}

func newWeeklyPackageView(row weeklyRow) weeklyPackageView {
	v := weeklyPackageView{
		Package: row.Package, DisplayName: row.Name,
		Blocks:    make([]weeklyBlockView, 0, len(row.Blocks)),
		Incidents: make([]weeklyIncidentView, 0, len(row.Incidents)),
	}
	for _, b := range row.Blocks {
		v.Blocks = append(v.Blocks, weeklyBlockView{Start: b.Start, End: b.End, DownMin: b.Down, DegradedMin: b.Deg, NoDataMin: b.NoData})
	}
	for _, inc := range row.Incidents {
		v.Incidents = append(v.Incidents, weeklyIncidentView{Type: inc.Type, Start: inc.Start, End: inc.End})
	}
	return v
}

// handleWeeklyAPI serves /api/weekly from the weekly cache: 503 until the first refresh,
// no-store while the refresh is failing (data_as_of then tells the age).
func (s *server) handleWeeklyAPI(w http.ResponseWriter, r *http.Request) {
	d, ok := s.weekly.get()
	if !ok {
		w.Header().Set("Retry-After", "15")
		httpError(w, "weekly data is warming up", http.StatusServiceUnavailable)
		return
	}
	pkgs := make([]weeklyPackageView, 0, len(d.Rows))
	for _, row := range d.Rows {
		pkgs = append(pkgs, newWeeklyPackageView(row))
	}
	cc := weeklyAPICacheControl
	if s.weekly.clock().Sub(d.FetchedAt) > weeklyStaleAfter {
		cc = errorCacheControl
	}
	writeJSONCache(w, cc, map[string]any{
		"start":         d.WindowStart,
		"end":           d.WindowEnd,
		"data_as_of":    d.FetchedAt.UTC().Format(time.RFC3339),
		"block_minutes": weeklyBlockMin,
		"packages":      pkgs,
	})
}
