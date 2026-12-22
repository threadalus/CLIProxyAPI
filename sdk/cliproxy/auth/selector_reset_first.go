package auth

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// ResetFirstSelector prefers the earliest Melbourne weekly reset day, then
// the most remaining weekly quota for Codex accounts on that day.
type ResetFirstSelector struct {
	roundRobin RoundRobinSelector
	weighted   WeightedRoundRobinSelector
}

type codexWeeklyUsage struct {
	usedPercent float64
	known       bool
	planWeight  int64
}

// Resolve the zone outside Pick. Without zone data we cannot rank days safely.
var resetLocation, _ = time.LoadLocation("Australia/Melbourne")

func (s *ResetFirstSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	if isAntigravityPromptCacheKeepalive(provider, auths, opts) {
		return nil, unboundKeepaliveError()
	}
	now := time.Now()
	available, err := getSelectorAvailableAuths(ctx, auths, provider, model, now)
	if err != nil {
		return nil, err
	}
	// The manager uses "mixed" even for a single provider. Keep that rotation
	// and affinity namespace, but resolve the transport and quota format here.
	source := strings.ToLower(strings.TrimSpace(provider))
	mixed := source == "mixed"
	if mixed {
		source = executorKeyFromAuth(available[0])
	}
	for _, candidate := range available {
		if key := executorKeyFromAuth(candidate); key != source && (mixed || key != "") {
			return s.roundRobin.pickAvailable(provider, model, available), nil
		}
	}
	available = preferCodexWebsocketAuths(ctx, source, available)
	if len(available) > 1 && resetLocation != nil && (source == "codex" || source == "claude") {
		var usage []codexWeeklyUsage
		available, usage = earliestResetAuths(available, source, now)
		if len(usage) > 1 {
			return s.pickCodexTie(provider, model, available, usage), nil
		}
	}
	return s.roundRobin.pickAvailable(provider, model, available), nil
}

func earliestResetAuths(available []*Auth, provider string, now time.Time) ([]*Auth, []codexWeeklyUsage) {
	var earliest string
	tied := make([]*Auth, 0, len(available))
	var usage []codexWeeklyUsage
	for _, candidate := range available {
		day, weekly := weeklyResetDay(provider, candidate.Quota, now)
		if day == "" {
			return available, nil
		}
		if earliest == "" || day < earliest {
			earliest = day
			tied = tied[:0]
			usage = usage[:0]
		}
		if day == earliest {
			tied = append(tied, candidate)
			if provider == "codex" {
				usage = append(usage, weekly)
			}
		}
	}
	return tied, usage
}

func (s *ResetFirstSelector) pickCodexTie(provider, model string, tied []*Auth, usage []codexWeeklyUsage) *Auth {
	best := 100.0
	for _, weekly := range usage {
		if !weekly.known {
			return s.roundRobin.pickAvailable(provider, model, tied)
		}
		best = min(best, weekly.usedPercent)
	}

	// Decimal pairs like 0.57 and 1.57 can round one float apart at the cutoff.
	cutoff := math.Nextafter(best+1, math.Inf(1))
	// Filtering preserves the ID order supplied by getSelectorAvailableAuths.
	candidates := tied[:0]
	weights := make([]int64, 0, len(tied))
	for i, weekly := range usage {
		if weekly.usedPercent > cutoff || (weekly.usedPercent == 100 && best < 100) {
			continue
		}
		candidates = append(candidates, tied[i])
		weights = append(weights, weekly.planWeight)
	}
	if lowest := slices.Min(weights); lowest == 0 || lowest == slices.Max(weights) {
		return s.roundRobin.pickAvailable(provider, model, candidates)
	}
	ids := make([]string, len(candidates))
	for i, candidate := range candidates {
		ids[i] = candidate.ID
	}
	route := provider + ":" + canonicalModelLookupKey(model)
	picked, reservation := s.weighted.reservePool(route, candidates, weights, ids, "")
	reservation.finish(true)
	return picked
}

func weeklyResetDay(provider string, quota QuotaState, now time.Time) (string, codexWeeklyUsage) {
	if quota.ObservedAt.IsZero() || quota.ObservedAt.After(now) || now.Sub(quota.ObservedAt) > time.Hour {
		return "", codexWeeklyUsage{}
	}
	signals := make(map[string]string, len(quota.Signals))
	for key, value := range quota.Signals {
		key = strings.ToLower(key)
		value = strings.TrimSpace(value)
		if prev, ok := signals[key]; ok && prev != value {
			switch key {
			case "x-codex-primary-used-percent", "x-codex-secondary-used-percent", "x-codex-plan-type":
				value = "" // A conflict here doesn't invalidate the reset date.
			default:
				return "", codexWeeklyUsage{}
			}
		}
		signals[key] = value
	}
	var usage codexWeeklyUsage
	raw := signals["anthropic-ratelimit-unified-7d-reset"]
	if provider == "codex" {
		// Local T3 relative capacities, independent of configured auth weights.
		switch strings.ToLower(signals["x-codex-plan-type"]) {
		case "pro":
			usage.planWeight = 4
		case "prolite":
			usage.planWeight = 1
		}
		raw = ""
		for _, prefix := range []string{"x-codex-primary-", "x-codex-secondary-"} {
			if signals[prefix+"window-minutes"] != "10080" {
				continue
			}
			reset := signals[prefix+"reset-at"]
			if reset == "" || (raw != "" && reset != raw) {
				return "", codexWeeklyUsage{}
			}
			rawUsed := signals[prefix+"used-percent"]
			used, err := strconv.ParseFloat(rawUsed, 64)
			// ParseFloat also accepts Go's hexadecimal and underscore syntax.
			known := err == nil && used >= 0 && used <= 100 && !strings.ContainsAny(rawUsed, "xX_")
			if raw != "" {
				known = known && usage.known && used == usage.usedPercent
			}
			usage.usedPercent, usage.known = used, known
			raw = reset
		}
	}
	seconds, err := strconv.ParseUint(raw, 10, 63)
	if err != nil || int64(seconds) <= now.Unix() {
		return "", codexWeeklyUsage{}
	}
	reset := time.Unix(int64(seconds), 0).In(resetLocation)
	if reset.Year() > 9999 { // Reject millisecond epochs and other out-of-range dates.
		return "", codexWeeklyUsage{}
	}
	return reset.Format(time.DateOnly), usage
}
