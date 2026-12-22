package auth

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func resetFirstAuth(id, provider string, reset time.Time) *Auth {
	auth := &Auth{ID: id, Provider: provider, Status: StatusActive}
	headers := make(http.Header)
	epoch := strconv.FormatInt(reset.Unix(), 10)
	if provider == "codex" {
		headers.Set("X-Codex-Primary-Window-Minutes", "10080")
		headers.Set("X-Codex-Primary-Reset-At", epoch)
	} else {
		headers.Set("Anthropic-Ratelimit-Unified-7d-Reset", epoch)
	}
	auth.Quota.ObserveResponseHeadersForProvider(provider, headers, time.Now())
	return auth
}

func resetFirstCodexAuth(id string, reset time.Time, used, plan string) *Auth {
	auth := resetFirstAuth(id, "codex", reset)
	auth.Quota.Signals["X-Codex-Primary-Used-Percent"] = used
	auth.Quota.Signals["X-Codex-Plan-Type"] = plan
	return auth
}

func checkResetFirstPicks(t *testing.T, ctx context.Context, provider string, auths []*Auth, want ...string) {
	t.Helper()
	selector := &ResetFirstSelector{}
	for i, id := range want {
		got, err := selector.Pick(ctx, provider, "model", cliproxyexecutor.Options{}, auths)
		if err != nil || got == nil {
			t.Fatalf("pick %d returned no auth, error %v", i, err)
		}
		if got.ID != id {
			t.Fatalf("pick %d = %q, want %q", i, got.ID, id)
		}
		if !slices.Contains(auths, got) {
			t.Fatalf("pick %d returned a copy of %q", i, id)
		}
	}
}

func TestResetFirstCodexWeeklyUsage(t *testing.T) {
	ctx := context.Background()
	reset := time.Now().Add(24 * time.Hour)
	later := resetFirstCodexAuth("a", reset.AddDate(0, 0, 2), "0", "pro")
	for _, tc := range []struct {
		name, pro, lite, want string
	}{
		{"lower usage beats plan", "24", "9", "z"},
		{"reversed", "9", "24", "b"},
		{"outside one point", "10.26", "9.25", "z"},
		{"exhausted outside tie", "100", "99.75", "z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pro := resetFirstCodexAuth("b", reset, tc.pro, "pro")
			lite := resetFirstCodexAuth("z", reset, tc.lite, "prolite")
			for _, provider := range []string{"codex", "mixed"} {
				checkResetFirstPicks(t, ctx, provider, []*Auth{lite, later, pro}, tc.want, tc.want)
			}
		})
	}
	t.Run("weekly secondary only", func(t *testing.T) {
		a := resetFirstCodexAuth("b", reset, "24", "pro")
		b := resetFirstCodexAuth("z", reset, "99", "prolite")
		b.Quota.Signals["X-Codex-Primary-Window-Minutes"] = "300"
		b.Quota.Signals["X-Codex-Secondary-Window-Minutes"] = "10080"
		b.Quota.Signals["X-Codex-Secondary-Reset-At"] = b.Quota.Signals["X-Codex-Primary-Reset-At"]
		b.Quota.Signals["X-CODEX-secondary-Used-Percent"] = " 9.5 "
		checkResetFirstPicks(t, ctx, "codex", []*Auth{a, b}, "z", "z")
	})
}

func TestResetFirstCodexPlanTies(t *testing.T) {
	ctx := context.Background()
	reset := time.Now().Add(24 * time.Hour)
	for _, tc := range []struct{ pro, lite, outside string }{
		{"0", "0", "1.01"}, {"0.75", "0", "1.01"}, {"1", "0", "1.01"}, {"1.57", "0.57", "1.58"},
	} {
		t.Run("pro used "+tc.pro, func(t *testing.T) {
			pro := resetFirstCodexAuth("z", reset, tc.pro, " PRO ")
			lite := resetFirstCodexAuth("b", reset, tc.lite, "prolite")
			other := resetFirstCodexAuth("a", reset, tc.outside, "unknown")
			selector := &ResetFirstSelector{}
			for i, want := range []*Auth{pro, pro, lite, pro, pro} {
				for _, route := range [][2]string{{"codex", "one"}, {"codex", "two"}, {"mixed", "one"}} {
					auths := []*Auth{pro, other, lite}
					if i%2 == 1 {
						slices.Reverse(auths)
					}
					got, err := selector.Pick(ctx, route[0], route[1], cliproxyexecutor.Options{}, auths)
					if err != nil || got != want {
						t.Fatalf("route %v pick %d = %p, want %s (%p), error %v", route, i, got, want.ID, want, err)
					}
				}
			}
		})
	}
	for _, plan := range []string{"pro", "unknown", ""} {
		t.Run("ordinary rotation with plan "+plan, func(t *testing.T) {
			pro := resetFirstCodexAuth("z", reset, "9.5", "pro")
			peer := resetFirstCodexAuth("b", reset, "9", plan)
			other := resetFirstCodexAuth("a", reset, "24", "prolite")
			checkResetFirstPicks(t, ctx, "codex", []*Auth{pro, peer, other}, "b", "z", "b")
		})
	}
}

func TestResetFirstCodexIncompleteUsage(t *testing.T) {
	ctx := context.Background()
	reset := time.Now().Add(24 * time.Hour)
	later := resetFirstCodexAuth("a", reset.AddDate(0, 0, 2), "0", "pro")
	peer := resetFirstCodexAuth("z", reset, "9", "pro")
	for _, tc := range []struct {
		name string
		used string
	}{
		{"missing", ""}, {"negative", "-1"}, {"over", "100.01"}, {"invalid", "oops"},
		{"not a number", "NaN"}, {"infinite", "+Inf"}, {"hex", "0x1p1"}, {"separator", "2_4"},
		{"wrong window", "24"},
		{"conflicting casing", "24"}, {"conflicting usage", "24"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := resetFirstCodexAuth("b", reset, tc.used, "prolite")
			signals := auth.Quota.Signals
			switch tc.name {
			case "missing":
				delete(signals, "X-Codex-Primary-Used-Percent")
			case "wrong window":
				delete(signals, "X-Codex-Primary-Used-Percent")
				signals["X-Codex-Secondary-Window-Minutes"] = "300"
				signals["X-Codex-Secondary-Used-Percent"] = tc.used
			case "conflicting casing":
				signals["x-codex-primary-used-percent"] = "25"
			case "conflicting usage":
				signals["X-Codex-Secondary-Window-Minutes"] = "10080"
				signals["X-Codex-Secondary-Reset-At"] = signals["X-Codex-Primary-Reset-At"]
				signals["X-Codex-Secondary-Used-Percent"] = "25"
			}
			checkResetFirstPicks(t, ctx, "codex", []*Auth{later, peer, auth}, "b", "z", "b")
		})
	}
}

func TestResetFirstQuotaFallbacks(t *testing.T) {
	ctx := context.Background()
	reset := time.Now().Add(24 * time.Hour)
	pro := resetFirstCodexAuth("z", reset, "9", "pro")
	lite := resetFirstCodexAuth("b", reset, "24", "prolite")
	stale := resetFirstCodexAuth("a", reset.AddDate(0, 0, 2), "50", "pro")
	stale.Quota.ObservedAt = time.Now().Add(-2 * time.Hour)
	checkResetFirstPicks(t, ctx, "codex", []*Auth{pro, lite, stale}, "a", "b", "z")
	claude := resetFirstAuth("a", "claude", reset)
	claude.Quota.Signals["Anthropic-Ratelimit-Unified-7d-Utilization"] = "0.80"
	peer := resetFirstAuth("z", "claude", reset)
	peer.Quota.Signals["Anthropic-Ratelimit-Unified-7d-Utilization"] = "0.01"
	checkResetFirstPicks(t, ctx, "claude", []*Auth{claude, peer}, "a", "z", "a")
	checkResetFirstPicks(t, ctx, "mixed", []*Auth{claude, pro, lite}, "a", "b", "z")
}

func TestResetFirstQuotaPreservesSessionAffinity(t *testing.T) {
	selector := NewSessionAffinitySelector(&ResetFirstSelector{})
	defer selector.Stop()
	reset := time.Now().Add(24 * time.Hour)
	pro := resetFirstCodexAuth("z", reset, "9", "pro")
	lite := resetFirstCodexAuth("b", reset, "24", "prolite")
	for _, tc := range []struct{ session, want string }{
		{"original", "z"}, {"original", "z"}, {"fresh", "b"},
	} {
		opts := cliproxyexecutor.Options{Headers: http.Header{"Session_id": {tc.session}}}
		got, err := selector.Pick(context.Background(), "mixed", "model", opts, []*Auth{pro, lite})
		if err != nil || got == nil {
			t.Fatalf("session %q returned no auth, error %v", tc.session, err)
		}
		if got.ID != tc.want {
			t.Fatalf("session %q got %s, want %s", tc.session, got.ID, tc.want)
		}
		pro.Quota.Signals["X-Codex-Primary-Used-Percent"] = "50"
	}
}

func TestResetFirstMelbourneCalendar(t *testing.T) {
	ctx := context.Background()
	loc, err := time.LoadLocation("Australia/Melbourne")
	if err != nil {
		t.Fatal(err)
	}
	y, m, d := time.Now().In(loc).Date()
	midnight := time.Date(y, m, d+2, 0, 0, 0, 0, loc)
	t.Run("earlier Claude day wins despite reversed IDs and equal UTC dates", func(t *testing.T) {
		early := resetFirstAuth("z", "claude", midnight.Add(-time.Minute))
		early.Quota.Signals = map[string]string{"anthropic-RATELIMIT-unified-7D-reset": early.Quota.Signals["Anthropic-Ratelimit-Unified-7d-Reset"]}
		late := resetFirstAuth("a", "claude", midnight.Add(time.Minute))
		checkResetFirstPicks(t, ctx, "CLAUDE", []*Auth{early, late}, "z", "z")
	})
	t.Run("25 minute Codex tie across UTC midnight", func(t *testing.T) {
		utcMidnight := time.Date(y, m, d+2, 0, 0, 0, 0, time.UTC)
		first := resetFirstAuth("z", "codex", utcMidnight.Add(-10*time.Minute))
		second := resetFirstAuth("b", "codex", utcMidnight.Add(15*time.Minute))
		checkResetFirstPicks(t, ctx, "codex", []*Auth{first, second}, "b", "z", "b")
		later := resetFirstAuth("a", "codex", utcMidnight.AddDate(0, 0, 1))
		checkResetFirstPicks(t, ctx, "codex", []*Auth{first, later, second}, "b", "z", "b", "z")
	})
	t.Run("Codex secondary weekly window ignores the shorter primary", func(t *testing.T) {
		early := resetFirstAuth("z", "codex", midnight.AddDate(0, 0, 3))
		early.Quota.Signals["X-Codex-Primary-Window-Minutes"] = "300"
		early.Quota.Signals["x-codex-secondary-window-minutes"] = "10080"
		early.Quota.Signals["X-CODEX-SECONDARY-RESET-AT"] = strconv.FormatInt(midnight.Unix(), 10)
		late := resetFirstAuth("a", "codex", midnight.AddDate(0, 0, 1))
		checkResetFirstPicks(t, ctx, "codex", []*Auth{late, early}, "z", "z")
	})
}

func TestResetFirstUntrustedPoolUsesRoundRobin(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	early := resetFirstAuth("z", "codex", now.Add(24*time.Hour))
	late := resetFirstAuth("a", "codex", now.Add(96*time.Hour))
	for _, tc := range []struct {
		name   string
		change func(*QuotaState)
	}{
		{"missing snapshot", func(q *QuotaState) { q.Signals = nil }},
		{"missing observation time", func(q *QuotaState) { q.ObservedAt = time.Time{} }},
		{"future observation", func(q *QuotaState) { q.ObservedAt = now.Add(time.Minute) }},
		{"stale observation", func(q *QuotaState) { q.ObservedAt = now.Add(-time.Hour - time.Second) }},
		{"expired reset", func(q *QuotaState) { q.Signals["X-Codex-Primary-Reset-At"] = strconv.FormatInt(now.Unix(), 10) }},
		{"malformed reset", func(q *QuotaState) { q.Signals["X-Codex-Primary-Reset-At"] = "invalid" }},
		{"milliseconds", func(q *QuotaState) { q.Signals["X-Codex-Primary-Reset-At"] = strconv.FormatInt(now.UnixMilli(), 10) }},
		{"wrong window", func(q *QuotaState) { q.Signals["X-Codex-Primary-Window-Minutes"] = "300" }},
		{"mismatched windows", func(q *QuotaState) {
			delete(q.Signals, "X-Codex-Primary-Window-Minutes")
			q.Signals["X-Codex-Secondary-Window-Minutes"] = "10080"
		}},
		{"conflicting weekly windows", func(q *QuotaState) {
			q.Signals["X-Codex-Secondary-Window-Minutes"] = "10080"
			q.Signals["X-Codex-Secondary-Reset-At"] = strconv.FormatInt(now.Add(72*time.Hour).Unix(), 10)
		}},
		{"conflicting header casing", func(q *QuotaState) {
			q.Signals["x-codex-primary-reset-at"] = strconv.FormatInt(now.Add(72*time.Hour).Unix(), 10)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uncertain := resetFirstAuth("b", "codex", now.Add(48*time.Hour))
			tc.change(&uncertain.Quota)
			checkResetFirstPicks(t, ctx, "codex", []*Auth{early, uncertain, late}, "a", "b", "z", "a")
		})
	}
	checkResetFirstPicks(t, ctx, "codex", []*Auth{early}, "z", "z")
	checkResetFirstPicks(t, ctx, "other", []*Auth{early, late}, "a", "z", "a")
	claude := resetFirstAuth("a", "claude", now.Add(96*time.Hour))
	checkResetFirstPicks(t, ctx, "mixed", []*Auth{early, claude}, "a", "z", "a")
}

func TestResetFirstEligibilityBeforeDates(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	low := resetFirstAuth("a", "codex", now.Add(24*time.Hour))
	low.Attributes = map[string]string{"priority": "-1"}
	disabled := &Auth{ID: "b", Provider: "codex", Status: StatusDisabled}
	cooling := resetFirstAuth("c", "codex", now.Add(24*time.Hour))
	cooling.Quota.Exceeded = true
	cooling.Quota.Reason = "credential_quota"
	cooling.Quota.NextRecoverAt = now.Add(time.Hour)
	httpOnly := resetFirstAuth("z", "codex", now.Add(48*time.Hour))
	ws := resetFirstAuth("y", "codex", now.Add(96*time.Hour))
	ws.Attributes = map[string]string{"websockets": "true"}
	auths := []*Auth{low, disabled, cooling, httpOnly, ws}
	checkResetFirstPicks(t, ctx, "codex", auths, "z", "z")
	checkResetFirstPicks(t, cliproxyexecutor.WithDownstreamWebsocket(ctx), "codex", auths, "y", "y")
	checkResetFirstPicks(t, cliproxyexecutor.WithDownstreamWebsocket(ctx), "mixed", auths, "y", "y")
}

func TestResetFirstRejectsUnboundAntigravityKeepalive(t *testing.T) {
	auths := []*Auth{
		{ID: "antigravity-a", Provider: "antigravity", Status: StatusActive},
		{ID: "antigravity-b", Provider: "antigravity", Status: StatusActive},
	}
	payload := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
	got, err := (&ResetFirstSelector{}).Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
		OriginalRequest: payload,
	}, auths)
	if got != nil || err == nil {
		t.Fatalf("unbound Antigravity keepalive returned auth=%v, err=%v", got, err)
	}
}

func TestResetFirstManagerRetryExcludesTriedAuth(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelector(&ResetFirstSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)
	manager.RegisterExecutor(&mockCustomErrorExecutor{identifier: "codex"})
	now := time.Now()
	for id, days := range map[string]int{"a": 5, "b": 3, "z": 1} {
		if _, err := manager.Register(ctx, resetFirstAuth(id, "codex", now.AddDate(0, 0, days))); err != nil {
			t.Fatal(err)
		}
	}
	tried := make(map[string]struct{})
	for _, want := range []string{"z", "b", "a"} {
		opts := cliproxyexecutor.Options{Headers: http.Header{"Session_id": {"retry-session"}}}
		got, _, _, err := manager.pickNextMixed(ctx, []string{"codex"}, "", opts, tried)
		if err != nil || got == nil {
			t.Fatalf("no auth, error %v", err)
		}
		if got.ID != want {
			t.Fatalf("got %q, want %q after %v", got.ID, want, tried)
		}
		tried[got.ID] = struct{}{}
	}
}
