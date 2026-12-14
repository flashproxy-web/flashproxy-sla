package slo

import (
	"fmt"
	"strings"
)

// Availability selects which probe rows decide a vantage-minute's success %.
//
// Default (AllProbes false): the published rule, scenario `connect` only (best-of-N).
//
// AllProbes (TEST mode, not the published SLA): every through-proxy probe the vantage
// sent that minute counts (every scenario except `connect` itself, `net_rtt` and the
// `*_direct` baselines; `connect_probe` rows are the individual tunnels behind
// `connect`, so `connect` is not counted twice). The response time is still the
// `connect` scenario's average ttfb, so the latency rule does not change. Targets in
// ExcludeTargets (e.g. an IPv4-only endpoint probed through an IPv6-only proxy) are
// left out. The cross-vantage rule is unchanged: a minute is Down only when no
// vantage reaches the Down threshold, i.e. the best vantage decides.
type Availability struct {
	AllProbes      bool     `json:"all_probes"`
	ExcludeTargets []string `json:"exclude_targets"`
}

var availability Availability

// SetAvailability sets the mode for every minute query of this process. Call it once at
// startup, before any query runs.
func SetAvailability(a Availability) { availability = a }

// CurrentAvailability returns the mode in use.
func CurrentAvailability() Availability { return availability }

// availCols returns the WHERE condition on probe_raw and the three per-minute column
// expressions (response ms, success %, samples) for the current mode. The column names
// used are scenario, target, ttfb_ms, success.
func availCols() (where, ms, succ, samples string) {
	if !availability.AllProbes {
		return "scenario = 'connect'",
			"round(avg(ttfb_ms), 1)",
			"round(100 * sum(success) / count(), 2)",
			"toUInt32(count())"
	}
	c := "(scenario NOT IN ('connect', 'net_rtt') AND NOT endsWith(scenario, '_direct')"
	if len(availability.ExcludeTargets) > 0 {
		q := make([]string, len(availability.ExcludeTargets))
		for i, t := range availability.ExcludeTargets {
			q[i] = sqlStr(t)
		}
		c += " AND target NOT IN (" + strings.Join(q, ", ") + ")"
	}
	c += ")"
	where = "(scenario = 'connect' OR " + c + ")"
	ms = "round(ifNotFinite(avgIf(ttfb_ms, scenario = 'connect'), 0), 1)"
	// A minute with no counted probe (only `connect` rows) falls back to connect success.
	succ = fmt.Sprintf("round(if(countIf(%[1]s) = 0, 100 * sum(success) / count(), 100 * countIf(%[1]s AND success = 1) / countIf(%[1]s)), 2)", c)
	samples = fmt.Sprintf("toUInt32(if(countIf(%[1]s) = 0, count(), countIf(%[1]s)))", c)
	return
}
