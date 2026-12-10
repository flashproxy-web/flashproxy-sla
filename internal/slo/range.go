package slo

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/flashproxy/flashproxy-status/internal/chstore"
)

// MinutesRangeSQL is MinutesSQL for a fixed window [from, to) (unix seconds) and
// only the given packages: the same columns and rounding, so a minute reads the
// same here as on the overview.
func MinutesRangeSQL(db string, pkgs []string, from, to int64) string {
	quoted := make([]string, len(pkgs))
	for i, p := range pkgs {
		quoted[i] = sqlStr(p)
	}
	return fmt.Sprintf(`SELECT package, vantage,
  toUInt32(toUnixTimestamp(toStartOfMinute(ts))) AS t,
  round(avg(ttfb_ms), 1)                 AS response_ms_avg,
  round(100 * sum(success) / count(), 2) AS success_pct,
  toUInt32(count())                      AS samples
FROM %s.probe_raw
WHERE scenario = 'connect' AND package IN (%s)
  AND ts >= toDateTime(%d, 'UTC') AND ts < toDateTime(%d, 'UTC')
GROUP BY package, vantage, t ORDER BY package, vantage, t`, db, strings.Join(quoted, ", "), from, to)
}

// rangePackagesSQL lists the packages with connect rows in [from, to).
func rangePackagesSQL(db string, from, to int64) string {
	return fmt.Sprintf(`SELECT DISTINCT package FROM %s.probe_raw
WHERE scenario = 'connect' AND ts >= toDateTime(%d, 'UTC') AND ts < toDateTime(%d, 'UTC')
ORDER BY package`, db, from, to)
}

// rangeGroups splits the packages to fetch into groups that are merged together:
// a short key with its alt key, every other package alone. Every short key of pkgs
// is included, with or without rows (seeded like RollupPackagesTrimAlts), and an alt
// key never appears on its own. Groups are sorted by their short key.
func rangeGroups(have []string, pkgs []Package) [][]string {
	alts := map[string]string{} // alt -> short (identity pairs and empty alts are no-ops)
	for _, p := range pkgs {
		if a := p.AltKey(); a != "" && a != p.Short {
			if _, dup := alts[a]; !dup {
				alts[a] = p.Short
			}
		}
	}
	groups := map[string][]string{}
	add := func(short, key string) {
		for _, k := range groups[short] {
			if k == key {
				return
			}
		}
		groups[short] = append(groups[short], key)
	}
	for _, p := range pkgs {
		add(p.Short, p.Short)
	}
	for _, k := range have {
		if short, ok := alts[k]; ok {
			add(short, short)
			add(short, k)
		} else {
			add(k, k)
		}
	}
	out := make([][]string, 0, len(groups))
	for _, short := range sortedKeys(groups) {
		out = append(out, groups[short])
	}
	return out
}

// RollupPackagesRange is the cross-vantage rollup (the same classification as
// RollupPackagesTrimAlts) over a fixed window [from, to) of whole minutes, for a
// calendar page. Bars cover from up to the earlier of to and the current minute:
// a window that is still open (the current minute is inside it, its last minute
// included) ends at the current minute, and when that newest minute has no package
// data it is dropped (its rows may not have landed yet, the
// overview's race rule). A closed window keeps every minute.
//
// The DegradedForMin minutes before from are fetched and classified as warm-up,
// then cut, so a degraded run already in progress at from reads degraded from the
// first minute. Minutes are fetched one package group at a time (a short key with
// its alt key), which bounds the memory a month of rows takes. Every short key of
// pkgs is returned, without data as no_data bars; other packages only with rows.
//
// The rollups' UptimePct is over the minutes with data only; for a calendar month
// the SLA figure is MonthAvailabilityFromBars over the same Bars.
func RollupPackagesRange(ctx context.Context, ch *chstore.Client, db string, from, to int64, now time.Time, s SLO, pkgs []Package) ([]PackageRollup, error) {
	s = s.withDefaults()
	from -= from % 60
	to -= to % 60
	cur := now.Unix()
	cur -= cur % 60 // start of the current minute
	last := min(to-60, cur)
	if last < from {
		return nil, fmt.Errorf("range %d..%d starts after now", from, to)
	}
	warm := int64(s.DegradedForMin)
	qFrom := from - warm*60
	grid := make([]int64, 0, (last-qFrom)/60+1)
	for t := qFrom; t <= last; t += 60 {
		grid = append(grid, t)
	}
	open := cur < to // the current minute is inside the window, its last minute included

	rows, err := ch.QueryJSON(ctx, rangePackagesSQL(db, qFrom, last+60))
	if err != nil {
		return nil, err
	}
	have := make([]string, 0, len(rows))
	for _, r := range rows {
		have = append(have, chstore.Str(r, "package"))
	}

	var out []PackageRollup
	for _, group := range rangeGroups(have, pkgs) {
		data, err := fetchMinutesSQL(ctx, ch, MinutesRangeSQL(db, group, qFrom, last+60))
		if err != nil {
			return nil, err
		}
		data = seedPackages(MergeAlts(data, pkgs), []Package{{Short: group[0]}})
		for pkg, byVantage := range data {
			pr := rollupPackageSeries(pkg, byVantage, grid, now.Unix(), s)
			pr.Package = pkg
			hi := len(pr.Bars)
			if open && hi > int(warm) && pr.Bars[hi-1].Status == "no_data" {
				hi--
			}
			out = append(out, sliceRollup(pr, int(warm), hi, now.Unix(), s.ForPackage(pkg)))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Package < out[j].Package })
	return out, nil
}
