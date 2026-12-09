package slo

import (
	"fmt"
	"time"
)

// MonthFinalAfter is the grace after a calendar month ends before its figure is
// final: rows that land late (a worker flushing a backlog) can still change the
// month until then.
const MonthFinalAfter = 6 * time.Hour

// MonthAvailability is the SLA's Monthly Availability of one package for one
// calendar month (UTC), as the published SLA defines it (web/sla.html.tmpl §2):
//
//	Impact minutes       I = Down minutes + ½ × Degraded minutes
//	Monthly Availability   = (T − I) / T × 100
//
// T (TotalMin) is EVERY minute of the calendar month (44,640 for a 31-day month),
// not only the minutes with monitoring data: a minute without data counts as
// available. Minutes are classified exactly as everywhere else in this package
// (cross-vantage Down, best-vantage Degraded with the DegradedForMin run, the
// package's thresholds); this type only counts the classified bars.
//
// For a month that has not ended, ElapsedMin (E) is the minutes of the month that
// have begun (the current minute included), and SoFarPct = (E − I) / E × 100 is
// the figure so far. Pct is then the month figure as it stands: the value the
// month ends at if no further impact minute happens, i.e. the BEST it can still
// end at (it can only go down from here, never up). Neither is final until
// FinalAt (the month's end + MonthFinalAfter).
//
// The percentages are unrounded floats for display only. Compare with a threshold
// through Below, which is exact (Impact2 is an integer).
type MonthAvailability struct {
	Start, End   int64 // unix seconds; the month is [Start, End)
	TotalMin     int   // T: every minute of the month
	ElapsedMin   int   // E: minutes of the month begun by now (current minute included), at most T
	MonitoredMin int   // minutes of the month with monitoring data (not no_data)
	DownMin      int
	DegradedMin  int
	Impact2      int     // 2 × I = 2 × DownMin + DegradedMin: Impact minutes doubled, an exact integer
	Pct          float64 // (T − I) / T × 100
	SoFarPct     float64 // (E − I) / E × 100; 100 when E = 0
	CoveragePct  float64 // MonitoredMin / E × 100 while the month runs, MonitoredMin / T × 100 once it ended
	Ended        bool    // now >= End
	Final        bool    // now >= FinalAt
	FinalAt      int64   // unix: End + MonthFinalAfter
}

// ImpactMin is I = Down + ½ × Degraded, in minutes.
func (m MonthAvailability) ImpactMin() float64 { return float64(m.Impact2) / 2 }

// MonthBounds is the calendar month (UTC) holding t: [start, end) in unix seconds.
func MonthBounds(t time.Time) (start, end int64) {
	t = t.UTC()
	s := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return s.Unix(), s.AddDate(0, 1, 0).Unix()
}

// MonthAvailabilityFromBars computes the month [start, end) from classified
// package bars (PackageRollup.Bars, e.g. from RollupPackagesRange). Bars outside
// the month or after the elapsed part are ignored; minutes without a bar count as
// available, like no_data bars. start and end are cut to whole minutes.
func MonthAvailabilityFromBars(bars []Bar, start, end int64, now time.Time) MonthAvailability {
	start -= start % 60
	end -= end % 60
	m := MonthAvailability{Start: start, End: end, FinalAt: end + int64(MonthFinalAfter/time.Second)}
	if end > start {
		m.TotalMin = int((end - start) / 60)
	}
	n := now.Unix()
	switch {
	case n < start:
		m.ElapsedMin = 0
	case n >= end:
		m.ElapsedMin = m.TotalMin
	default:
		m.ElapsedMin = int((n-start)/60) + 1 // the current minute has begun
	}
	m.Ended = n >= end
	m.Final = n >= m.FinalAt
	limit := start + int64(m.ElapsedMin)*60
	for _, b := range bars {
		if b.T < start || b.T >= limit {
			continue
		}
		switch b.Status {
		case "no_data":
			continue
		case "down":
			m.DownMin++
		case "degraded":
			m.DegradedMin++
		}
		m.MonitoredMin++
	}
	m.Impact2 = 2*m.DownMin + m.DegradedMin
	m.Pct, m.SoFarPct = 100, 100
	if m.TotalMin > 0 {
		m.Pct = availPct(m.TotalMin, m.Impact2)
	}
	if m.ElapsedMin > 0 {
		m.SoFarPct = availPct(m.ElapsedMin, m.Impact2)
	}
	base := m.ElapsedMin
	if m.Ended {
		base = m.TotalMin
	}
	if base > 0 {
		m.CoveragePct = float64(m.MonitoredMin) / float64(base) * 100
	}
	return m
}

// availPct is (total − impact2/2) / total × 100.
func availPct(total, impact2 int) float64 {
	return float64(2*total-impact2) / float64(2*total) * 100
}

// AvailabilityBelow reports, exactly, whether (total − impact2/2) / total × 100
// is below the threshold num/den percent (99.9% = 999/10). Integer arithmetic:
// no rounding happens before the comparison. A total of 0 is never below.
//
// Example, a 31-day month (T = 44,640) against 99.9%: the allowance is 44.64
// impact minutes, so 44 down minutes are not below and 45 are.
func AvailabilityBelow(total, impact2 int, num, den int64) bool {
	if total <= 0 || den <= 0 {
		return false
	}
	// (2T − 2I) / 2T × 100 < num/den  ⇔  100·den·(2T − 2I) < num·2T
	t2 := 2 * int64(total)
	return 100*den*(t2-int64(impact2)) < num*t2
}

// Below reports whether the month figure (T − I)/T is below num/den percent,
// exactly (see AvailabilityBelow).
func (m MonthAvailability) Below(num, den int64) bool {
	return AvailabilityBelow(m.TotalMin, m.Impact2, num, den)
}

// SoFarBelow is Below for the figure so far, (E − I)/E.
func (m MonthAvailability) SoFarBelow(num, den int64) bool {
	return AvailabilityBelow(m.ElapsedMin, m.Impact2, num, den)
}

// FloorPct formats (total − impact2/2) / total × 100 with decimals digits,
// rounded DOWN in integer arithmetic, so a figure below a threshold never reads as
// the threshold (99.8999…% is "99.899%" with 3 decimals, never "99.900%").
// decimals is clamped to 0..6; a total of 0 reads "100".
func FloorPct(total, impact2, decimals int) string {
	if total <= 0 {
		return floorRatioPct(1, 1, decimals)
	}
	return floorRatioPct(int64(2*total-impact2), int64(2*total), decimals)
}

// floorRatioPct formats num/den × 100 rounded down to decimals digits.
func floorRatioPct(num, den int64, decimals int) string {
	decimals = max(0, min(decimals, 6))
	scale := int64(1)
	for range decimals {
		scale *= 10
	}
	if den <= 0 {
		num, den = 1, 1 // nothing to divide by: 100
	}
	v := num * 100 * scale
	q := v / den
	if v%den != 0 && v < 0 {
		q-- // floor, not truncation, for a negative value
	}
	return fmtScaled(q, scale, decimals)
}

// fmtScaled formats q / scale (scale = 10^decimals) with decimals digits.
func fmtScaled(q, scale int64, decimals int) string {
	if decimals == 0 {
		return fmt.Sprintf("%d", q)
	}
	sign := ""
	if q < 0 {
		sign, q = "-", -q
	}
	return fmt.Sprintf("%s%d.%0*d", sign, q/scale, decimals, q%scale)
}

// PctText is the month figure (T − I)/T, rounded down to 3 decimals, e.g. "99.991".
func (m MonthAvailability) PctText() string { return FloorPct(m.TotalMin, m.Impact2, 3) }

// SoFarText is the figure so far (E − I)/E, rounded down to 3 decimals.
func (m MonthAvailability) SoFarText() string { return FloorPct(m.ElapsedMin, m.Impact2, 3) }

// CoverageText is the coverage, rounded down to 1 decimal, e.g. "18.4".
func (m MonthAvailability) CoverageText() string {
	base := m.ElapsedMin
	if m.Ended {
		base = m.TotalMin
	}
	if base <= 0 {
		return "0.0"
	}
	return floorRatioPct(int64(m.MonitoredMin), int64(base), 1)
}

// MonthAvailabilityDefinition is the published definition (/api/meta).
var MonthAvailabilityDefinition = map[string]any{
	"monthly_availability": "(T - I) / T x 100, per product, per calendar month (UTC)",
	"impact_minutes":       "I = Down minutes + 0.5 x Degraded minutes (each minute classified as in 'slo': cross-vantage Down, best-vantage Degraded)",
	"total_minutes":        "T = every minute of the calendar month, UTC (44640 for a 31-day month); minutes without monitoring data count as available",
	"so_far":               "while the month runs: (E - I) / E x 100, E = minutes of the month begun so far (the current minute included); (T - I) / T is then the month figure as it stands: what the month ends at if nothing else goes wrong, it can only go down",
	"coverage":             "minutes with monitoring data / E while the month runs, / T once it ended",
	"threshold_compare":    "exact, before any rounding: below 99.9% iff 2I x 1000 > 2T (I/T > 0.001); displayed figures are rounded down",
	"final_after_hours":    int(MonthFinalAfter / time.Hour),
	"short_windows":        "the 90-minute overview and /weekly show uptime over minutes with data only: (withData - Down - 0.5 x Degraded) / withData x 100; it is not the SLA's monthly figure",
}
