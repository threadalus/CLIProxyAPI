package registry

import (
	"slices"
	"testing"
)

func TestRegistryGetAvailableModelsByProviders(t *testing.T) {
	reg := newIsolatedTestRegistry()

	reg.RegisterClient("meta-1", "meta", []*ModelInfo{
		{ID: "muse-wonder-full-1.0", OwnedBy: "meta", DisplayName: "Muse Wonder Full"},
	})
	reg.RegisterClient("claude-1", "claude", []*ModelInfo{
		{ID: "claude-opus-5-6", OwnedBy: "anthropic", DisplayName: "Claude Native"},
		{ID: "claude-sonnet-4-6", OwnedBy: "anthropic", DisplayName: "Claude Sonnet"},
	})
	reg.RegisterClient("antigravity-1", "antigravity", []*ModelInfo{
		{ID: "claude-sonnet-4-6", OwnedBy: "antigravity", DisplayName: "AG Sonnet"},
		{ID: "gemini-4-neon", OwnedBy: "antigravity", DisplayName: "Gemini 4 Neon"},
	})
	// Foreign provider using matching owned_by values must not bleed into native provider scopes.
	reg.RegisterClient("devin-1", "devin", []*ModelInfo{
		{ID: "devin/claude-opus-5-6", OwnedBy: "anthropic", DisplayName: "Devin Claude"},
		{ID: "devin/gpt-6-3-astra", OwnedBy: "openai", DisplayName: "Devin GPT"},
	})
	reg.RegisterClient("codex-1", "codex", []*ModelInfo{
		{ID: "gpt-6.3-astra", OwnedBy: "openai", DisplayName: "GPT 6.3 Astra"},
	})

	metaIDs := make([]string, 0)
	for _, info := range reg.GetAvailableModelInfosByProviders("meta") {
		metaIDs = append(metaIDs, info.ID)
	}
	if !slices.Equal(metaIDs, []string{"muse-wonder-full-1.0"}) {
		t.Fatalf("meta models = %v, want [muse-wonder-full-1.0]", metaIDs)
	}

	codexModels := reg.GetAvailableModelsByProviders("openai", "codex", "openai")
	if len(codexModels) != 1 || codexModels[0]["id"] != "gpt-6.3-astra" {
		t.Fatalf("codex models = %v, want only gpt-6.3-astra", codexModels)
	}

	claudeInfos := reg.GetAvailableModelInfosByProviders("claude", "anthropic")
	if len(claudeInfos) != 2 || claudeInfos[0].ID != "claude-opus-5-6" || claudeInfos[1].ID != "claude-sonnet-4-6" {
		t.Fatalf("claude infos = %+v, want claude-opus-5-6 and claude-sonnet-4-6", claudeInfos)
	}
	// Shared model must use claude's provider-specific metadata rather than antigravity's.
	if claudeInfos[1].DisplayName != "Claude Sonnet" {
		t.Fatalf("shared claude-sonnet-4-6 display_name = %q, want Claude Sonnet", claudeInfos[1].DisplayName)
	}

	// Non-quota suspension on claude removes claude-sonnet-4-6 from claude scope even while antigravity stays healthy.
	reg.SuspendClientModel("claude-1", "claude-sonnet-4-6", "auth_disabled")
	claudeAfterSuspend := reg.GetAvailableModelInfosByProviders("claude", "anthropic")
	if len(claudeAfterSuspend) != 1 || claudeAfterSuspend[0].ID != "claude-opus-5-6" {
		t.Fatalf("claude infos after suspend = %+v, want only claude-opus-5-6", claudeAfterSuspend)
	}
	agInfos := reg.GetAvailableModelInfosByProviders("antigravity")
	if len(agInfos) != 2 || agInfos[0].ID != "claude-sonnet-4-6" || agInfos[1].ID != "gemini-4-neon" {
		t.Fatalf("antigravity infos = %+v, want claude-sonnet-4-6 and gemini-4-neon", agInfos)
	}

	// Quota cooldown keeps a provider's model listed.
	reg.SuspendClientModel("claude-1", "claude-opus-5-6", "quota")
	claudeAfterQuota := reg.GetAvailableModelInfosByProviders("claude", "anthropic")
	if len(claudeAfterQuota) != 1 || claudeAfterQuota[0].ID != "claude-opus-5-6" {
		t.Fatalf("claude infos after quota cooldown = %+v, want claude-opus-5-6 retained", claudeAfterQuota)
	}

	if got := reg.GetAvailableModelInfosByProviders("xai"); len(got) != 0 {
		t.Fatalf("unregistered provider xai = %+v, want empty", got)
	}
	if got := reg.GetAvailableModelsByProviders("openai"); len(got) != 0 {
		t.Fatalf("empty provider filter = %+v, want empty", got)
	}
}
