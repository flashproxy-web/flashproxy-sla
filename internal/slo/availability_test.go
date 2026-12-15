package slo

import (
	"strings"
	"testing"
)

// The rule follows the build: a normal build must keep the published connect-only SQL.
func TestAvailColsFollowsBuild(t *testing.T) {
	defer SetDevExcludeTargets(nil)
	where, ms, succ, _, having := availCols()
	if !DevBuild {
		if where != "scenario = 'connect'" || strings.Contains(succ, "countIf") || having != "" {
			t.Fatalf("normal build: got where=%q succ=%q having=%q", where, succ, having)
		}
		for name, q := range map[string]string{
			"MinutesSQL":      MinutesSQL("sla", 96),
			"MinutesRangeSQL": MinutesRangeSQL("sla", []string{"isp"}, 0, 60),
			"IncidentsSQL":    IncidentsSQL("sla", 60, SLO{}.withDefaults(), nil),
		} {
			if strings.Contains(q, "HAVING") || strings.Contains(q, "countIf") {
				t.Errorf("normal build: %s carries the dev rule:\n%s", name, q)
			}
		}
		if err := SetDevExcludeTargets([]string{"x:80"}); err == nil {
			t.Fatal("normal build accepted dev_exclude_targets")
		}
		return
	}
	if err := SetDevExcludeTargets([]string{"bad'host:80"}); err != nil {
		t.Fatal(err)
	}
	where, _, succ, _, _ = availCols()
	for _, want := range []string{"endsWith(scenario, '_direct')", "'net_rtt'", `'bad\'host:80'`} {
		if !strings.Contains(where, want) {
			t.Errorf("dev build: where %q lacks %q", where, want)
		}
	}
	if !strings.Contains(succ, "countIf") {
		t.Errorf("dev build: succ %q does not count probes", succ)
	}
	// A minute with no connect row has no response time: dropped, never read as 0 ms.
	if having != " HAVING countIf(scenario = 'connect') > 0" {
		t.Errorf("dev build: having = %q", having)
	}
	if strings.Contains(ms, "ifNotFinite") {
		t.Errorf("dev build: ms %q still turns a missing response time into a number", ms)
	}
	for name, q := range map[string]string{
		"MinutesSQL":      MinutesSQL("sla", 96),
		"MinutesRangeSQL": MinutesRangeSQL("sla", []string{"isp"}, 0, 60),
		"IncidentsSQL":    IncidentsSQL("sla", 60, SLO{}.withDefaults(), nil),
	} {
		if !strings.Contains(q, having) {
			t.Errorf("dev build: %s lacks %q", name, having)
		}
	}
}
