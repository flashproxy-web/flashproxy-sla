package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/flashproxy/flashproxy-status/internal/slo"
)

func TestWeeklyAPI(t *testing.T) {
	from := int64(wkT0 - weeklyWindowMin*60)
	fetched := time.Unix(wkT0, 0)
	now := fetched
	s := wkServer(t, Config{Packages: pkgList("isp", "", "lite", "")}, func() time.Time { return now })
	checkErrorHeaders(t, "/api/weekly", wkGet(s, "/api/weekly"), http.StatusServiceUnavailable)

	// One incident over the edge of blocks 0 and 1, then a Degraded one right after it.
	isp := wkBars(from, weeklyWindowMin, "operational")
	for i := 118; i < 123; i++ {
		isp[i].Status = "down"
	}
	isp[123].Status = "degraded"
	isp[500].Status = "no_data"
	prs := []slo.PackageRollup{
		{Package: "isp", Bars: isp},
		{Package: "lite", Bars: wkBars(from, weeklyWindowMin, "operational")},
	}
	if err := s.weekly.refresh(context.Background(), func(context.Context) (*weeklyData, error) { return buildWeekly(prs, s.cfg), nil }); err != nil {
		t.Fatal(err)
	}
	w := wkGet(s, "/api/weekly")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "public, max-age=60" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	checkNoCookieVary(t, w)
	var got struct {
		Start        int64               `json:"start"`
		End          int64               `json:"end"`
		DataAsOf     string              `json:"data_as_of"`
		BlockMinutes int                 `json:"block_minutes"`
		Packages     []weeklyPackageView `json:"packages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Start != from || got.End != wkT0 || got.BlockMinutes != 120 || got.DataAsOf != fetched.UTC().Format(time.RFC3339) || len(got.Packages) != 2 {
		t.Fatalf("got %+v", got)
	}
	p := got.Packages[0]
	if p.Package != "isp" || p.DisplayName != s.cfg.DisplayName("isp") || len(p.Blocks) != 84 {
		t.Fatalf("package %q %q, %d blocks", p.Package, p.DisplayName, len(p.Blocks))
	}
	wantBlocks := []weeklyBlockView{
		{Start: from, End: from + 7200, DownMin: 2},
		{Start: from + 7200, End: from + 14400, DownMin: 3, DegradedMin: 1},
	}
	if !reflect.DeepEqual(p.Blocks[:2], wantBlocks) || p.Blocks[4].NoDataMin != 1 {
		t.Errorf("blocks = %+v", p.Blocks[:5])
	}
	wantIncidents := []weeklyIncidentView{
		{Type: "down", Start: from + 118*60, End: from + 123*60},
		{Type: "degraded", Start: from + 123*60, End: from + 124*60},
	}
	if !reflect.DeepEqual(p.Incidents, wantIncidents) {
		t.Errorf("incidents = %+v", p.Incidents)
	}
	// The field names are the public contract, so they are checked as text.
	for _, want := range []string{
		fmt.Sprintf(`{"start":%d,"end":%d,"down_minutes":2,"degraded_minutes":0,"no_data_minutes":0}`, from, from+7200),
		fmt.Sprintf(`{"type":"down","start":%d,"end":%d}`, from+118*60, from+123*60),
		`{"package":"isp","display_name":`,
	} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("body lacks %s", want)
		}
	}
	if !strings.Contains(w.Body.String(), `"incidents":[]`) {
		t.Error("a package without incidents must have an empty list, not null")
	}

	// The refresh fails for long: the last data, not cacheable.
	now = fetched.Add(weeklyStaleAfter + time.Minute)
	if w := wkGet(s, "/api/weekly"); w.Code != http.StatusOK || w.Header().Get("Cache-Control") != errorCacheControl {
		t.Errorf("stale: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
}
