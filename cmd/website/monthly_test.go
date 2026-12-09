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
		monthly:     newMonthlyCache(now),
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
	if strings.Contains(body, "ZgotmplZ") || strings.Contains(body, "mnav") {
		t.Errorf("/monthly/2026-12: escaping failure or a month switcher")
	}

	// /monthly redirects to the current month, no-cache, whatever the query.
	for _, path := range []string{"/monthly", "/monthly?month=previous", "/monthly?month=x"} {
		w := wkGet(s, path)
		if w.Code != http.StatusFound || w.Header().Get("Location") != "/monthly/2026-12" || w.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("%s: %d -> %q (%q), want 302 -> /monthly/2026-12 no-cache", path, w.Code, w.Header().Get("Location"), w.Header().Get("Cache-Control"))
		}
	}

	// Only the current month has a page.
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
// old month's page is then a 404 and the new one warms up, never the old data
// under the new month's URL.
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
	elapsed := 8*1440 + 720 + 1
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
		`<span class="wk-up" title="Monthly Availability, (T &minus; I) / T: T = 44640 minutes, I = 4 down + &frac12; &times; 0 degraded minutes">99.991% (not final)</span>`,
		"so far 99.967% &middot; 4 impact min (4 down, 0 degraded) &middot; coverage 0.0% of 12241 elapsed minutes",
		"every minute of December 2026 (UTC, 44640 minutes)",
		"a minute without monitoring data counts as available",
		"The month is still running",
		"<strong>Not final until 2027-01-01 06:00 UTC.</strong>",
		`aria-label="Availability of ISP, December 2026, 99.991%"`,
		"All products, monitored minutes only: 60.00% (pooled by minute, not an SLA figure)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/monthly/2026-12 lacks %q", want)
		}
	}
	if strings.Contains(body, ">60.00%<") || strings.Contains(body, "ZgotmplZ") {
		t.Errorf("/monthly/2026-12 shows the minutes-with-data uptime as the figure, or an escaping failure")
	}
}

// An ended month (not reachable through the handler today, which serves only the
// current month): no "so far", coverage over the month, final after end + 6 h.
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
		if c.final == strings.Contains(body, "(not final)") {
			t.Errorf("final %v: row label (not final) present = %v", c.final, !c.final)
		}
	}
}
