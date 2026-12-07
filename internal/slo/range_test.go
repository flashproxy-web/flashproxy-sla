package slo

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flashproxy/flashproxy-status/internal/chstore"
)

func TestRangeGroups(t *testing.T) {
	pkgs := []Package{{Short: "isp", Alt: strPtr("isp_old")}, {Short: "dc"}, {Short: "mobile", Alt: strPtr("mobile")}}
	got := rangeGroups([]string{"isp_old", "other", "mobile", "isp"}, pkgs)
	want := [][]string{{"dc"}, {"isp", "isp_old"}, {"mobile"}, {"other"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rangeGroups = %v, want %v", got, want)
	}
}

func strPtr(s string) *string { return &s }

// rangeCH is a stand-in ClickHouse for RollupPackagesRange: the package list
// query returns pkgs, a minutes query returns rows(package list of the query).
type rangeCH struct {
	mu      sync.Mutex
	queries []string
}

func (c *rangeCH) server(t *testing.T, pkgs []string, rows func(q string) []string) *chstore.Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		c.mu.Lock()
		c.queries = append(c.queries, q)
		c.mu.Unlock()
		var out []string
		if strings.Contains(q, "DISTINCT package") {
			for _, p := range pkgs {
				out = append(out, fmt.Sprintf(`{"package":%q}`, p))
			}
		} else {
			out = rows(q)
		}
		fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(out, ","))
	}))
	t.Cleanup(srv.Close)
	return chstore.New(srv.URL, "sla", "u", "p")
}

func minuteRow(pkg, van string, t int64, ms, succ float64) string {
	return fmt.Sprintf(`{"package":%q,"vantage":%q,"t":%d,"response_ms_avg":%g,"success_pct":%g,"samples":3}`, pkg, van, t, ms, succ)
}

// A closed month: every minute of the month is a bar, the warm-up minutes before
// it are classified but cut, so a degraded run that began 5 minutes before the
// month reads degraded from its first minute (it would read operational there for
// DegradedForMin-1 minutes without the warm-up).
func TestRollupPackagesRangeClosed(t *testing.T) {
	from := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC).Unix()
	to := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).Unix()
	now := time.Date(2026, 3, 5, 12, 0, 0, 0, time.UTC)
	var c rangeCH
	ch := c.server(t, []string{"isp"}, func(q string) []string {
		if !strings.Contains(q, "package IN ('isp')") {
			return nil
		}
		var rs []string
		for m := int64(-5); m < 20; m++ {
			ms := 10.0
			if m < 4 { // over the 50 ms threshold from 5 min before the month
				ms = 500
			}
			rs = append(rs, minuteRow("isp", "v1", from+m*60, ms, 100))
		}
		return rs
	})
	prs, err := RollupPackagesRange(context.Background(), ch, "sla", from, to, now, SLO{}, []Package{{Short: "isp"}, {Short: "dc"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 2 || prs[0].Package != "dc" || prs[1].Package != "isp" {
		t.Fatalf("packages = %+v", prs)
	}
	if n := len(prs[0].Bars); n != 28*24*60 || prs[0].Bars[0].Status != "no_data" {
		t.Errorf("dc: %d bars, want a full February of no_data", n)
	}
	isp := prs[1]
	if n := len(isp.Bars); n != 28*24*60 {
		t.Fatalf("isp: %d bars, want %d", n, 28*24*60)
	}
	if isp.Bars[0].T != from || isp.Bars[len(isp.Bars)-1].T != to-60 {
		t.Errorf("bars span %d..%d, want %d..%d", isp.Bars[0].T, isp.Bars[len(isp.Bars)-1].T, from, to-60)
	}
	if isp.PrevStatus != "degraded" || prs[0].PrevStatus != "no_data" {
		t.Errorf("PrevStatus isp %q dc %q, want degraded no_data (the last warm-up minute)", isp.PrevStatus, prs[0].PrevStatus)
	}
	for m := 0; m < 6; m++ {
		want := "operational"
		if m < 4 {
			want = "degraded" // the run started in the warm-up: degraded from minute 0
		}
		if got := isp.Bars[m].Status; got != want {
			t.Errorf("minute %d: %s, want %s", m, got, want)
		}
	}
	for _, q := range c.queries {
		if strings.Contains(q, "probe_raw") && !strings.Contains(q, fmt.Sprintf("toDateTime(%d, 'UTC')", from-5*60)) {
			t.Errorf("query does not start at the warm-up: %s", q)
		}
	}
}

// An open month ends at the current minute; when that newest minute has no data
// yet it is dropped (race rule), and an alt key's rows are merged.
func TestRollupPackagesRangeOpen(t *testing.T) {
	from := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).Unix()
	to := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC).Unix()
	now := time.Unix(from+10*60+30, 0) // 00:10:30: current minute is 00:10
	var c rangeCH
	ch := c.server(t, []string{"isp_old"}, func(q string) []string {
		if !strings.Contains(q, "'isp_old'") {
			return nil
		}
		var rs []string
		for m := int64(0); m < 10; m++ { // minutes 00:00..00:09, nothing yet for 00:10
			rs = append(rs, minuteRow("isp_old", "v1", from+m*60, 10, 100))
		}
		return rs
	})
	prs, err := RollupPackagesRange(context.Background(), ch, "sla", from, to, now, SLO{}, []Package{{Short: "isp", Alt: strPtr("isp_old")}})
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 1 || prs[0].Package != "isp" {
		t.Fatalf("packages = %+v", prs)
	}
	if n := len(prs[0].Bars); n != 10 || prs[0].UptimePct != 100 {
		t.Errorf("isp: %d bars (uptime %v), want 10 operational", n, prs[0].UptimePct)
	}
	if _, err := RollupPackagesRange(context.Background(), ch, "sla", to, to+3600, now, SLO{}, nil); err == nil {
		t.Errorf("a range in the future: no error")
	}
}

// The window's last minute is still open: an empty newest minute is dropped
// there too. Once the window has ended every minute is kept.
func TestRollupPackagesRangeLastMinute(t *testing.T) {
	from := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).Unix()
	to := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC).Unix()
	var c rangeCH
	ch := c.server(t, []string{"isp"}, func(q string) []string {
		var rs []string
		for m := int64(2); m < 12; m++ { // up to 23:58, nothing yet for 23:59
			rs = append(rs, minuteRow("isp", "v1", to-m*60, 10, 100))
		}
		return rs
	})
	for _, c := range []struct {
		name   string
		now    time.Time
		lastT  int64
		lastSt string
	}{
		{"23:59:30", time.Unix(to-30, 0), to - 120, "operational"},
		{"closed", time.Unix(to+30, 0), to - 60, "no_data"},
	} {
		prs, err := RollupPackagesRange(context.Background(), ch, "sla", from, to, c.now, SLO{}, []Package{{Short: "isp"}})
		if err != nil {
			t.Fatal(err)
		}
		bars := prs[0].Bars
		if b := bars[len(bars)-1]; b.T != c.lastT || b.Status != c.lastSt {
			t.Errorf("%s: last bar %d %s, want %d %s", c.name, b.T, b.Status, c.lastT, c.lastSt)
		}
	}
}
