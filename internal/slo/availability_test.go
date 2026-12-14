package slo

import (
	"strings"
	"testing"
)

// The rule follows the build: a normal build must keep the published connect-only SQL.
func TestAvailColsFollowsBuild(t *testing.T) {
	defer SetDevExcludeTargets(nil)
	where, _, succ, _ := availCols()
	if !DevBuild {
		if where != "scenario = 'connect'" || strings.Contains(succ, "countIf") {
			t.Fatalf("normal build: got where=%q succ=%q", where, succ)
		}
		if err := SetDevExcludeTargets([]string{"x:80"}); err == nil {
			t.Fatal("normal build accepted dev_exclude_targets")
		}
		return
	}
	if err := SetDevExcludeTargets([]string{"bad'host:80"}); err != nil {
		t.Fatal(err)
	}
	where, _, succ, _ = availCols()
	for _, want := range []string{"endsWith(scenario, '_direct')", "'net_rtt'", `'bad\'host:80'`} {
		if !strings.Contains(where, want) {
			t.Errorf("dev build: where %q lacks %q", where, want)
		}
	}
	if !strings.Contains(succ, "countIf") {
		t.Errorf("dev build: succ %q does not count probes", succ)
	}
}
