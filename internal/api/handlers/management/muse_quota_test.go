package management

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	metaauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/meta"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func newMuseHandler(t *testing.T, auths ...*coreauth.Auth) *Handler {
	t.Helper()
	manager := coreauth.NewManager(nil, nil, nil)
	for _, a := range auths {
		if a.Attributes == nil {
			a.Attributes = make(map[string]string)
		}
		a.Attributes["runtime_only"] = "true"
		a.EnsureIndex()
		if _, err := manager.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	return &Handler{authManager: manager}
}

func museRequest(h *Handler, index, extra string) *httptest.ResponseRecorder {
	return musePluginRequest(h, index, "meta", extra)
}

func musePluginRequest(h *Handler, index, pluginID, extra string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Params = gin.Params{{Key: "id", Value: pluginID}}
	c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/plugins/"+pluginID+"/quota", strings.NewReader(`{"auth_index":"`+index+`"`+extra+`}`))
	h.FetchPluginQuota(c)
	return rec
}

func TestMuseQuotaFiles(t *testing.T) {
	h := newMuseHandler(t,
		&coreauth.Auth{ID: "dca", Provider: "meta", Metadata: map[string]any{"dca_token": "dca:private-login", "api_key": "private-key"}},
		&coreauth.Auth{ID: "legacy", Provider: "META", Attributes: map[string]string{"access_token": "dca:private-legacy"}},
		&coreauth.Auth{ID: "storage", Provider: "meta", Storage: &metaauth.MetaTokenStorage{DCAToken: "dca:private-storage"}},
		&coreauth.Auth{ID: "key", Provider: "meta", Attributes: map[string]string{"api_key": "private-key"}},
		&coreauth.Auth{ID: "bad", Provider: "meta", Metadata: map[string]any{"dca_token": "dca:two words"}},
		&coreauth.Auth{ID: "expired", Provider: "meta", Metadata: map[string]any{"dca_token": "dca:private-old", "dca_expires_at": 1}},
		&coreauth.Auth{ID: "other", Provider: "codex", Metadata: map[string]any{"dca_token": "dca:private-other"}},
	)
	for _, v8 := range []bool{false, true} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Set(ConfigV8ContextKey, v8)
		c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/auth-files", nil)
		h.ListAuthFiles(c)
		var list struct {
			Files []map[string]any `json:"files"`
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Files) != 7 {
			t.Fatalf("v8=%t unexpected listing response, status=%d files=%d", v8, rec.Code, len(list.Files))
		}
		for _, file := range list.Files {
			id := file["id"]
			want := id == "dca" || id == "legacy" || id == "storage"
			if (file["supports_quota"] == true) != want || (file["quota_provider"] == "meta") != want {
				t.Errorf("v8=%t id=%s want Muse support=%t", v8, id, want)
			}
		}
		if !v8 && strings.Contains(rec.Body.String(), "private-") {
			t.Error("v0 listing exposed credential material")
		}
	}
}

func TestMuseQuotaRequiresValidLogin(t *testing.T) {
	for _, auth := range []*coreauth.Auth{
		{ID: "key", Provider: "meta", Metadata: map[string]any{"api_key": "private-key", "access_token": "private-key"}},
		{ID: "empty", Provider: "meta", Metadata: map[string]any{"dca_token": "dca:"}},
		{ID: "bad", Provider: "meta", Metadata: map[string]any{"dca_token": "invalid"}},
		{ID: "spaces", Provider: "meta", Metadata: map[string]any{"dca_token": "dca:two words"}},
		{ID: "expired", Provider: "meta", Metadata: map[string]any{"dca_token": "dca:private", "dca_expired": "2000-01-01T00:00:00Z"}},
		{ID: "disabled", Provider: "meta", Disabled: true, Metadata: map[string]any{"dca_token": "dca:private"}},
		{ID: "signed-out", Provider: "meta", RequiresSignIn: true, Metadata: map[string]any{"dca_token": "dca:private"}},
	} {
		h := newMuseHandler(t, auth)
		h.museQuotaTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("invalid DCA login reached upstream")
			return nil, nil
		})
		rec := museRequest(h, auth.Index, "")
		if rec.Code != http.StatusNotImplemented || strings.Contains(rec.Body.String(), "private") {
			t.Errorf("%s got %d, want unavailable without disclosure", auth.ID, rec.Code)
		}
	}
}

const museReply = `{"api_key":"private-minted","email":"private-email","subs_tier_name":" Pro ","subs_usage":{"tier":"Other","window":{"used_percent":"25.5","resets_at":"1800000000"},"weekly":{"used_percent":60,"resets_at":1800600000}}}`

func museResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestMuseQuotaFetch(t *testing.T) {
	auth := &coreauth.Auth{ID: "muse", Provider: "meta", Metadata: map[string]any{"dca_token": " dca:private-login ", "api_key": "private-old", "base_url": "https://invalid.example"}}
	h := newMuseHandler(t, auth)
	before, _ := h.authManager.GetByID(auth.ID)
	var calls atomic.Int32
	h.museQuotaTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		body, err := io.ReadAll(req.Body)
		if err != nil || string(body) != "{}" || req.Method != "POST" || req.URL.String() != "https://api.meta.ai/muse-code/key" ||
			req.Header.Get("Authorization") != "Bearer dca:private-login" || req.Header.Get("Content-Type") != "application/json" ||
			req.Header.Get("Accept") != "application/json" || req.Header.Get("X-Api-Version") != "1.0.0" {
			t.Error("unexpected Muse request")
		}
		if _, ok := req.Context().Deadline(); ok {
			t.Error("quota request imposed a post-connection deadline")
		}
		return museResponse(200, museReply), nil
	})
	const expected = `{"subscription":{"plan":"Pro"},"groups":[{"displayName":"Muse","buckets":[{"window":"session","remainingFraction":0.745,"resetTime":"2027-01-15T08:00:00Z"},{"window":"weekly","remainingFraction":0.4,"resetTime":"2027-01-22T06:40:00Z"}]}]}`
	var clients sync.WaitGroup
	for range 5 {
		clients.Go(func() {
			rec := museRequest(h, auth.Index, `,"provider":"meta","dca_token":"dca:body-override","url":"https://invalid.example"`)
			if rec.Code != 200 || rec.Body.String() != expected {
				t.Errorf("expected only normalized quotas, status %d", rec.Code)
			}
		})
	}
	clients.Wait()
	if rec := museRequest(h, auth.Index, ""); rec.Code != 200 || rec.Body.String() != expected || calls.Load() != 1 {
		t.Fatalf("expected cached success, status=%d calls=%d", rec.Code, calls.Load())
	}
	after, _ := h.authManager.GetByID(auth.ID)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("quota fetch changed account")
	}
}

func TestMuseQuotaRejectsOverrides(t *testing.T) {
	meta := &coreauth.Auth{ID: "muse", Provider: "meta", Metadata: map[string]any{"dca_token": "dca:private-login"}}
	other := &coreauth.Auth{ID: "other", Provider: "codex", Metadata: map[string]any{"dca_token": "dca:private-other"}}
	h := newMuseHandler(t, meta, other)
	h.museQuotaTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("quota override reached the upstream")
		return nil, nil
	})
	for _, tc := range []struct{ index, pluginID string }{
		{meta.Index, "other"},
		{other.Index, "meta"},
	} {
		if rec := musePluginRequest(h, tc.index, tc.pluginID, ""); rec.Code != http.StatusNotFound {
			t.Errorf("plugin mismatch returned %d, want 404", rec.Code)
		}
	}
}

func TestMuseQuotaErrorsArePrivateAndBounded(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{"redirect", 307, "private-redirect"},
		{"unauthorized", 401, "private-unauthorized"},
		{"rate limited", 429, "private-message"},
		{"transport", 0, "private-network-error"},
		{"oversized", 200, museReply + strings.Repeat(" ", 1<<20)},
		{"invalid JSON", 200, museReply + "private-invalid"},
		{"no usage", 200, `{"api_key":"private","subs_tier_name":"Pro"}`},
		{"missing percent", 200, `{"subs_usage":{"window":{"resets_at":1800000000}}}`},
		{"out of range", 200, `{"subs_usage":{"window":{"used_percent":101},"weekly":{"used_percent":-1}}}`},
		{"not decimal", 200, `{"subs_usage":{"window":{"used_percent":"0x1p1"}}}`},
		{"not numeric", 200, `{"subs_usage":{"window":{"used_percent":false},"weekly":{"used_percent":"NaN"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &coreauth.Auth{ID: "muse", Provider: "meta", Metadata: map[string]any{"dca_token": "dca:private"}}
			h := newMuseHandler(t, auth)
			calls := 0
			h.museQuotaTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if tc.code == 0 || calls > 1 {
					return nil, errors.New("private-network-error")
				}
				resp := museResponse(tc.code, tc.body)
				resp.Header.Set("Location", "https://invalid.example/redirect")
				return resp, nil
			})
			for range 2 {
				rec := museRequest(h, auth.Index, "")
				if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "private") || strings.Contains(rec.Body.String(), "groups") {
					t.Fatalf("expected private error response, got status %d", rec.Code)
				}
			}
			if calls != 1 {
				t.Fatalf("expected one call, got %d", calls)
			}
		})
	}
}

func TestMuseQuotaAccountIsolationAndUnknownWindows(t *testing.T) {
	first := &coreauth.Auth{ID: "first", Provider: "meta", Metadata: map[string]any{"dca_token": "dca:first"}}
	second := &coreauth.Auth{ID: "second", Provider: "meta", Metadata: map[string]any{"dca_token": "dca:second"}}
	h := newMuseHandler(t, first, second)
	h.museQuotaTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.Header.Get("Authorization") {
		case "Bearer dca:first":
			return museResponse(200, `{"subs_usage":{"tier":"Basic","window":{"used_percent":100,"resets_at":1800000000000},"weekly":{"used_percent":null}}}`), nil
		case "Bearer dca:second":
			return museResponse(200, `{"subs_usage":{"weekly":{"used_percent":"0"}}}`), nil
		default:
			return nil, errors.New("unexpected credential")
		}
	})
	for _, tc := range []struct{ index, want string }{
		{first.Index, `{"subscription":{"plan":"Basic"},"groups":[{"displayName":"Muse","buckets":[{"window":"session","remainingFraction":0}]}]}`},
		{second.Index, `{"groups":[{"displayName":"Muse","buckets":[{"window":"weekly","remainingFraction":1}]}]}`},
	} {
		rec := museRequest(h, tc.index, "")
		if rec.Code != 200 || rec.Body.String() != tc.want {
			t.Errorf("unexpected account quota, status %d", rec.Code)
		}
	}
	first.Metadata["dca_token"] = "dca:second"
	if _, err := h.authManager.Update(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	rec := museRequest(h, first.Index, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"weekly"`) {
		t.Error("reused the previous login's quota")
	}
}

func TestMuseQuotaCacheExpiresAndTracksCurrentManager(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		auth := &coreauth.Auth{ID: "muse", Provider: "meta", Metadata: map[string]any{"dca_token": "dca:one"}}
		h := newMuseHandler(t, auth)
		calls := 0
		h.museQuotaTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return museResponse(503, "private"), nil
			}
			return museResponse(200, museReply), nil
		})
		check := func(code, n int) {
			t.Helper()
			rec := museRequest(h, auth.Index, "")
			if rec.Code != code || calls != n {
				t.Fatalf("status=%d calls=%d, want %d and %d", rec.Code, calls, code, n)
			}
		}
		check(502, 1)
		time.Sleep(5 * time.Second)
		check(200, 2)
		time.Sleep(29 * time.Second)
		check(200, 2)
		time.Sleep(time.Second)
		check(200, 3)
		other := newMuseHandler(t, &coreauth.Auth{ID: "muse", Provider: "meta", Metadata: map[string]any{"dca_token": "dca:two"}})
		h.SetAuthManager(other.authManager)
		check(200, 4)
	})
}

func TestMuseQuotaDiscardsResponseAfterRelogin(t *testing.T) {
	auth := &coreauth.Auth{ID: "muse", Provider: "meta", Metadata: map[string]any{"dca_token": "dca:original"}}
	h := newMuseHandler(t, auth)
	h.museQuotaTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		auth.Metadata["dca_token"] = "dca:replacement"
		if _, err := h.authManager.Update(context.Background(), auth); err != nil {
			t.Fatal(err)
		}
		return museResponse(200, museReply), nil
	})
	rec := museRequest(h, auth.Index, "")
	if rec.Code != http.StatusConflict || strings.Contains(rec.Body.String(), "groups") {
		t.Fatalf("stale response, status %d", rec.Code)
	}
}
