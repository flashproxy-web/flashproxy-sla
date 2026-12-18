package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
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
		monthly:     newMonthlyCache(now),
		past:        newMonthArchive(),
	}
}

func TestMonthlyRefreshAndPages(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 30, 0, 0, time.UTC)
	s := monthServer(t, func() time.Time { return now })

	if w := wkGet(s, "/monthly/2026-12"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("before the first refresh: %d, want 503", w.Code)
	}
	s.refreshMonthly(context.Background())
	if d, ok := s.monthly.get(); !ok || d.MonthStart != mDec {
		t.Fatalf("cached month: %+v", d)
	}

	w := wkGet(s, "/monthly/2026-12")
	body := w.Body.String()
	for _, want := range []string{
		"<title>FlashProxy SLA - December 2026</title>",
		`<a href="/monthly" class="plain bold" aria-current="page">[ Monthly ]</a>`,
		"Every product in December 2026 (UTC) so far",
		"grid-template-columns:repeat(93,1fr)",
		`class="wk-b fut"`, `<link rel="canonical" href="https://status.example/monthly/2026-12" />`,
		"No data for December 2026.",
		"rebuilt every 5 minutes",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/monthly/2026-12 lacks %q", want)
		}
	}
	if got := w.Header().Get("Cache-Control"); got != weeklyCacheControl {
		t.Errorf("Cache-Control = %q", got)
	}
	if n := strings.Count(body, `<div class="wk-b"`) + strings.Count(body, `<div class="wk-b fut"`); n != 93 {
		t.Errorf("/monthly/2026-12: %d blocks, want 93", n)
	}
	if strings.Contains(body, "ZgotmplZ") {
		t.Errorf("/monthly/2026-12: escaping failure")
	}
	// No data before this month: the selector has only this month, both arrows off.
	if want := `<nav class="mnav" aria-label="Months"><span class="off" aria-hidden="true">[&lt;]</span> <span class="bold" aria-current="page">[Dec]</span> <span class="off" aria-hidden="true">[&gt;]</span></nav>`; !strings.Contains(body, want) {
		t.Errorf("/monthly/2026-12 lacks the one-month selector")
	}

	// /monthly redirects to the current month, no-cache, whatever the query.
	for _, path := range []string{"/monthly", "/monthly?month=previous", "/monthly?month=x"} {
		w := wkGet(s, path)
		if w.Code != http.StatusFound || w.Header().Get("Location") != "/monthly/2026-12" || w.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("%s: %d -> %q (%q), want 302 -> /monthly/2026-12 no-cache", path, w.Code, w.Header().Get("Location"), w.Header().Get("Cache-Control"))
		}
	}

	// No probe rows at all: only the current month has a page.
	for _, bad := range []string{
		"/monthly/2026-11", "/monthly/2027-01", "/monthly/2026-13", "/monthly/2026-1",
		"/monthly/", "/monthly/2026-12/", "/monthly/2026-12/x", "/monthly/x2026-12",
	} {
		if w := wkGet(s, bad); w.Code != http.StatusNotFound || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %q, want 404 no-store", bad, w.Code, w.Header().Get("Cache-Control"))
		}
	}

	if !strings.Contains(wkGet(s, "/sitemap.xml").Body.String(), "<loc>https://status.example/monthly/2026-12</loc>") {
		t.Errorf("sitemap lacks the month page")
	}

	// Refresh failing for over 15 minutes: the last good data, no-store, warning.
	now = now.Add(16 * time.Minute)
	s.monthly.now = func() time.Time { return now }
	w = wkGet(s, "/monthly/2026-12")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), "Refresh is failing") {
		t.Errorf("stale: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
}

// The month is refreshed every 5 minutes, and at once when the month turns; the
// new one warms up, never the old data under the new month's URL. With no probe
// rows at all the old month is a 404 (TestMonthlyPastMonth has the month with data).
func TestMonthlyDue(t *testing.T) {
	now := time.Date(2026, 12, 31, 23, 50, 0, 0, time.UTC)
	s := monthServer(t, func() time.Time { return now })
	s.refreshMonthly(context.Background())
	dec, _ := s.monthly.get()

	now = now.Add(4 * time.Minute)
	s.refreshMonthly(context.Background())
	if d, _ := s.monthly.get(); d != dec {
		t.Errorf("refreshed after 4 minutes")
	}
	now = now.Add(time.Minute)
	s.refreshMonthly(context.Background())
	if d, _ := s.monthly.get(); d == dec {
		t.Errorf("not refreshed after 5 minutes")
	}

	now = time.Date(2027, 1, 1, 0, 0, 30, 0, time.UTC)
	if w := wkGet(s, "/monthly/2027-01"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("new month before its refresh: %d, want 503", w.Code)
	}
	if w := wkGet(s, "/monthly/2026-12"); w.Code != http.StatusNotFound {
		t.Errorf("old month after the turn: %d, want 404", w.Code)
	}
	s.refreshMonthly(context.Background())
	if d, _ := s.monthly.get(); d.MonthStart != mJan {
		t.Fatalf("after the turn: month %d, want %d", d.MonthStart, mJan)
	}
	if !strings.Contains(wkGet(s, "/monthly/2027-01").Body.String(), "<title>FlashProxy SLA - January 2027</title>") {
		t.Errorf("/monthly/2027-01 is not January 2027")
	}
}

// A month refresh (several queries in a row) gets monthlyFetchTimeout, longer
// than weekly's single-query budget.
func TestMonthlyFetchTimeout(t *testing.T) {
	c := newMonthlyCache(time.Now)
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
		row, evs := buildRow(pr, Config{}, bucketMonth(bars, mDec, mJan, monthlyBlockMin), monthlyCurOpenEnd)
		if len(evs) != 1 || row.DownEvents != 1 {
			t.Fatalf("prev %q: events %+v", c.prev, evs)
		}
		ev := evs[0]
		if ev.BeganBefore != c.before || strings.HasPrefix(ev.Start, "before ") != c.before || strings.HasPrefix(ev.Duration, "at least ") != c.before {
			t.Errorf("prev %q: start %q duration %q began-before %v, want %v", c.prev, ev.Start, ev.Duration, ev.BeganBefore, c.before)
		}
	}
}

// monthDataServer is monthServer with a stand-in ClickHouse that has package
// "isp" (one vantage) from Dec 7 00:00 for 10 minutes, the first 4 down.
func monthDataServer(t *testing.T, now func() time.Time) *server {
	t.Helper()
	s := monthServer(t, now)
	from := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC).Unix()
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		if strings.Contains(q, "DISTINCT package") {
			io.WriteString(w, `{"data":[{"package":"isp"}]}`)
			return
		}
		var rows []string
		for m := int64(0); m < 10; m++ {
			succ := 100
			if m < 4 {
				succ = 0
			}
			rows = append(rows, fmt.Sprintf(`{"package":"isp","vantage":"v1","t":%d,"response_ms_avg":10,"success_pct":%d,"samples":3}`, from+m*60, succ))
		}
		fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(rows, ","))
	}))
	t.Cleanup(ch.Close)
	s.ch = chstore.New(ch.URL, "sla", "u", "p")
	return s
}

// The running month shows the SLA's Monthly Availability over every minute of
// the month (missing minutes available), the figure so far, the coverage and the
// not-final label; the minutes-with-data uptime is not the row figure.
func TestMonthlyAvailabilityRunning(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 30, 0, time.UTC)
	s := monthDataServer(t, func() time.Time { return now })
	s.refreshMonthly(context.Background())
	d, ok := s.monthly.get()
	if !ok || len(d.Rows) != 1 || d.Rows[0].Month == nil {
		t.Fatalf("cached: %+v", d)
	}
	m := d.Rows[0].Month
	elapsed := 8*1440 + 720 // to 12:00: the minute in progress has no rows and is not counted
	if m.TotalMin != 44640 || m.ElapsedMin != elapsed || m.MonitoredMin != 10 || m.DownMin != 4 || m.Impact2 != 8 || m.Final {
		t.Fatalf("month = %+v", m)
	}
	if d.MonthEnded || d.MonthFinal || d.MonthFinalAt != mJan+6*3600 {
		t.Errorf("ended %v final %v final at %d", d.MonthEnded, d.MonthFinal, d.MonthFinalAt)
	}
	// Minutes-with-data uptime of the same row: 60%, not shown as the figure.
	if d.Rows[0].Uptime != "60.00%" {
		t.Errorf("uptime over minutes with data = %q", d.Rows[0].Uptime)
	}
	body := wkGet(s, "/monthly/2026-12").Body.String()
	for _, want := range []string{
		`<span class="wk-up"><span title="Monthly Availability, (T &minus; I) / T: T = 44640 minutes, I = 4 down + &frac12; &times; 0 degraded minutes; so far 99.967% &middot; 4 impact min (4 down, 0 degraded) &middot; coverage 0.0% of 12240 measured minutes">99.991%</span><sup class="fn"><a href="/sla#monthly_availability" title="SLA Monthly Availability, not final until 2027-01-01 06:00 UTC" aria-label="SLA Monthly Availability, not final">1</a></sup></span>`,
		"every minute of December 2026 (UTC, 44640 minutes)",
		"a minute without monitoring data counts as available",
		"The month is still running",
		"<strong>Not final until 2027-01-01 06:00 UTC.</strong>",
		`aria-label="Availability of ISP, December 2026, 99.991%"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/monthly/2026-12 lacks %q", want)
		}
	}
	if strings.Contains(body, "60.00%") || strings.Contains(body, "All products") || strings.Contains(body, "ZgotmplZ") {
		t.Errorf("/monthly/2026-12 shows the minutes-with-data uptime as the figure, or an escaping failure")
	}
}

// An ended month, rendered directly: no "so far", coverage over the month, final
// after end + 6 h (TestMonthlyPastMonth goes through the handler).
func TestMonthlyTemplateEnded(t *testing.T) {
	s := monthServer(t, time.Now)
	bars := wkBars(mDec, int((mJan-mDec)/60), "operational")
	bars[0].Status = "down"
	for _, c := range []struct {
		now   time.Time
		final bool
		want  string
	}{
		{time.Unix(mJan, 0).Add(time.Hour), false, "<strong>Not final until 2027-01-01 06:00 UTC.</strong>"},
		{time.Unix(mJan, 0).Add(6 * time.Hour), true, "These figures are final."},
	} {
		ma := slo.MonthAvailabilityFromBars(bars, mDec, mJan, c.now)
		row := weeklyRow{Package: "isp", Name: "ISP", Month: &ma}
		d := &weeklyData{Rows: []weeklyRow{row}, MonthStart: mDec, MonthEnded: ma.Ended, MonthFinal: ma.Final, MonthFinalAt: ma.FinalAt}
		v := monthlyView{weeklyData: d, Title: "December 2026", TotalMin: ma.TotalMin, FinalAt: time.Unix(ma.FinalAt, 0).UTC().Format(weeklyTimeFmt)}
		w := httptest.NewRecorder()
		renderHTML(w, s.monthlyTmpl, v, weeklyCacheControl, "monthly")
		body := w.Body.String()
		if w.Code != http.StatusOK {
			t.Fatalf("render: %d %s", w.Code, body)
		}
		for _, want := range []string{c.want, "coverage 100.0% of the month", "1 impact min (1 down, 0 degraded)", "Coverage is the share of the month"} {
			if !strings.Contains(body, want) {
				t.Errorf("final %v: lacks %q", c.final, want)
			}
		}
		if strings.Contains(body, "so far") || strings.Contains(body, "still running") {
			t.Errorf("final %v: an ended month shows so-far text", c.final)
		}
		if c.final == strings.Contains(body, ", not final until") {
			t.Errorf("final %v: footnote says not final = %v", c.final, !c.final)
		}
	}
}

// archServer is monthServer with a stand-in ClickHouse whose earliest probe row is
// at first (0 = none) and whose package "isp" (one vantage) has 10 minutes from
// rowsAt (0 = none), the first 4 down. The range queries answer only the rows
// inside their [from, to).
func archServer(t *testing.T, now func() time.Time, first, rowsAt int64) (*server, *int) {
	t.Helper()
	s := monthServer(t, now)
	rangeRe := regexp.MustCompile(`ts >= toDateTime\((\d+), 'UTC'\) AND ts < toDateTime\((\d+), 'UTC'\)`)
	fetches := new(int)
	var mu sync.Mutex
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		if strings.Contains(q, "min(ts)") {
			fmt.Fprintf(w, `{"data":[{"first":%d}]}`, first)
			return
		}
		from, to := int64(0), int64(0)
		if m := rangeRe.FindStringSubmatch(q); m != nil {
			from, _ = strconv.ParseInt(m[1], 10, 64)
			to, _ = strconv.ParseInt(m[2], 10, 64)
		}
		in := rowsAt != 0 && rowsAt >= from && rowsAt < to
		if strings.Contains(q, "DISTINCT package") {
			mu.Lock()
			*fetches++
			mu.Unlock()
			if in {
				io.WriteString(w, `{"data":[{"package":"isp"}]}`)
			} else {
				io.WriteString(w, `{"data":[]}`)
			}
			return
		}
		var rows []string
		for m := int64(0); in && m < 10; m++ {
			succ := 100
			if m < 4 {
				succ = 0
			}
			rows = append(rows, fmt.Sprintf(`{"package":"isp","vantage":"v1","t":%d,"response_ms_avg":10,"success_pct":%d,"samples":3}`, rowsAt+m*60, succ))
		}
		fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(rows, ","))
	}))
	t.Cleanup(ch.Close)
	s.ch = chstore.New(ch.URL, "sla", "u", "p")
	return s, fetches
}

// After the turn the previous month stays served: ended, not final until its
// end + 6 h, then final (long cache, never fetched again).
func TestMonthlyPastMonth(t *testing.T) {
	dec7 := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC).Unix()
	now := time.Date(2027, 1, 1, 0, 0, 30, 0, time.UTC)
	s, fetches := archServer(t, func() time.Time { return now }, dec7, dec7)
	ctx := context.Background()

	if w := wkGet(s, "/monthly/2026-12"); w.Code != http.StatusServiceUnavailable || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("before the first check: %d %q, want 503 no-store", w.Code, w.Header().Get("Cache-Control"))
	}
	s.refreshMonthly(ctx)
	w := wkGet(s, "/monthly/2026-12")
	body := w.Body.String()
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != weeklyCacheControl {
		t.Fatalf("ended month: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
	for _, want := range []string{
		"<title>FlashProxy SLA - December 2026</title>",
		`>99.991%</span><sup class="fn"><a href="/sla#monthly_availability" title="SLA Monthly Availability, not final until 2027-01-01 06:00 UTC"`,
		"4 impact min (4 down, 0 degraded) &middot; coverage 0.0% of the month",
		"<strong>Not final until 2027-01-01 06:00 UTC.</strong>",
		"Coverage is the share of the month",
		`<span class="off" aria-hidden="true">[&lt;]</span> <span class="bold" aria-current="page">[Dec]</span> <a href="/monthly/2027-01" class="plain" title="January 2027">[Jan 2027]</a> <a href="/monthly/2027-01" class="plain" rel="next" aria-label="Next month">[&gt;]</a>`,
		"rebuilt every 5 minutes",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("ended December lacks %q", want)
		}
	}
	if strings.Contains(body, "so far") || strings.Contains(body, "still running") {
		t.Errorf("ended December shows so-far text")
	}
	if !strings.Contains(wkGet(s, "/monthly/2027-01").Body.String(), `<a href="/monthly/2026-12" class="plain" rel="prev" aria-label="Previous month">[&lt;]</a>`) {
		t.Errorf("January has no link back to December")
	}
	for _, bad := range []string{"/monthly/2026-11", "/monthly/2027-02", "/monthly/1999-01"} {
		if w := wkGet(s, bad); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", bad, w.Code)
		}
	}
	sm := wkGet(s, "/sitemap.xml").Body.String()
	if !strings.Contains(sm, "<loc>https://status.example/monthly/2027-01</loc>") || !strings.Contains(sm, "<loc>https://status.example/monthly/2026-12</loc>") || strings.Contains(sm, "2026-11") {
		t.Errorf("sitemap months: %s", sm)
	}

	// Final: the refresh after end + 6 h; afterwards it is never fetched again.
	now = time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC)
	s.refreshMonthly(ctx)
	w = wkGet(s, "/monthly/2026-12")
	body = w.Body.String()
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != monthlyFinalCacheControl {
		t.Fatalf("final month: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
	for _, want := range []string{"These figures are final.", "This month is final", ">99.991%</span>"} {
		if !strings.Contains(body, want) {
			t.Errorf("final December lacks %q", want)
		}
	}
	if strings.Contains(body, "not final") || strings.Contains(body, "Refresh is failing") {
		t.Errorf("final December still reads not final, or stale")
	}
	n := *fetches
	now = now.Add(48 * time.Hour)
	s.refreshMonthly(ctx)
	now = now.Add(monthlyEvery)
	s.refreshMonthly(ctx)
	if got := *fetches - n; got != 2 { // two refreshes of the current month, none of December
		t.Errorf("%d month fetches after December was final, want 2 (January only)", got)
	}
	if w := wkGet(s, "/monthly/2026-12"); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "Refresh is failing") {
		t.Errorf("final December two days later: %d, stale warning", w.Code)
	}
}

// An older month is built in the background on its first request, one per tick.
func TestMonthlyOlderMonthOnRequest(t *testing.T) {
	oct := time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC).Unix()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	s, _ := archServer(t, func() time.Time { return now }, oct, 0)
	ctx := context.Background()
	s.refreshMonthly(ctx) // December, then November (the previous month)

	if c := s.past.cache(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Unix()); c == nil {
		t.Fatalf("November not kept warm")
	}
	if w := wkGet(s, "/monthly/2026-10"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("October before it is built: %d, want 503", w.Code)
	}
	s.refreshMonthly(ctx)
	w := wkGet(s, "/monthly/2026-10")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != monthlyFinalCacheControl {
		t.Fatalf("October: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
	nov := wkGet(s, "/monthly/2026-11").Body.String()
	want := `<a href="/monthly/2026-10" class="plain" rel="prev" aria-label="Previous month">[&lt;]</a> <a href="/monthly/2026-10" class="plain" title="October 2026">[Oct]</a> <span class="bold" aria-current="page">[Nov]</span> <a href="/monthly/2026-12" class="plain" title="December 2026">[Dec]</a> <a href="/monthly/2026-12" class="plain" rel="next" aria-label="Next month">[&gt;]</a>`
	if !strings.Contains(nov, want) {
		t.Errorf("November selector: want %s", want)
	}
	if w := wkGet(s, "/monthly/2026-09"); w.Code != http.StatusNotFound {
		t.Errorf("before the first month with data: %d, want 404", w.Code)
	}
}

// While the first month with data is unknown (its check failing), a past month
// within the retention warms up and one beyond it is a 404.
func TestMonthlyFirstUnknown(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	s := monthServer(t, func() time.Time { return now })
	if w := wkGet(s, "/monthly/2026-11"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("unknown first, November: %d, want 503", w.Code)
	}
	if w := wkGet(s, "/monthly/2025-01"); w.Code != http.StatusNotFound {
		t.Errorf("unknown first, beyond the retention: %d, want 404", w.Code)
	}
	if len(s.past.want) != 0 {
		t.Errorf("a month was queued before the range was known: %v", s.past.want)
	}
}

// A month that began more than 400 days ago is not served even with rows: the
// TTL has deleted its start, and deleted minutes would count as available.
func TestMonthRangeRetention(t *testing.T) {
	now := time.Date(2027, 12, 15, 0, 0, 0, 0, time.UTC) // cut 2026-11-10
	s := &server{monthly: newMonthlyCache(func() time.Time { return now }), past: newMonthArchive()}
	s.past.first, s.past.known = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC).Unix(), true
	lo, cur, known := s.monthRange(now)
	if !known || lo.Format(monthlyPathFmt) != "2026-12" || cur.Format(monthlyPathFmt) != "2027-12" {
		t.Errorf("range %s..%s known %v, want 2026-12..2027-12", lo.Format(monthlyPathFmt), cur.Format(monthlyPathFmt), known)
	}
	for _, c := range []struct{ now, want string }{
		{"2027-12-05", "2026-11"}, // cut 2026-10-31: November is whole
		{"2027-12-06", "2026-11"}, // cut 2026-11-01 00:00: November begins at the cut
		{"2027-12-07", "2026-12"}, // cut 2026-11-02: November has lost its first day
	} {
		n, _ := time.Parse("2006-01-02", c.now)
		if got := retentionStart(n).Format(monthlyPathFmt); got != c.want {
			t.Errorf("retentionStart(%s) = %s, want %s", c.now, got, c.want)
		}
	}
}

func TestMonthNav(t *testing.T) {
	m := func(y int, mo time.Month) time.Time { return time.Date(y, mo, 1, 0, 0, 0, 0, time.UTC) }
	labels := func(items []monthNavItem) string {
		var out []string
		for _, it := range items {
			l := it.Label
			if it.Current {
				l = "*" + l
			}
			out = append(out, l)
		}
		return strings.Join(out, " ")
	}
	for _, c := range []struct {
		shown, lo, cur   time.Time
		want, prev, next string
	}{
		{m(2026, 12), m(2026, 12), m(2026, 12), "*Dec", "", ""},
		{m(2026, 12), m(2026, 1), m(2026, 12), "Oct Nov *Dec", "/monthly/2026-11", ""},
		{m(2026, 6), m(2026, 1), m(2026, 12), "May *Jun Jul", "/monthly/2026-05", "/monthly/2026-07"},
		{m(2026, 1), m(2026, 1), m(2026, 12), "*Jan Feb Mar", "", "/monthly/2026-02"},
		{m(2027, 1), m(2026, 6), m(2027, 2), "Dec 2026 *Jan Feb", "/monthly/2026-12", "/monthly/2027-02"},
	} {
		items, prev, next := monthNav(c.shown, c.lo, c.cur)
		if got := labels(items); got != c.want || prev != c.prev || next != c.next {
			t.Errorf("shown %s: %q prev %q next %q, want %q %q %q", c.shown.Format(monthlyPathFmt), got, prev, next, c.want, c.prev, c.next)
		}
	}
}

// monthFigure: the cached current month extended with the live window; a gap
// between them, or nothing cached and a window that does not reach the month's
// start, gives no figure; at the month's turn the window alone covers the month.
func TestMonthFigure(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 30, 0, time.UTC)
	s := &server{monthly: newMonthlyCache(func() time.Time { return now })}
	if _, ok := monthFigure(s.monthly.val, "isp", nil, now); ok {
		t.Errorf("figure before the month is cached")
	}
	cached := time.Date(2026, 12, 9, 11, 55, 0, 0, time.UTC).Unix() // cache data end
	base := slo.MonthAvailabilityFromBars(wkBars(mDec, int((cached-mDec)/60), "operational"), mDec, mJan, now)
	s.monthly.val = &weeklyData{FetchedAt: now, MonthStart: mDec, Rows: []weeklyRow{{Package: "isp", Month: &base}}}

	if m, ok := monthFigure(s.monthly.val, "isp", nil, now); !ok || m != base {
		t.Errorf("no tail: %v %+v", ok, m)
	}
	if _, ok := monthFigure(s.monthly.val, "dc", nil, now); ok {
		t.Errorf("figure for a package the month does not list")
	}
	// The overview's 90 minutes, to 11:59, two down minutes after the cache.
	win := wkBars(cached-85*60, 90, "operational")
	win[86].Status, win[87].Status = "down", "down" // 11:56, 11:57
	win[10].Status = "down"                         // before the cache's data end: already counted there
	m, ok := monthFigure(s.monthly.val, "isp", win, now)
	if !ok || m.DownMin != 2 || m.DataEnd != cached+5*60 || m.PctText() != "99.995" {
		t.Errorf("with the window: %v %+v %s", ok, m, m.PctText())
	}
	// The window starting after the cache's data end (refresh failing for longer
	// than the window): a gap, no figure.
	if _, ok := monthFigure(s.monthly.val, "isp", wkBars(cached+2*60, 3, "operational"), now); ok {
		t.Errorf("gap accepted")
	}
	// The month turned, January not cached yet: the window covers it from its start.
	jan := time.Unix(mJan+20*60, 0)
	jwin := wkBars(mJan-70*60, 90, "operational")
	jwin[80].Status = "down" // 00:10 on Jan 1
	if m, ok := monthFigure(s.monthly.val, "isp", jwin, jan); !ok || m.Start != mJan || m.DownMin != 1 || m.ElapsedMin != 20 {
		t.Errorf("month turn: %v %+v", ok, m)
	}
	if _, ok := monthFigure(s.monthly.val, "isp", wkBars(mJan+60, 10, "operational"), time.Unix(mJan+2*3600, 0)); ok {
		t.Errorf("month turn, window not reaching the month's start: a figure")
	}
	// The JSON view of the card.
	v := newMonthFigureView(m)
	if v.Month != "2026-12" || v.Short != "Dec" || v.Label != "December 2026" || v.Pct != "99.995" || v.TotalMin != 44640 || v.Final {
		t.Errorf("view %+v", v)
	}
}

// /api/overview carries each card's month figure: the cached month extended with
// the overview window (real clock: the overview rolls up at time.Now).
func TestOverviewMonthFigure(t *testing.T) {
	s := chromeServer(t)
	chStub(t, s, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"data":[]}`) })
	now := time.Now()
	s.monthly.now = func() time.Time { return now }
	from, to := slo.MonthBounds(now)
	// Cached to 30 minutes ago (or the month's start): the window reaches back past it.
	upto := max(from, now.Unix()-now.Unix()%60-30*60)
	base := slo.MonthAvailabilityFromBars(wkBars(from, int((upto-from)/60), "operational"), from, to, now)
	s.monthly.val = &weeklyData{FetchedAt: now, MonthStart: from, Rows: []weeklyRow{{Package: "datacenter", Month: &base}}}

	w := serve(s, "/api/overview")
	var got struct {
		Components []struct {
			Package string           `json:"package"`
			Month   *monthFigureView `json:"month"`
		} `json:"components"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got.Components) != 1 {
		t.Fatalf("%d %v %s", w.Code, err, w.Body.String())
	}
	m := got.Components[0].Month
	if m == nil || m.Pct != "100.000" || m.Month != time.Unix(from, 0).UTC().Format(monthlyPathFmt) {
		t.Fatalf("month figure %+v", m)
	}
	// The window carries the figure past the cache's data end when a minute of the
	// month has completed after it; in the month's first minute none has, and the
	// data end stays at the month's start.
	if done := now.Unix() - now.Unix()%60; done > upto && m.DataEnd <= upto {
		t.Errorf("data end %d not past the cache's %d", m.DataEnd, upto)
	} else if done == upto && m.DataEnd != upto {
		t.Errorf("first minute: data end %d, want the month's start %d", m.DataEnd, upto)
	}
}

// An ended month lists every event (no cap); a month outside /incidents' 30 days
// does not point there.
func TestMonthlyEndedListsAllEvents(t *testing.T) {
	oct := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC).Unix()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) // October ended > 30 days ago
	s := monthServer(t, func() time.Time { return now })
	rangeRe := regexp.MustCompile(`ts >= toDateTime\((\d+), 'UTC'\) AND ts < toDateTime\((\d+), 'UTC'\)`)
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		if strings.Contains(q, "min(ts)") {
			fmt.Fprintf(w, `{"data":[{"first":%d}]}`, oct)
			return
		}
		m := rangeRe.FindStringSubmatch(q)
		from, _ := strconv.ParseInt(m[1], 10, 64)
		to, _ := strconv.ParseInt(m[2], 10, 64)
		in := oct >= from && oct < to
		if strings.Contains(q, "DISTINCT package") {
			if in {
				io.WriteString(w, `{"data":[{"package":"isp"}]}`)
			} else {
				io.WriteString(w, `{"data":[]}`)
			}
			return
		}
		var rows []string
		for k := int64(0); in && k < 250; k++ { // 25 down minutes, each its own event
			succ := 100
			if k%10 == 0 {
				succ = 0
			}
			rows = append(rows, fmt.Sprintf(`{"package":"isp","vantage":"v1","t":%d,"response_ms_avg":10,"success_pct":%d,"samples":3}`, oct+k*60, succ))
		}
		fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(rows, ","))
	}))
	t.Cleanup(ch.Close)
	s.ch = chstore.New(ch.URL, "sla", "u", "p")

	s.refreshMonthly(context.Background())
	if w := wkGet(s, "/monthly/2026-10"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("October before it is built: %d", w.Code)
	}
	s.refreshMonthly(context.Background())
	body := wkGet(s, "/monthly/2026-10").Body.String()
	if n := strings.Count(body, `class="inc"`); n != 25 {
		t.Errorf("%d events listed, want all 25", n)
	}
	if !strings.Contains(body, `<p class="inc-note">25 incidents in October 2026.</p>`) || strings.Contains(body, `<a href="/incidents">`) {
		t.Errorf("October: wrong event note, or a body link to /incidents (the header's is class=plain)")
	}
	if !strings.Contains(body, "Incidents here are cut at the edges of the month.</p>") {
		t.Errorf("October: footer note")
	}
}

// An event reaching the newest minute is ongoing while the month runs, and ends
// at the month's end once it ended.
func TestMonthOpenEnd(t *testing.T) {
	if got := monthOpenEnd(mJan, time.Unix(mJan-1, 0)); got != "ongoing at data end" {
		t.Errorf("running: %q", got)
	}
	if got := monthOpenEnd(mJan, time.Unix(mJan, 0)); got != "2027-01-01 00:00 UTC (month end)" {
		t.Errorf("ended: %q", got)
	}
	// Through the page: an outage over the month's last 20 minutes.
	bars := wkBars(mDec, int((mJan-mDec)/60), "operational")
	wkSet(bars, len(bars)-20, len(bars), "down", 0)
	_, evs := buildRow(slo.PackageRollup{Package: "isp", Bars: bars}, Config{}, bucketMonth(bars, mDec, mJan, monthlyBlockMin), monthOpenEnd(mJan, time.Unix(mJan+3600, 0)))
	if len(evs) != 1 || evs[0].End != "2027-01-01 00:00 UTC (month end)" || evs[0].Duration != "20m" {
		t.Errorf("events %+v", evs)
	}
}

// A running month lists its newest monthlyMaxEvents incidents; the note says how
// many of how many are shown, points at /incidents only while the month overlaps
// its window, and calls it the full list only while that window holds the whole
// month.
func TestMonthlyIncidentNoteCapped(t *testing.T) {
	s := monthServer(t, time.Now)
	d := &weeklyData{Events: make([]weeklyEvent, monthlyMaxEvents), EventsTotal: 51, OverallHasData: true}
	for _, c := range []struct {
		in, cover bool
		want      string
	}{
		{true, true, `<p class="inc-note">Showing the newest 20 of 51 incidents in December 2026. Full list: <a href="/incidents">past incidents</a>.</p>`},
		{true, false, `<p class="inc-note">Showing the newest 20 of 51 incidents in December 2026. Last 30 days: <a href="/incidents">past incidents</a>.</p>`},
		{false, false, `<p class="inc-note">Showing the newest 20 of 51 incidents in December 2026.</p>`},
	} {
		v := monthlyView{weeklyData: d, Title: "December 2026", InIncidents: c.in, IncidentsCover: c.cover}
		w := httptest.NewRecorder()
		renderHTML(w, s.monthlyTmpl, v, weeklyCacheControl, "monthly")
		if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, c.want) {
			t.Errorf("InIncidents %v, IncidentsCover %v: %d, lacks %s", c.in, c.cover, w.Code, c.want)
		}
	}
}

// /incidents covers the last 30 days, a 31-day month does not fit: the monthly
// page stops calling it the full list an hour (its cache lifetime) before the
// month's start leaves that window.
func TestIncidentsCover(t *testing.T) {
	dec := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	feb := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		start, now time.Time
		want       bool
	}{
		{dec, time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), true},
		{dec, time.Date(2026, 12, 30, 23, 0, 0, 0, time.UTC), true},  // start + 30 d - 1 h: last covered render
		{dec, time.Date(2026, 12, 30, 23, 0, 1, 0, time.UTC), false}, // a cached copy would outlive the window
		{dec, time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC), false},
		{feb, time.Date(2026, 2, 28, 23, 59, 0, 0, time.UTC), true}, // a 28-day month always fits
	} {
		if got := incidentsCover(c.start, c.now); got != c.want {
			t.Errorf("start %s, now %s: %v, want %v", c.start.Format(time.DateOnly), c.now.Format(time.DateTime), got, c.want)
		}
	}
}
