package slo

import (
	"fmt"
	"strings"
)

// The vantage-minute success % has two rules, chosen at COMPILE time (DevBuild):
//
// Normal build: the published rule, scenario `connect` only (best-of-N).
//
// Dev build (`-tags dev`, TEST, not the published SLA): every through-proxy probe the
// vantage sent that minute counts (every scenario except `connect` itself, `net_rtt`
// and the `*_direct` baselines; `connect_probe` rows are the individual tunnels behind
// `connect`, so `connect` is not counted twice). The response time is still the
// `connect` scenario's average ttfb, so the latency rule does not change. Targets in
// the dev exclude list (e.g. an IPv4-only endpoint probed through an IPv6-only proxy)
// are left out. The cross-vantage rule is unchanged: a minute is Down only when no
// vantage reaches the Down threshold, i.e. the best vantage decides.

var devExcludeTargets []string

// SetDevExcludeTargets sets the dev build's excluded targets. Call it once at startup,
// before any query runs. It returns an error in a normal build when targets are given,
// so a dev-only setting never sits silently ignored in a production config.
func SetDevExcludeTargets(targets []string) error {
	if !DevBuild && len(targets) > 0 {
		return fmt.Errorf("dev_exclude_targets is set but this is not a dev build (-tags dev)")
	}
	devExcludeTargets = targets
	return nil
}

// DevExcludeTargets returns the dev build's excluded targets (nil in a normal build).
func DevExcludeTargets() []string { return devExcludeTargets }

// availCols returns the WHERE condition on probe_raw, the three per-minute column
// expressions (response ms, success %, samples) and a HAVING clause for the current
// mode. having is "" in a normal build, else it starts with a space: append it right
// after the per-minute GROUP BY. The column names used are scenario, target, ttfb_ms,
// success.
//
// Dev build: a minute with no `connect` row is dropped (no data for that vantage), as
// the published build has no row for it either. Its response time cannot be measured,
// and reading it as 0 ms would win the best-vantage choice and reset a Degraded run.
func availCols() (where, ms, succ, samples, having string) {
	if !DevBuild {
		return "scenario = 'connect'",
			"round(avg(ttfb_ms), 1)",
			"round(100 * sum(success) / count(), 2)",
			"toUInt32(count())",
			""
	}
	c := "(scenario NOT IN ('connect', 'net_rtt') AND NOT endsWith(scenario, '_direct')"
	if len(devExcludeTargets) > 0 {
		q := make([]string, len(devExcludeTargets))
		for i, t := range devExcludeTargets {
			q[i] = sqlStr(t)
		}
		c += " AND target NOT IN (" + strings.Join(q, ", ") + ")"
	}
	c += ")"
	where = "(scenario = 'connect' OR " + c + ")"
	ms = "round(avgIf(ttfb_ms, scenario = 'connect'), 1)" // having guarantees a connect row
	// A minute with no counted probe (only `connect` rows) falls back to connect success.
	succ = fmt.Sprintf("round(if(countIf(%[1]s) = 0, 100 * sum(success) / count(), 100 * countIf(%[1]s AND success = 1) / countIf(%[1]s)), 2)", c)
	samples = fmt.Sprintf("toUInt32(if(countIf(%[1]s) = 0, count(), countIf(%[1]s)))", c)
	having = " HAVING countIf(scenario = 'connect') > 0"
	return
}
