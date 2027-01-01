package api

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func collectJSONIDs(t *testing.T, body []byte, arrayPath, field string) []string {
	t.Helper()
	arr := ojson.GetBytesNoCopy(body, arrayPath)
	if !arr.IsArray() {
		t.Fatalf("expected array at %q in %s", arrayPath, string(body))
	}
	ids := make([]string, 0)
	arr.ForEach(func(_, item ojson.Result) bool {
		ids = append(ids, item.Get(field).String())
		return true
	})
	sort.Strings(ids)
	return ids
}

func TestProviderScopedModelEndpoints(t *testing.T) {
	server := newTestServer(t)
	reg := registry.GetGlobalRegistry()

	clients := []struct {
		id       string
		provider string
		models   []*registry.ModelInfo
	}{
		{
			id:       "scoped-test-meta",
			provider: "meta",
			models: []*registry.ModelInfo{
				{ID: "muse-wonder-full-1.0", DisplayName: "Muse Wonder Full 1.0", OwnedBy: "meta", Type: "meta", ContextLength: 1000000, MaxCompletionTokens: 128000, SupportedInputModalities: []string{"text"}, SupportedOutputModalities: []string{"text"}},
				{ID: "muse-spark-1.3", DisplayName: "Muse Spark 1.3", OwnedBy: "meta", Type: "meta", ContextLength: 1000000, MaxCompletionTokens: 128000, SupportedInputModalities: []string{"text"}, SupportedOutputModalities: []string{"text"}},
			},
		},
		{
			id:       "scoped-test-codex",
			provider: "codex",
			models: []*registry.ModelInfo{
				{ID: "gpt-6.3-astra", DisplayName: "GPT 6.3 Astra", OwnedBy: "openai", Type: "codex", ContextLength: 400000, MaxCompletionTokens: 128000},
			},
		},
		{
			id:       "scoped-test-claude",
			provider: "claude",
			models: []*registry.ModelInfo{
				{ID: "claude-opus-5-6", DisplayName: "Claude Opus 5.6", OwnedBy: "anthropic", Type: "claude", ContextLength: 1000000, MaxCompletionTokens: 128000},
			},
		},
		{
			id:       "scoped-test-xai",
			provider: "xai",
			models: []*registry.ModelInfo{
				{ID: "grok-4.7", DisplayName: "Grok 4.7", OwnedBy: "xai", Type: "xai", ContextLength: 256000},
			},
		},
		{
			id:       "scoped-test-antigravity",
			provider: "antigravity",
			models: []*registry.ModelInfo{
				{ID: "gemini-4-neon", DisplayName: "Gemini 4 Neon", OwnedBy: "antigravity", Type: "antigravity"},
				{ID: "claude-opus-5-5-high", DisplayName: "Claude Opus 5.5 High", OwnedBy: "antigravity", Type: "antigravity"},
			},
		},
		{
			id:       "scoped-test-devin",
			provider: "devin",
			models: []*registry.ModelInfo{
				{ID: "devin/claude-opus-5-6", DisplayName: "Devin Claude Opus 5.6", OwnedBy: "anthropic", Type: "devin"},
				{ID: "devin/gpt-6-3-astra", DisplayName: "Devin GPT 6.3 Astra", OwnedBy: "openai", Type: "devin"},
				{ID: "devin/grok-4-7", DisplayName: "Devin Grok 4.7", OwnedBy: "xai", Type: "devin"},
				{ID: "devin/muse-wonder-1-0", DisplayName: "Devin Muse", OwnedBy: "devin", Type: "devin"},
			},
		},
		{
			id:       "scoped-test-cursor",
			provider: "cursor",
			models: []*registry.ModelInfo{
				{ID: "cursor/claude-opus-5-6@1m", DisplayName: "Cursor Claude Opus 5.6", OwnedBy: "cursor", Type: "cursor"},
			},
		},
	}

	for _, c := range clients {
		reg.RegisterClient(c.id, c.provider, c.models)
	}
	t.Cleanup(func() {
		for _, c := range clients {
			reg.UnregisterClient(c.id)
		}
	})

	doGet := func(target string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Authorization", "Bearer test-key")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		server.engine.ServeHTTP(rec, req)
		return rec
	}

	t.Run("every client lists everything by default", func(t *testing.T) {
		got := collectJSONIDs(t, doGet("/muse-code/models", nil).Body.Bytes(), "data", "id")
		if !slices.Contains(got, "gpt-6.3-astra") {
			t.Fatalf("/muse-code/models = %v, want the full catalog while own-models-only is off", got)
		}
	})

	scopedCfg := *server.getConfig()
	scopedCfg.Client.OwnModelsOnly = true
	server.UpdateClients(&scopedCfg)

	t.Run("muse-code only lists meta models", func(t *testing.T) {
		rec := doGet("/muse-code/models", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
		}
		got := collectJSONIDs(t, rec.Body.Bytes(), "data", "id")
		want := []string{"muse-spark-1.3", "muse-wonder-full-1.0"}
		if !slices.Equal(got, want) {
			t.Fatalf("/muse-code/models = %v, want %v", got, want)
		}
		entries := parseAPIMuseCodeEntriesByID(t, rec.Body.Bytes())
		if bg := entries["muse-wonder-full-1.0"].Get("metadata.muse-code.background_agent_model").String(); bg != "muse-spark-1.3" {
			t.Fatalf("muse-wonder-full-1.0 background_agent_model = %q, want muse-spark-1.3", bg)
		}
	})

	t.Run("codex client_version only lists codex models", func(t *testing.T) {
		rec := doGet("/v1/models?client_version=0.179.0", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
		}
		got := collectJSONIDs(t, rec.Body.Bytes(), "models", "slug")
		want := []string{"gpt-6.3-astra"}
		if !slices.Equal(got, want) {
			t.Fatalf("/v1/models?client_version = %v, want %v", got, want)
		}
	})

	t.Run("anthropic models only lists claude models without foreign cloaking", func(t *testing.T) {
		rec := doGet("/v1/models", map[string]string{"Anthropic-Version": "2023-06-01"})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
		}
		got := collectJSONIDs(t, rec.Body.Bytes(), "data", "id")
		want := []string{"claude-opus-5-6"}
		if !slices.Equal(got, want) {
			t.Fatalf("Anthropic /v1/models = %v, want %v", got, want)
		}
		for _, id := range got {
			if strings.Contains(id, "-dd-") {
				t.Fatalf("unexpected cloaked foreign model %q in Anthropic /v1/models", id)
			}
		}
	})

	t.Run("grok cli only lists xai models", func(t *testing.T) {
		rec := doGet("/v1/models", map[string]string{"User-Agent": "grok-shell/1.0"})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
		}
		got := collectJSONIDs(t, rec.Body.Bytes(), "data", "id")
		want := []string{"grok-4.7"}
		if !slices.Equal(got, want) {
			t.Fatalf("Grok /v1/models = %v, want %v", got, want)
		}
	})

	t.Run("gemini v1beta only lists google and antigravity models", func(t *testing.T) {
		rec := doGet("/v1beta/models", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
		}
		got := collectJSONIDs(t, rec.Body.Bytes(), "models", "name")
		want := []string{"models/claude-opus-5-5-high", "models/gemini-4-neon"}
		if !slices.Equal(got, want) {
			t.Fatalf("/v1beta/models = %v, want %v", got, want)
		}

		foreignRec := doGet("/v1beta/models/muse-wonder-full-1.0", nil)
		if foreignRec.Code != http.StatusNotFound {
			t.Fatalf("/v1beta/models/muse-wonder-full-1.0 status = %d, want 404", foreignRec.Code)
		}
		nativeRec := doGet("/v1beta/models/gemini-4-neon", nil)
		if nativeRec.Code != http.StatusOK {
			t.Fatalf("/v1beta/models/gemini-4-neon status = %d, want 200", nativeRec.Code)
		}
	})

	t.Run("plain openai v1/models keeps full multi-provider catalog", func(t *testing.T) {
		rec := doGet("/v1/models", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
		}
		got := collectJSONIDs(t, rec.Body.Bytes(), "data", "id")
		want := []string{
			"claude-opus-5-5-high",
			"claude-opus-5-6",
			"cursor/claude-opus-5-6@1m",
			"devin/claude-opus-5-6",
			"devin/gpt-6-3-astra",
			"devin/grok-4-7",
			"devin/muse-wonder-1-0",
			"gemini-4-neon",
			"gpt-6.3-astra",
			"grok-4.7",
			"muse-spark-1.3",
			"muse-wonder-full-1.0",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("plain /v1/models = %v, want %v", got, want)
		}
	})
}
