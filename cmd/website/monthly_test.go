package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/flashproxy/flashproxy-status/internal/chstore"
	"github.com/flashproxy/flashproxy-status/internal/slo"
)

var (
	mDec = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Unix()
	mJan = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
)

// A closed month: 31 days = 93 blocks of 480 minutes on 00/08/16 UTC, none future.
func TestBucketMonthFull(t *testing.T) {
	bars := wkBars(mDec, int((mJan-mDec)/60), "operational")
	bars[480].Status = "down" // first minute of block 1
	blocks := bucketMonth(bars, mDec, mJan, monthlyBlockMin)
	if len(blocks) != 93 {
		t.Fatalf("%d blocks, want 93", len(blocks))
	}
	for k, b := range blocks {
		if b.Future || b.Op+b.Deg+b.Down+b.NoData != 480 || b.Start != mDec+int64(k)*480*60 || b.Size != 480 {
			t.Fatalf("block %d = %+v", k, b)
		}
	}
	if blocks[1].Down != 1 || blocks[1].Label != "down" || blocks[0].Label != "operational" {
		t.Errorf("block 1 = %+v", blocks[1])
	}
	if got := time.Unix(blocks[3].Start, 0).UTC().Format("2006-01-02 15:04"); got != "2026-12-02 00:00" {
		t.Errorf("block 3 starts %s, want the second day at 00:00", got)
	}
}

// The current month: blocks after the newest bar are future ("not yet"), the
// block holding the newest bar counts only its elapsed minutes.
func TestBucketMonthOpen(t *testing.T) {
	bars := wkBars(mDec, 600, "operational") // 00:00 to 09:59 on Dec 1
	bars[599].Status = "no_data"
	blocks := bucketMonth(bars, mDec, mJan, monthlyBlockMin)
	if len(blocks) != 93 {
		t.Fatalf("%d blocks, want 93", len(blocks))
	}
	if b := blocks[1]; b.Future || b.Op != 119 || b.NoData != 1 || b.Label != "partial data" {
		t.Errorf("block 1 = %+v", b)
	}
	for _, b := range blocks[2:] {
		if !b.Future || b.Op+b.NoData+b.Deg+b.Down != 0 {
			t.Fatalf("block %+v: want future", b)
		}
	}
	if got := blockTitle(blocks[2]); got != "2026-12-01 16:00-00:00 UTC: not yet" {
		t.Errorf("future title = %q", got)
	}
	if got := blockTitle(blocks[1]); !strings.Contains(got, "(120 of 480 minutes)") {
		t.Errorf("current block title = %q", got)
	}
	if bucketMonth(nil, mDec, mJan, monthlyBlockMin)[0].Future != true {
		t.Errorf("no bars: the first block is not future")
	}
	// Bars before the month are ignored.
	early := wkBars(mDec-120*60, 240, "down")
	if b := bucketMonth(early, mDec, mJan, monthlyBlockMin)[0]; b.Down != 120 {
		t.Errorf("block 0 = %+v, want only the 120 minutes inside the month", b)
	}
}

// monthServer has the monthly template and a stand-in ClickHouse that answers
// every query with no rows, so RollupPackagesRange returns the configured
// packages without data.
func monthServer(t *testing.T, now func() time.Time) *server {
	t.Helper()
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[]}`)
	}))
	t.Cleanup(ch.Close)
	return &server{
		cfg:         Config{SiteURL: "https://status.example", ClickHouse: chConn{DB: "sla"}, Packages: []slo.Package{{Short: "isp", Name: "ISP"}}},
		ch:          chstore.New(ch.URL, "sla", "u", "p"),
		monthlyTmpl: parsePage("../../web", "monthly.html.tmpl"),
		months:      newMonthCaches(now),
	}
}

// monthData is the cached value of the month starting at start, nil if none.
func monthData(s *server, start int64) *weeklyData {
	d, _ := s.months.get(time.Unix(start, 0)).get()
	return d
}

func TestMonthlyRefreshAndPages(t *testing.T) {
	now := time.Date(2027, 1, 7, 10, 30, 0, 0, time.UTC)
	s := monthServer(t, func() time.Time { return now })

	if w := wkGet(s, "/monthly/2027-01"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("before the first refresh: %d, want 503", w.Code)
	}
	s.refreshMonthly(context.Background())
	if monthData(s, mJan) == nil || monthData(s, mDec) == nil {
		t.Fatalf("months not cached")
	}
	if s.months.get(time.Unix(mDec, 0).AddDate(0, -1, 0)) != nil {
		t.Errorf("November 2026 (before monthlyFirst) was fetched")
	}

	w := wkGet(s, "/monthly/2027-01")
	body := w.Body.String()
	for _, want := range []string{
		"<title>FlashProxy SLA - January 2027</title>",
		`<a href="/monthly" class="plain bold" aria-current="page">[ Monthly ]</a>`,
		"Every product in January 2027 (UTC) so far",
		"grid-template-columns:repeat(93,1fr)",
		`class="wk-b fut"`, `<link rel="canonical" href="https://status.example/monthly/2027-01" />`,
		"No data for January 2027.",
		"rebuilt every 5 minutes",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/monthly/2027-01 lacks %q", want)
		}
	}
	if got := w.Header().Get("Cache-Control"); got != weeklyCacheControl {
		t.Errorf("current month Cache-Control = %q", got)
	}
	if n := strings.Count(body, `<div class="wk-b"`) + strings.Count(body, `<div class="wk-b fut"`); n != 93 {
		t.Errorf("/monthly/2027-01: %d blocks, want 93", n)
	}
	if strings.Contains(body, "ZgotmplZ") {
		t.Errorf("/monthly/2027-01: escaping failure")
	}
	// The month switcher is hidden (a template comment): no trace in the page.
	if strings.Contains(body, "mnav") || strings.Contains(body, "[ December 2026 ]") {
		t.Errorf("/monthly/2027-01 shows the hidden month switcher")
	}

	// December was fetched 6 days after it ended: settled, final.
	w = wkGet(s, "/monthly/2026-12")
	body = w.Body.String()
	for _, want := range []string{
		"<title>FlashProxy SLA - December 2026</title>",
		"grid-template-columns:repeat(93,1fr)",
		`href="https://status.example/monthly/2026-12"`,
		"This month is final",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("December lacks %q", want)
		}
	}
	if strings.Contains(body, `wk-b fut`) || strings.Contains(body, " so far") {
		t.Errorf("a closed month has future blocks or says so far")
	}
	if got := w.Header().Get("Cache-Control"); got != monthlyFrozen {
		t.Errorf("settled month Cache-Control = %q", got)
	}

	// /monthly and ?month=previous|current redirect, no-cache.
	for path, loc := range map[string]string{
		"/monthly":                "/monthly/2027-01",
		"/monthly?month=current":  "/monthly/2027-01",
		"/monthly?month=previous": "/monthly/2026-12",
	} {
		w := wkGet(s, path)
		if w.Code != http.StatusFound || w.Header().Get("Location") != loc || w.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("%s: %d -> %q (%q), want 302 -> %s no-cache", path, w.Code, w.Header().Get("Location"), w.Header().Get("Cache-Control"), loc)
		}
	}

	for _, bad := range []string{
		"/monthly?month=2026-11", "/monthly?month=next",
		"/monthly/2026-11", "/monthly/2027-02", "/monthly/2027-13", "/monthly/2027-1",
		"/monthly/", "/monthly/2027-01/", "/monthly/2027-01/x", "/monthly/x2027-01",
	} {
		if w := wkGet(s, bad); w.Code != http.StatusNotFound || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %q, want 404 no-store", bad, w.Code, w.Header().Get("Cache-Control"))
		}
	}

	w = wkGet(s, "/sitemap.xml")
	for _, want := range []string{"<loc>https://status.example/monthly/2027-01</loc>", "<loc>https://status.example/monthly/2026-12</loc>"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("sitemap lacks %s", want)
		}
	}
}

// ?month=previous while the previous month is before monthlyFirst: 404.
func TestMonthlyPreviousBeforeFirst(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 30, 0, 0, time.UTC)
	s := monthServer(t, func() time.Time { return now })
	if w := wkGet(s, "/monthly?month=previous"); w.Code != http.StatusNotFound {
		t.Errorf("previous of December 2026: %d, want 404", w.Code)
	}
	if w := wkGet(s, "/monthly"); w.Code != http.StatusFound || w.Header().Get("Location") != "/monthly/2026-12" {
		t.Errorf("/monthly: %d -> %q", w.Code, w.Header().Get("Location"))
	}
}

// Which month is due: the current one every 5 minutes; a closed one at once
// when its value was fetched while it was open, then hourly for a day, then never.
func TestMonthlyDue(t *testing.T) {
	now := time.Date(2026, 12, 31, 23, 50, 0, 0, time.UTC)
	s := monthServer(t, func() time.Time { return now })
	s.refreshMonthly(context.Background())
	dec := monthData(s, mDec)

	now = now.Add(4 * time.Minute)
	s.refreshMonthly(context.Background())
	if monthData(s, mDec) != dec {
		t.Errorf("current refreshed after 4 minutes")
	}

	// Month change: December is refreshed at once (it was fetched open) and
	// January is fetched; the December page is never January.
	now = time.Date(2027, 1, 1, 0, 0, 30, 0, time.UTC)
	s.refreshMonthly(context.Background())
	d := monthData(s, mDec)
	if d == dec || d.MonthStart != mDec {
		t.Fatalf("December not refreshed after it ended")
	}
	if n := len(d.Rows[0].Blocks); n != 93 || d.Rows[0].Blocks[92].Future {
		t.Errorf("December after the month change: %d blocks, last future=%v", n, d.Rows[0].Blocks[92].Future)
	}
	if j := monthData(s, mJan); j == nil || j.MonthStart != mJan {
		t.Fatalf("January not fetched")
	}
	body := wkGet(s, "/monthly/2026-12").Body.String()
	if !strings.Contains(body, "<title>FlashProxy SLA - December 2026</title>") || !strings.Contains(body, "rebuilt every hour for a day") {
		t.Errorf("December just after it ended: %s", body)
	}

	// Closed, not settled: hourly.
	dec = d
	now = now.Add(59 * time.Minute)
	s.refreshMonthly(context.Background())
	if monthData(s, mDec) != dec {
		t.Errorf("closed month refreshed before an hour")
	}
	now = now.Add(time.Minute)
	s.refreshMonthly(context.Background())
	if monthData(s, mDec) == dec {
		t.Errorf("closed month not refreshed after an hour")
	}

	// Settled (fetched a day after the end): never again.
	now = time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	s.refreshMonthly(context.Background())
	dec = monthData(s, mDec)
	if !monthStateOf(dec, time.Unix(mDec, 0), now).settled {
		t.Fatalf("December not settled at %v (fetched %v)", now, dec.FetchedAt)
	}
	now = now.Add(48 * time.Hour)
	s.refreshMonthly(context.Background())
	if monthData(s, mDec) != dec {
		t.Errorf("settled month refreshed")
	}
}

// A closed month whose only value was fetched while it was open (the refresh
// after the month change failed) is served as stale: no-store, with the warning.
func TestMonthlyFetchedOpenIsStale(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 1, 0, 0, time.UTC)
	s := monthServer(t, func() time.Time { return now })
	s.months.ensure(time.Unix(mDec, 0)).val = &weeklyData{FetchedAt: time.Date(2026, 12, 31, 23, 58, 0, 0, time.UTC), MonthStart: mDec}
	w := wkGet(s, "/monthly/2026-12")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), "Refresh is failing") {
		t.Errorf("December fetched open: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
}

// A degraded run that reaches the end of a closed month is "ongoing at month
// end": nothing after the month is read, so it is not said to continue.
func TestMonthlyOpenEndText(t *testing.T) {
	bars := wkBars(mDec, int((mJan-mDec)/60), "operational")
	for i := len(bars) - 10; i < len(bars); i++ {
		bars[i].Status = "degraded"
	}
	rowOf := func(pr slo.PackageRollup, cfg Config) (weeklyRow, []weeklyEvent) {
		return buildRow(pr, cfg, bucketMonth(pr.Bars, mDec, mJan, monthlyBlockMin), monthlyClosedOpenEnd)
	}
	d := buildPeriod([]slo.PackageRollup{{Package: "isp", UptimePct: 99, Bars: bars}}, Config{}, rowOf, monthlyMaxEvents)
	if len(d.Events) != 1 || d.Events[0].End != "ongoing at month end" {
		t.Errorf("events = %+v", d.Events)
	}
	if got := fmt.Sprint(d.Rows[0].DegradedEvents); got != "1" {
		t.Errorf("degraded events = %s", got)
	}
}

// A month refresh (several queries in a row) gets monthlyFetchTimeout, longer
// than weekly's single-query budget.
func TestMonthlyFetchTimeout(t *testing.T) {
	c := newMonthCaches(time.Now).ensure(time.Unix(mDec, 0))
	_ = c.refresh(context.Background(), func(ctx context.Context) (*weeklyData, error) {
		dl, ok := ctx.Deadline()
		if left := time.Until(dl); !ok || left <= weeklyFetchTimeout || left > monthlyFetchTimeout {
			t.Errorf("month fetch deadline in %v (ok=%v), want (%v, %v]", left, ok, weeklyFetchTimeout, monthlyFetchTimeout)
		}
		return &weeklyData{}, nil
	})
}

// An incident at the first minute of the window began before it only when the
// minute before (PrevStatus, from the warm-up) had the same status; unknown keeps
// "before".
func TestMonthlyBeganBefore(t *testing.T) {
	for _, c := range []struct {
		prev   string
		before bool
	}{{"operational", false}, {"no_data", false}, {"degraded", false}, {"down", true}, {"", true}} {
		bars := wkBars(mDec, int((mJan-mDec)/60), "operational")
		for i := 0; i < 10; i++ {
			bars[i].Status = "down"
		}
		pr := slo.PackageRollup{Package: "isp", UptimePct: 99, Bars: bars, PrevStatus: c.prev}
		row, evs := buildRow(pr, Config{}, bucketMonth(bars, mDec, mJan, monthlyBlockMin), monthlyClosedOpenEnd)
		if len(evs) != 1 || row.DownEvents != 1 {
			t.Fatalf("prev %q: events %+v", c.prev, evs)
		}
		ev := evs[0]
		if ev.BeganBefore != c.before || strings.HasPrefix(ev.Start, "before ") != c.before || strings.HasPrefix(ev.Duration, "at least ") != c.before {
			t.Errorf("prev %q: start %q duration %q began-before %v, want %v", c.prev, ev.Start, ev.Duration, ev.BeganBefore, c.before)
		}
	}
}
