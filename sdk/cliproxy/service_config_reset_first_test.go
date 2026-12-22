package cliproxy

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestResetFirstRoutingKeepsExistingBinding(t *testing.T) {
	cfg, err := config.ParseConfigBytes([]byte("config-version: 8\nrouting: {strategy: reset-first, session-affinity: true}\n"))
	if err != nil {
		t.Fatal(err)
	}
	selector := newRoutingSelector(normalizedRoutingRuntimeState(cfg))
	if stoppable, ok := selector.(coreauth.StoppableSelector); ok {
		defer stoppable.Stop()
	}
	now := time.Now()
	auths := []*coreauth.Auth{{ID: "a", Provider: "claude"}, {ID: "z", Provider: "claude"}}
	observe := func(auth *coreauth.Auth, days int) {
		headers := make(http.Header)
		headers.Set("Anthropic-Ratelimit-Unified-7d-Reset", strconv.FormatInt(now.AddDate(0, 0, days).Unix(), 10))
		auth.Quota.ObserveResponseHeadersForProvider("claude", headers, now)
	}
	pick := func(session, want string) {
		t.Helper()
		opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {session}}}
		got, errPick := selector.Pick(context.Background(), "mixed", "sonnet", opts, auths)
		if errPick != nil || got == nil {
			t.Fatalf("session %q returned no auth, error %v", session, errPick)
		}
		if got.ID != want {
			t.Fatalf("session %q got %s, want %s", session, got.ID, want)
		}
	}
	observe(auths[0], 5)
	observe(auths[1], 3)
	pick("existing", "z")
	observe(auths[0], 1)
	pick("existing", "z")
	pick("fresh", "a")
}

func TestResetFirstRoutingIsOptIn(t *testing.T) {
	for _, strategy := range []string{"", "unknown", "round-robin"} {
		cfg := &config.Config{}
		cfg.Routing.Strategy = strategy
		if _, ok := newRoutingSelector(normalizedRoutingRuntimeState(cfg)).(*coreauth.RoundRobinSelector); !ok {
			t.Fatalf("strategy %q did not select stock round-robin", strategy)
		}
	}
}
