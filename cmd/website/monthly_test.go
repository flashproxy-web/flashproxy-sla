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
		monthCur:    &weeklyCache{now: now},
		monthPrev:   &weeklyCache{now: now},
	}
}

func TestMonthlyRefreshAndPages(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 30, 0, 0, time.UTC)
	s := monthServer(t, func() time.Time { return now })

	if w := wkGet(s, "/monthly"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("before the first refresh: %d, want 503", w.Code)
	}
	s.refreshMonthly(context.Background())
	cur, _ := s.monthCur.get()
	prev, _ := s.monthPrev.get()
	if cur == nil || prev == nil || cur.MonthStart != mDec || prev.MonthStart != time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Unix() {
		t.Fatalf("cached months: cur %+v, prev %+v", cur, prev)
	}

	body := wkGet(s, "/monthly").Body.String()
	for _, want := range []string{
		"<title>FlashProxy SLA - December 2026</title>",
		`<a href="/monthly" class="plain bold" aria-current="page">[ Monthly ]</a>`,
		"Every product in December 2026 (UTC) so far",
		"grid-template-columns:repeat(93,1fr)",
		`class="wk-b fut"`, `<link rel="canonical" href="https://status.example/monthly" />`,
		"No data for December 2026.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/monthly lacks %q", want)
		}
	}
	if n := strings.Count(body, `<div class="wk-b"`) + strings.Count(body, `<div class="wk-b fut"`); n != 93 {
		t.Errorf("/monthly: %d blocks, want 93", n)
	}
	if strings.Contains(body, "ZgotmplZ") {
		t.Errorf("/monthly: escaping failure")
	}
	// The month switcher is hidden (a template comment): no trace in the page.
	if strings.Contains(body, "mnav") || strings.Contains(body, "[ November 2026 ]") {
		t.Errorf("/monthly shows the hidden month switcher")
	}

	w := wkGet(s, "/monthly?month=previous")
	body = w.Body.String()
	for _, want := range []string{
		"<title>FlashProxy SLA - November 2026</title>",
		"grid-template-columns:repeat(90,1fr)",
		`href="https://status.example/monthly?month=previous"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("previous lacks %q", want)
		}
	}
	if strings.Contains(body, `wk-b fut`) || strings.Contains(body, " so far") {
		t.Errorf("a closed month has future blocks or says so far")
	}
	if got := w.Header().Get("Cache-Control"); got != weeklyCacheControl {
		t.Errorf("Cache-Control = %q", got)
	}

	for _, bad := range []string{"/monthly?month=2026-11", "/monthly?month=next"} {
		if w := wkGet(s, bad); w.Code != http.StatusNotFound || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %q, want 404 no-store", bad, w.Code, w.Header().Get("Cache-Control"))
		}
	}
}

// Which month is due: nothing cached, the month changed, or the value is old.
// The previous month is refreshed hourly, the current one every 5 minutes.
func TestMonthlyDue(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 30, 0, 0, time.UTC)
	s := monthServer(t, func() time.Time { return now })
	s.refreshMonthly(context.Background())
	curAt, _ := s.monthCur.get()
	prevAt, _ := s.monthPrev.get()

	now = now.Add(4 * time.Minute)
	s.refreshMonthly(context.Background())
	if c, _ := s.monthCur.get(); c != curAt {
		t.Errorf("current refreshed after 4 minutes")
	}
	now = now.Add(time.Minute)
	s.refreshMonthly(context.Background())
	if c, _ := s.monthCur.get(); c == curAt {
		t.Errorf("current not refreshed after 5 minutes")
	}
	if p, _ := s.monthPrev.get(); p != prevAt {
		t.Errorf("previous refreshed after 5 minutes")
	}

	// Month rollover: both are refreshed at once and move one month on.
	now = time.Date(2027, 1, 1, 0, 0, 30, 0, time.UTC)
	s.refreshMonthly(context.Background())
	c, _ := s.monthCur.get()
	p, _ := s.monthPrev.get()
	if c.MonthStart != mJan || p.MonthStart != mDec {
		t.Errorf("after rollover: cur %d prev %d, want %d %d", c.MonthStart, p.MonthStart, mJan, mDec)
	}
	if n := len(p.Rows[0].Blocks); n != 93 || p.Rows[0].Blocks[92].Future {
		t.Errorf("December after the rollover: %d blocks, last future=%v", n, p.Rows[0].Blocks[92].Future)
	}
	body := wkGet(s, "/monthly").Body.String()
	if !strings.Contains(body, "<title>FlashProxy SLA - January 2027</title>") {
		t.Errorf("/monthly after rollover is not January 2027")
	}
	if body := wkGet(s, "/monthly?month=previous").Body.String(); !strings.Contains(body, "<title>FlashProxy SLA - December 2026</title>") {
		t.Errorf("previous month after rollover is not December 2026")
	}
}

// A degraded run that reaches the end of a closed month is shown as continuing
// into the next month, not as ongoing.
func TestMonthlyOpenEndText(t *testing.T) {
	bars := wkBars(mDec, int((mJan-mDec)/60), "operational")
	for i := len(bars) - 10; i < len(bars); i++ {
		bars[i].Status = "degraded"
	}
	rowOf := func(pr slo.PackageRollup, cfg Config) (weeklyRow, []weeklyEvent) {
		return buildRow(pr, cfg, bucketMonth(pr.Bars, mDec, mJan, monthlyBlockMin), "continues into January 2027")
	}
	d := buildPeriod([]slo.PackageRollup{{Package: "isp", UptimePct: 99, Bars: bars}}, Config{}, rowOf, monthlyMaxEvents)
	if len(d.Events) != 1 || d.Events[0].End != "continues into January 2027" {
		t.Errorf("events = %+v", d.Events)
	}
	if got := fmt.Sprint(d.Rows[0].DegradedEvents); got != "1" {
		t.Errorf("degraded events = %s", got)
	}
}
