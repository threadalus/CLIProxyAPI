package management

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	metaauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/meta"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

func museQuotaToken(auth *coreauth.Auth) string {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "meta") || auth.Disabled ||
		auth.Status == coreauth.StatusDisabled || auth.RequiresSignIn || auth.AuthSourceKind() == coreauth.AuthSourceConfig {
		return ""
	}
	token := strings.TrimSpace(sdkauth.MetaDCAToken(auth))
	if !strings.HasPrefix(token, "dca:") || len(token) == len("dca:") {
		return ""
	}
	for _, r := range token {
		if r <= ' ' || r > '~' {
			return ""
		}
	}
	now := time.Now()
	for _, key := range []string{"dca_expires_at", "dca_expired"} {
		if expiry, ok := parseLastRefreshValue(auth.Metadata[key]); ok && !expiry.After(now) {
			return ""
		}
	}
	if storage, ok := auth.Storage.(*metaauth.MetaTokenStorage); ok && storage != nil {
		if storage.DCAExpiresAt > 0 && storage.DCAExpiresAt <= now.Unix() {
			return ""
		}
		if expiry, ok := parseLastRefreshValue(storage.DCAExpired); ok && !expiry.After(now) {
			return ""
		}
	}
	return token
}

func parseLastRefreshValue(value any) (time.Time, bool) {
	return coreauth.LastRefreshTimestampFromMetadata(map[string]any{"last_refresh": value})
}

// Registration and the token fingerprint identify the login at an auth index.
// No credentials, upstream responses or transport errors are cached.
type museQuotaKey struct {
	authID    string
	epoch     uint64
	tokenHash [sha256.Size]byte
}

type museQuotaEntry struct {
	ready   chan struct{}
	expires time.Time
	result  *pluginapi.QuotaFetchResponse
}

func (h *Handler) fetchMuseQuota(c *gin.Context, auth *coreauth.Auth) {
	c.Header("Cache-Control", "no-store")
	token := museQuotaToken(auth)
	if token == "" {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Muse quota requires a current device login"})
		return
	}
	result := h.cachedMuseQuota(c.Request.Context(), auth, token)
	h.mu.Lock()
	current := h.currentMuseLogin(auth, token)
	h.mu.Unlock()
	if !current {
		c.JSON(http.StatusConflict, gin.H{"error": "Muse login changed"})
		return
	}
	if result == nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Muse quota unavailable"})
		return
	}
	c.JSON(http.StatusOK, result)
}

// Called with h.mu held so a manager swap cannot reuse a previous login.
func (h *Handler) currentMuseLogin(auth *coreauth.Auth, token string) bool {
	if h.authManager == nil {
		return false
	}
	current, ok := h.authManager.GetByID(auth.ID)
	return ok && current.RegistrationEpoch == auth.RegistrationEpoch && museQuotaToken(current) == token
}

func (h *Handler) cachedMuseQuota(ctx context.Context, auth *coreauth.Auth, token string) *pluginapi.QuotaFetchResponse {
	key := museQuotaKey{auth.ID, auth.RegistrationEpoch, sha256.Sum256([]byte(token))}
	h.mu.Lock()
	if !h.currentMuseLogin(auth, token) {
		h.mu.Unlock()
		return nil
	}
	now := time.Now()
	for k, entry := range h.museQuotaCache {
		if !entry.expires.IsZero() && !now.Before(entry.expires) {
			delete(h.museQuotaCache, k)
		}
	}
	if entry := h.museQuotaCache[key]; entry != nil {
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil
		case <-entry.ready:
			return entry.result
		}
	}
	if h.museQuotaCache == nil {
		h.museQuotaCache = make(map[museQuotaKey]*museQuotaEntry)
	}
	entry := &museQuotaEntry{ready: make(chan struct{})}
	h.museQuotaCache[key] = entry
	transport := h.museQuotaTransport
	if transport == nil {
		transport = h.apiCallTransport(auth, "")
	}
	h.mu.Unlock()

	result, failure := requestMuseQuota(ctx, transport, token)
	if result == nil {
		log.WithFields(log.Fields{"provider": "meta", "reason": failure}).Warn("Muse quota request failed")
	}
	h.mu.Lock()
	entry.result = result
	ttl := 30 * time.Second
	if result == nil {
		ttl = 5 * time.Second
	}
	entry.expires = time.Now().Add(ttl)
	close(entry.ready)
	h.mu.Unlock()
	return result
}

func requestMuseQuota(ctx context.Context, transport http.RoundTripper, token string) (*pluginapi.QuotaFetchResponse, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.meta.ai/muse-code/key", strings.NewReader("{}"))
	if err != nil {
		return nil, "request_build"
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Version", "1.0.0")
	client := http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return nil, "transport"
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Sprintf("http_%d", resp.StatusCode)
	}
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, "read_body"
	}
	if len(data) > limit {
		return nil, "response_too_large"
	}
	if !json.Valid(data) {
		return nil, "invalid_json"
	}
	result := parseMuseQuota(data)
	if result == nil {
		return nil, "invalid_quota"
	}
	return result, ""
}

func museNumber(field ojson.Result) (float64, bool) {
	if field.Type == ojson.String && strings.ContainsAny(field.String(), "xXpP_") {
		return 0, false
	}
	return parseNumericFraction(field)
}

func parseMuseQuota(data []byte) *pluginapi.QuotaFetchResponse {
	group := pluginapi.QuotaGroup{DisplayName: "Muse"}
	for _, window := range []struct{ path, name string }{{"subs_usage.window", "session"}, {"subs_usage.weekly", "weekly"}} {
		raw := ojson.GetBytesNoCopy(data, window.path)
		used, ok := museNumber(raw.Get("used_percent"))
		if !ok || used < 0 || used > 100 {
			continue
		}
		bucket := pluginapi.QuotaBucket{Window: window.name, RemainingFraction: 1 - used/100}
		const lastRFC3339Second = 253402300799 // 9999-12-31T23:59:59Z
		if reset, valid := museNumber(raw.Get("resets_at")); valid && reset > 0 && reset <= lastRFC3339Second && math.Trunc(reset) == reset {
			bucket.ResetTime = time.Unix(int64(reset), 0).UTC().Format(time.RFC3339)
		}
		group.Buckets = append(group.Buckets, bucket)
	}
	if len(group.Buckets) == 0 {
		return nil
	}
	result := &pluginapi.QuotaFetchResponse{Groups: []pluginapi.QuotaGroup{group}}
	for _, path := range []string{"subs_tier_name", "subs_usage.tier"} {
		field := ojson.GetBytesNoCopy(data, path)
		if field.Type != ojson.String {
			continue
		}
		plan := strings.TrimSpace(field.String())
		if plan == "" || len(plan) > 100 || strings.ContainsAny(plan, ":|\r\n") {
			continue
		}
		result.Subscription = &pluginapi.QuotaSubscription{Plan: strings.Clone(plan)}
		break
	}
	return result
}
