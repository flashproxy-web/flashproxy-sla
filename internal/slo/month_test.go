package slo

import (
	"testing"
	"time"
)

var (
	decStart = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Unix()
	decEnd   = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
)

// monthBars is n minute bars from start, all status st.
func monthBars(start int64, n int, st string) []Bar {
	bars := make([]Bar, n)
	for i := range bars {
		bars[i] = Bar{T: start + int64(i)*60, Status: st}
	}
	return bars
}

func TestMonthBounds(t *testing.T) {
	s, e := MonthBounds(time.Date(2026, 12, 9, 13, 4, 5, 0, time.UTC))
	if s != decStart || e != decEnd {
		t.Errorf("MonthBounds = %d..%d", s, e)
	}
}

// A closed December: T = 44,640 minutes, every minute counted.
func TestMonthAvailabilityFullMonth(t *testing.T) {
	bars := monthBars(decStart, 44640, "operational")
	for i := 0; i < 4; i++ {
		bars[1000+i].Status = "down"
	}
	now := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	m := MonthAvailabilityFromBars(bars, decStart, decEnd, now)
	if m.TotalMin != 44640 || m.ElapsedMin != 44640 || m.MonitoredMin != 44640 || m.DownMin != 4 || m.Impact2 != 8 {
		t.Fatalf("%+v", m)
	}
	if !m.Ended || !m.Final || m.CoveragePct != 100 || m.Pct != m.SoFarPct {
		t.Errorf("%+v", m)
	}
	if got := m.PctText(); got != "99.991" {
		t.Errorf("PctText = %q, want 99.991", got)
	}
}

// Data only from Dec 7 (the case behind this change): the minutes before count as
// available, so 4 down minutes give ~99.991%, not the 99.86% of minutes-with-data.
func TestMonthAvailabilityPartialData(t *testing.T) {
	from := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC).Unix()
	n := int((decEnd - from) / 60)
	bars := append(monthBars(decStart, int((from-decStart)/60), "no_data"), monthBars(from, n, "operational")...)
	for i := 0; i < 4; i++ {
		bars[len(bars)-100+i].Status = "down"
	}
	m := MonthAvailabilityFromBars(bars, decStart, decEnd, time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC))
	if m.TotalMin != 44640 || m.MonitoredMin != n || m.DownMin != 4 {
		t.Fatalf("%+v", m)
	}
	if got := m.PctText(); got != "99.991" {
		t.Errorf("PctText = %q", got)
	}
	if got, want := m.CoverageText(), "80.6"; got != want { // 36000 / 44640
		t.Errorf("CoverageText = %q, want %q", got, want)
	}
	// Missing bars (not even no_data) count as available too.
	m2 := MonthAvailabilityFromBars(bars[len(bars)-200:], decStart, decEnd, time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC))
	if m2.TotalMin != 44640 || m2.MonitoredMin != 200 || m2.PctText() != "99.991" {
		t.Errorf("%+v", m2)
	}
}

// 99.9% of a 31-day month allows 44.64 impact minutes: 44 down is not below,
// 45 is; the comparison is exact, not on a rounded figure.
func TestMonthAvailabilityThreshold999(t *testing.T) {
	for _, c := range []struct {
		down, deg int
		below     bool
		text      string
	}{
		{44, 0, false, "99.901"},
		{45, 0, true, "99.899"},
		{44, 1, false, "99.900"}, // I = 44.5
		{44, 2, true, "99.899"},  // I = 45
		{0, 89, false, "99.900"}, // I = 44.5
		{0, 90, true, "99.899"},  // I = 45
	} {
		bars := monthBars(decStart, 44640, "operational")
		for i := 0; i < c.down; i++ {
			bars[i].Status = "down"
		}
		for i := 0; i < c.deg; i++ {
			bars[100+i].Status = "degraded"
		}
		m := MonthAvailabilityFromBars(bars, decStart, decEnd, time.Unix(decEnd, 0).Add(7*time.Hour))
		if m.Below(999, 10) != c.below {
			t.Errorf("down %d degraded %d: Below(99.9) = %v, want %v (%+v)", c.down, c.deg, !c.below, c.below, m)
		}
		if got := m.PctText(); got != c.text {
			t.Errorf("down %d degraded %d: PctText = %q, want %q", c.down, c.deg, got, c.text)
		}
		if m.ImpactMin() != float64(c.down)+float64(c.deg)/2 {
			t.Errorf("ImpactMin = %v", m.ImpactMin())
		}
	}
}

func TestAvailabilityBelowExact(t *testing.T) {
	// 1000 minutes, 99.9% allows exactly 1 impact minute: equal is not below.
	if AvailabilityBelow(1000, 2, 999, 10) {
		t.Errorf("exactly 99.9%% reads below")
	}
	if !AvailabilityBelow(1000, 3, 999, 10) {
		t.Errorf("99.85%% does not read below")
	}
	if AvailabilityBelow(0, 10, 999, 10) || AvailabilityBelow(1000, 0, 100, 1) {
		t.Errorf("empty month or 100%% reads below")
	}
	if !AvailabilityBelow(1000, 1, 100, 1) {
		t.Errorf("half a degraded minute is not below 100%%")
	}
	if got := FloorPct(1000, 2, 3); got != "99.900" {
		t.Errorf("FloorPct exact = %q", got)
	}
	if got := FloorPct(0, 0, 3); got != "100.000" {
		t.Errorf("FloorPct empty = %q", got)
	}
}

// Half-weight degraded: 10 degraded minutes = 5 impact minutes.
func TestMonthAvailabilityHalfDegraded(t *testing.T) {
	bars := monthBars(decStart, 44640, "operational")
	for i := 0; i < 10; i++ {
		bars[i].Status = "degraded"
	}
	m := MonthAvailabilityFromBars(bars, decStart, decEnd, time.Unix(decEnd, 0).Add(7*time.Hour))
	if m.DegradedMin != 10 || m.Impact2 != 10 || m.ImpactMin() != 5 {
		t.Errorf("%+v", m)
	}
	if want := (44640.0 - 5) / 44640 * 100; m.Pct != want {
		t.Errorf("Pct = %v, want %v", m.Pct, want)
	}
}

// A running month: so far divides by the minutes begun, the month figure by T;
// coverage is over the elapsed minutes; bars after now are ignored.
func TestMonthAvailabilityRunning(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 30, 0, time.UTC) // 8.5 days + the current minute
	elapsed := 8*1440 + 720 + 1
	from := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC).Unix()
	mon := int((now.Unix()-from)/60 + 1)
	bars := append(monthBars(decStart, elapsed-mon, "no_data"), monthBars(from, mon, "operational")...)
	bars[len(bars)-10].Status = "down"
	bars[len(bars)-20].Status = "down"
	bars = append(bars, monthBars(now.Unix()-now.Unix()%60+60, 5, "down")...) // future: ignored
	m := MonthAvailabilityFromBars(bars, decStart, decEnd, now)
	if m.ElapsedMin != elapsed || m.MonitoredMin != mon || m.DownMin != 2 || m.Ended || m.Final {
		t.Fatalf("%+v", m)
	}
	if want := float64(elapsed-2) / float64(elapsed) * 100; m.SoFarPct != want {
		t.Errorf("SoFarPct = %v, want %v", m.SoFarPct, want)
	}
	if want := (44640.0 - 2) / 44640 * 100; m.Pct != want {
		t.Errorf("Pct = %v, want %v", m.Pct, want)
	}
	if want := float64(mon) / float64(elapsed) * 100; m.CoveragePct != want {
		t.Errorf("CoveragePct = %v, want %v", m.CoveragePct, want)
	}
	if m.SoFarPct >= m.Pct {
		t.Errorf("so far %v should be below the month figure %v", m.SoFarPct, m.Pct)
	}
	if m.SoFarBelow(9999, 100) != true || m.Below(9999, 100) != false {
		t.Errorf("99.99%%: so far %v month %v", m.SoFarPct, m.Pct)
	}
	// Before the month: nothing elapsed, 100%.
	if m := MonthAvailabilityFromBars(nil, decStart, decEnd, time.Unix(decStart-60, 0)); m.ElapsedMin != 0 || m.SoFarPct != 100 || m.CoveragePct != 0 || m.CoverageText() != "0.0" || m.SoFarText() != "100.000" {
		t.Errorf("before: %+v", m)
	}
	// The first minute of the month has begun: E = 1.
	if m := MonthAvailabilityFromBars(nil, decStart, decEnd, time.Unix(decStart, 0)); m.ElapsedMin != 1 {
		t.Errorf("first minute: E = %d", m.ElapsedMin)
	}
}

// Final at the month's end + 6 h, not before.
func TestMonthAvailabilityFinal(t *testing.T) {
	end := time.Unix(decEnd, 0)
	for _, c := range []struct {
		now          time.Time
		ended, final bool
	}{
		{end.Add(-time.Minute), false, false},
		{end, true, false},
		{end.Add(6*time.Hour - time.Second), true, false},
		{end.Add(6 * time.Hour), true, true},
	} {
		m := MonthAvailabilityFromBars(nil, decStart, decEnd, c.now)
		if m.Ended != c.ended || m.Final != c.final || m.FinalAt != decEnd+6*3600 {
			t.Errorf("now %v: ended %v final %v FinalAt %d", c.now, m.Ended, m.Final, m.FinalAt)
		}
	}
}
