package main

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/flashproxy/flashproxy-status/internal/slo"
)

// The figure runs over the blocks: impact from the month's start over the whole
// month, half weight for Degraded, and the newest block ends at the month figure.
func TestMonthlyBlocksRunningFigure(t *testing.T) {
	bars := wkBars(mDec, 1000, "operational") // two full blocks and 40 minutes of the third
	bars[0].Status = "no_data"
	bars[10].Status = "down"
	for i := 500; i < 503; i++ {
		bars[i].Status = "degraded"
	}
	bars[999].Status = "down"
	m := slo.MonthAvailabilityFromBars(bars, mDec, mJan, time.Unix(mDec+1000*60, 0))
	got := monthlyBlocks(bucketMonth(bars, mDec, mJan, monthlyBlockMin), m)
	want := []monthlyBlockView{
		{Start: mDec, End: mDec + 480*60, DownMin: 1, NoDataMin: 1, Pct: "99.997"},
		{Start: mDec + 480*60, End: mDec + 960*60, DegradedMin: 3, Pct: "99.994"},
		{Start: mDec + 960*60, End: mDec + 1440*60, DownMin: 1, Pct: "99.992"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("blocks = %+v\nwant %+v", got, want)
	}
	if last := got[len(got)-1].Pct; last != m.PctText() {
		t.Errorf("newest block %s, month figure %s", last, m.PctText())
	}
}

// A Down minute still in progress is in the page's block but not in the SLA
// figure yet: the API leaves it out, also when it opens a new block.
func TestMonthlyBlocksMinuteInProgress(t *testing.T) {
	for _, n := range []int{600, 481} {
		bars := wkBars(mDec, n, "operational")
		bars[n-1].Status = "down"
		m := slo.MonthAvailabilityFromBars(bars, mDec, mJan, time.Unix(bars[n-1].T+30, 0))
		blocks := bucketMonth(bars, mDec, mJan, monthlyBlockMin)
		if blocks[1].Down != 1 {
			t.Fatalf("%d bars: page block = %+v, want the minute counted", n, blocks[1])
		}
		got := monthlyBlocks(blocks, m)
		if len(got) != 2 || got[1].DownMin != 0 || got[1].Pct != "100.000" {
			t.Errorf("%d bars: blocks = %+v", n, got)
		}
	}
}

func TestMonthlyBlocksEmpty(t *testing.T) {
	m := slo.MonthAvailabilityFromBars(nil, mDec, mJan, time.Unix(mDec, 0))
	if b, _ := json.Marshal(monthlyBlocks(bucketMonth(nil, mDec, mJan, monthlyBlockMin), m)); string(b) != "[]" {
		t.Errorf("no started block: %s, want []", b)
	}
}

func TestMonthlyAPI(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 30, 0, time.UTC)
	s := monthDataServer(t, func() time.Time { return now })
	checkErrorHeaders(t, "/api/monthly", serve(s, "/api/monthly"), http.StatusServiceUnavailable)

	s.refreshMonthly(context.Background())
	w := serve(s, "/api/monthly")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "public, max-age=60" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	checkNoCookieVary(t, w)
	var got struct {
		Month        string `json:"month"`
		Start        int64  `json:"start"`
		End          int64  `json:"end"`
		DataAsOf     string `json:"data_as_of"`
		BlockMinutes int    `json:"block_minutes"`
		Packages     []struct {
			Package     string             `json:"package"`
			DisplayName string             `json:"display_name"`
			Month       monthFigureView    `json:"month"`
			Blocks      []monthlyBlockView `json:"blocks"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Month != "2026-12" || got.Start != mDec || got.End != mJan || got.DataAsOf != "2026-12-09T12:00:30Z" || got.BlockMinutes != 480 || len(got.Packages) != 1 {
		t.Fatalf("got %+v", got)
	}
	p := got.Packages[0]
	if p.Package != "isp" || p.DisplayName != "ISP" || p.Month.Pct != "99.991" || p.Month.DownMin != 4 {
		t.Errorf("package = %+v", p)
	}
	// 4 down minutes on Dec 7 00:00 = block 18; the newest minute, Dec 9 11:59, is in block 25.
	if n := len(p.Blocks); n != 26 {
		t.Fatalf("%d blocks, want 26", n)
	}
	if p.Blocks[17].Pct != "100.000" || p.Blocks[18].DownMin != 4 || p.Blocks[18].Pct != "99.991" || p.Blocks[len(p.Blocks)-1].Pct != p.Month.Pct {
		t.Errorf("blocks 17, 18 = %+v %+v", p.Blocks[17], p.Blocks[18])
	}

	// The refresh fails for long: the last data, not cacheable.
	now = now.Add(monthlyStale + time.Minute)
	if w := serve(s, "/api/monthly"); w.Code != http.StatusOK || w.Header().Get("Cache-Control") != errorCacheControl {
		t.Errorf("stale: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
	// The month turned and the new one is not built yet: never last month's data.
	now = time.Date(2027, 1, 1, 0, 0, 10, 0, time.UTC)
	checkErrorHeaders(t, "/api/monthly", serve(s, "/api/monthly"), http.StatusServiceUnavailable)
}
