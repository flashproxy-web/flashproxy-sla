package slo

import (
	"strings"
	"testing"
)

// Mobile-style minute: 3 checks per vantage. 1 failure = 66.67% success, 2 failures = 33.33%.
func TestPackageDownSuccessPctOverride(t *testing.T) {
	grid := []int64{600, 660, 720}
	mk := func(succ float64) map[string]map[int64]Minute {
		out := map[string]map[int64]Minute{}
		for _, v := range []string{"a", "b"} {
			out[v] = map[int64]Minute{}
			for _, tt := range grid {
				out[v][tt] = Minute{T: tt, ResponseMsAvg: 100, SuccessPct: succ, Samples: 3}
			}
		}
		return out
	}
	global := SLO{DownSuccessPct: 90, DegradedAvgMs: 50, DegradedForMin: 5}
	withOverride := global
	withOverride.PackageDownSuccessPct = map[string]float64{"mobile": 50}

	// 1 of 3 checks failed on every vantage: Down under the global 90% rule, not under mobile 50%.
	if got := rollupPackageSeries("mobile", mk(66.67), grid, 780, global).Bars; countDown(got) == 0 {
		t.Fatalf("global 90%%: expected Down for 1/3 failures")
	}
	if got := rollupPackageSeries("mobile", mk(66.67), grid, 780, withOverride).Bars; countDown(got) != 0 {
		t.Fatalf("mobile 50%%: expected no Down for 1/3 failures, got %d", countDown(got))
	}
	// 2 of 3 checks failed on every vantage: Down under both.
	if got := rollupPackageSeries("mobile", mk(33.33), grid, 780, withOverride).Bars; countDown(got) == 0 {
		t.Fatalf("mobile 50%%: expected Down for 2/3 failures")
	}
	// Other packages keep the global threshold.
	if got := rollupPackageSeries("isp", mk(66.67), grid, 780, withOverride).Bars; countDown(got) == 0 {
		t.Fatalf("isp: expected global 90%% Down for 1/3 failures")
	}
}

func countDown(bars []Bar) int {
	n := 0
	for _, b := range bars {
		if b.Status == "down" {
			n++
		}
	}
	return n
}

func TestForPackageDownOverride(t *testing.T) {
	s := SLO{PackageDownSuccessPct: map[string]float64{"mobile": 50}}
	if got := s.ForPackage("mobile").withDefaults().DownSuccessPct; got != 50 {
		t.Fatalf("mobile DownSuccessPct = %v, want 50", got)
	}
	if got := s.ForPackage("isp").withDefaults().DownSuccessPct; got != 90 {
		t.Fatalf("isp DownSuccessPct = %v, want default 90", got)
	}
}

func TestCheckPackageDownSuccessPct(t *testing.T) {
	ok := map[string]float64{"mobile": 50, "isp": 100}
	if err := CheckPackageDownSuccessPct(ok); err != nil {
		t.Fatalf("valid map rejected: %v", err)
	}
	for _, bad := range []map[string]float64{
		{"mobile": 0}, {"mobile": -1}, {"mobile": 100.5}, {"bad name!": 50},
	} {
		if err := CheckPackageDownSuccessPct(bad); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}
}

func TestIncidentsSQLUsesPackageDown(t *testing.T) {
	s := SLO{DownSuccessPct: 90, DegradedAvgMs: 50, DegradedForMin: 5,
		PackageDownSuccessPct: map[string]float64{"mobile": 50}}
	q := IncidentsSQL("sla", 60, s, nil)
	if !strings.Contains(q, "multiIf(pkg = 'mobile', 50, 90)") {
		t.Fatalf("incident SQL does not carry the per-package Down threshold:\n%s", q)
	}
}
