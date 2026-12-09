package model_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
)

func TestModelRegistryLifecycleAndAtomicReplace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	modelsPath := filepath.Join(dir, "config", "models.json")

	// Missing initialization writes clean v1 models.json atomically.
	reg, err := model.OpenModelRegistry(modelsPath)
	if err != nil {
		t.Fatalf("OpenModelRegistry init error: %v", err)
	}
	assertZeroTmpFiles(t, filepath.Dir(modelsPath))
	if got := reg.Models(); len(got) != 0 {
		t.Fatalf("initial Models() = %#v, want empty", got)
	}

	cfg := model.ModelsConfig{
		Version:   model.CurrentModelsConfigVersion,
		Favorites: []string{"anthropic/claude-sonnet-4-5"},
		Providers: map[string]model.ProviderConfig{
			"anthropic": testkit.ProviderCfg("Anthropic", model.WireAPIAnthropicMessages, "https://api.anthropic.com",
				testkit.ModelCfg("claude-sonnet-4-5", func(m *model.ModelConfig) {
					m.DisplayName = "Claude Sonnet 4.5"
					m.ContextWindow = 200000
					m.MaxOutput = 64000
					m.Inputs = []string{"text", "image"}
					m.Reasoning = true
					m.DefaultThinking = model.ThinkingLevelMedium
					m.ThinkingLevelMap = testkit.ThinkingMap(
						map[model.ThinkingLevel]string{
							model.ThinkingLevelOff:    "off",
							model.ThinkingLevelLow:    "low",
							model.ThinkingLevelMedium: "medium",
							model.ThinkingLevelHigh:   "high",
						},
						model.ThinkingLevelXHigh, model.ThinkingLevelMax, model.ThinkingLevelUltra,
					)
					m.ThinkingMapSource = model.ThinkingMapSourceUser
					m.Pricing = &model.Pricing{
						Source:             model.PricingSourceConfigured,
						InputUncachedPer1M: testkit.Ptr(3.0),
						OutputPer1M:        testkit.Ptr(15.0),
					}
				}),
			),
		},
	}
	testkit.AssertJSONRoundtrip(t, cfg)

	if err := reg.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig error: %v", err)
	}
	assertZeroTmpFiles(t, filepath.Dir(modelsPath))

	// A second registry instance loads the persisted schema identically.
	reloaded, err := model.OpenModelRegistry(modelsPath)
	if err != nil {
		t.Fatalf("OpenModelRegistry reload error: %v", err)
	}
	if !reflect.DeepEqual(reloaded.Config(), cfg) {
		t.Fatalf("reloaded Config() mismatch:\n got: %#v\nwant: %#v", reloaded.Config(), cfg)
	}

	// Failed Reload on corrupted disk file preserves valid in-memory registry.
	if err := os.WriteFile(modelsPath, []byte("{bad-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := reg.Reload(); err == nil {
		t.Fatal("Reload() on corrupted JSON succeeded, want error")
	}
	if _, ok := reg.Model("anthropic", "claude-sonnet-4-5"); !ok {
		t.Fatal("in-memory model lost after failed Reload()")
	}

	// UpsertModel, DeleteModel, and DeleteProvider cascade favorite cleanup cleanly.
	if err := reg.UpsertModel("anthropic", testkit.ModelCfg("claude-haiku-4-5")); err != nil {
		t.Fatalf("UpsertModel error: %v", err)
	}
	if err := reg.DeleteModel("anthropic", "claude-sonnet-4-5"); err != nil {
		t.Fatalf("DeleteModel error: %v", err)
	}
	if len(reg.Config().Favorites) != 0 {
		t.Fatalf("Favorites after deleting model = %#v, want empty", reg.Config().Favorites)
	}
	if err := reg.DeleteProvider("anthropic"); err != nil {
		t.Fatalf("DeleteProvider error: %v", err)
	}
	if err := reg.DeleteProvider("anthropic"); !errors.Is(err, model.ErrProviderNotFound) {
		t.Fatalf("DeleteProvider(missing) err = %v, want ErrProviderNotFound", err)
	}
}

func TestModelRegistryGroupingResolveAndCompatMerge(t *testing.T) {
	t.Parallel()

	reg, err := model.OpenModelRegistry(filepath.Join(t.TempDir(), "models.json"))
	if err != nil {
		t.Fatal(err)
	}

	err = reg.SaveConfig(model.ModelsConfig{
		Version: model.CurrentModelsConfigVersion,
		Favorites: []string{
			"openai/gpt-5",
			"anthropic/claude-sonnet-4-5",
			"openai/gpt-5", // duplicate should be ignored
			"stale/missing",
		},
		Providers: map[string]model.ProviderConfig{
			"anthropic": {
				Name:    "Anthropic",
				WireAPI: model.WireAPIAnthropicMessages,
				BaseURL: "https://api.anthropic.com",
				Models: []model.ModelConfig{
					testkit.ModelCfg("claude-sonnet-4-5"),
					testkit.ModelCfg("claude-haiku-4-5"),
				},
			},
			"google": {
				Name:    "Google",
				WireAPI: model.WireAPIGoogleGemini,
				Models: []model.ModelConfig{
					testkit.ModelCfg("gemini-2.5-pro"),
				},
			},
			"openai": {
				Name:    "OpenAI",
				WireAPI: model.WireAPIOpenAIResponses,
				BaseURL: "https://api.openai.com/v1",
				Compat: &model.CompatConfig{
					SupportsStore: testkit.Ptr(false),
					Headers:       map[string]string{"X-Org": "org-1", "X-Env": "prod"},
				},
				Models: []model.ModelConfig{
					testkit.ModelCfg("gpt-5"),
					testkit.ModelCfg("gpt-4.1", func(m *model.ModelConfig) {
						m.WireAPI = model.WireAPIOpenAICompletions
						m.Compat = &model.CompatConfig{
							SupportsStore: testkit.Ptr(true),
							Headers:       map[string]string{"X-Env": "override"},
						}
					}),
				},
			},
			"openrouter": {
				Name:    "OpenRouter",
				WireAPI: model.WireAPIOpenAICompletions,
				Models: []model.ModelConfig{
					testkit.ModelCfg("anthropic/claude-sonnet-4"),
					testkit.ModelCfg("gpt-5"), // same bare ID as openai/gpt-5
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveConfig error: %v", err)
	}

	// SetFavorites removes google from Providers group if its sole model is favored.
	if err := reg.SetFavorites([]string{"openai/gpt-5", "google/gemini-2.5-pro", "openai/gpt-5", "stale/id"}); err != nil {
		t.Fatal(err)
	}
	grouped := reg.GroupedModels()

	if len(grouped.Favorites) != 2 ||
		grouped.Favorites[0].Ref != "openai/gpt-5" ||
		grouped.Favorites[1].Ref != "google/gemini-2.5-pro" {
		t.Fatalf("Favorites = %#v, want [openai/gpt-5, google/gemini-2.5-pro]", grouped.Favorites)
	}
	// Google had only 1 model and it is in Favorites, so remaining provider groups are anthropic, openai, openrouter.
	if len(grouped.Providers) != 3 ||
		grouped.Providers[0].ProviderID != "anthropic" ||
		grouped.Providers[1].ProviderID != "openai" ||
		grouped.Providers[2].ProviderID != "openrouter" {
		t.Fatalf("remaining provider groups = %#v", grouped.Providers)
	}
	if len(grouped.Providers[1].Models) != 1 || grouped.Providers[1].Models[0].Spec.Model != "gpt-4.1" {
		t.Fatalf("openai remaining models = %#v, want only gpt-4.1", grouped.Providers[1].Models)
	}

	// Resolve supports canonical ref, OpenRouter slashed model ID, unique bare ID, and detects ambiguity.
	orSpec, err := reg.Resolve("openrouter/anthropic/claude-sonnet-4")
	if err != nil || orSpec.Provider != "openrouter" || orSpec.Model != "anthropic/claude-sonnet-4" {
		t.Fatalf("Resolve(openrouter slashed) = (%#v, %v)", orSpec, err)
	}
	bareSpec, err := reg.Resolve("claude-haiku-4-5")
	if err != nil || bareSpec.Provider != "anthropic" {
		t.Fatalf("Resolve(unique bare) = (%#v, %v)", bareSpec, err)
	}
	if _, err := reg.Resolve("gpt-5"); !errors.Is(err, model.ErrAmbiguousModel) {
		t.Fatalf("Resolve(ambiguous gpt-5) err = %v, want ErrAmbiguousModel", err)
	}

	// Provider/Model Compat merge and WireAPI override.
	gpt41, ok := reg.Model("openai", "gpt-4.1")
	if !ok {
		t.Fatal("Model(openai, gpt-4.1) missing")
	}
	if gpt41.WireAPI != model.WireAPIOpenAICompletions {
		t.Fatalf("WireAPI override = %q, want openai-completions", gpt41.WireAPI)
	}
	if gpt41.Compat == nil || gpt41.Compat.SupportsStore == nil || !*gpt41.Compat.SupportsStore ||
		gpt41.Compat.Headers["X-Org"] != "org-1" || gpt41.Compat.Headers["X-Env"] != "override" {
		t.Fatalf("Compat merge = %#v", gpt41.Compat)
	}
}

func TestThinkingClampAndUserLockProtection(t *testing.T) {
	t.Parallel()

	reasoningSpec := model.ModelSpec{
		Provider:        "custom",
		Model:           "reasoner-x",
		WireAPI:         model.WireAPIOpenAIResponses,
		Reasoning:       true,
		DefaultThinking: model.ThinkingLevelMedium,
		ThinkingLevelMap: testkit.ThinkingMap(
			map[model.ThinkingLevel]string{
				model.ThinkingLevelOff:  "none",
				model.ThinkingLevelLow:  "low",
				model.ThinkingLevelHigh: "high",
				model.ThinkingLevelMax:  "max",
			},
			model.ThinkingLevelMedium, model.ThinkingLevelXHigh, model.ThinkingLevelUltra,
		),
	}
	highOnlySpec := model.ModelSpec{
		Provider:  "custom",
		Model:     "high-only",
		WireAPI:   model.WireAPIOpenAICompletions,
		Reasoning: true,
		ThinkingLevelMap: testkit.ThinkingMap(map[model.ThinkingLevel]string{
			model.ThinkingLevelHigh: "high",
		}),
	}
	nonReasoningSpec := model.ModelSpec{
		Provider:  "openai",
		Model:     "gpt-4.1",
		WireAPI:   model.WireAPIOpenAICompletions,
		Reasoning: false,
		ThinkingLevelMap: testkit.ThinkingMap(map[model.ThinkingLevel]string{
			model.ThinkingLevelHigh: "should-be-ignored",
		}),
	}

	clampCases := []struct {
		name      string
		spec      model.ModelSpec
		desired   model.ThinkingLevel
		wantLevel model.ThinkingLevel
		wantParam string
		wantOK    bool
	}{
		{
			name:      "non-reasoning always clamps to off",
			spec:      nonReasoningSpec,
			desired:   model.ThinkingLevelUltra,
			wantLevel: model.ThinkingLevelOff,
		},
		{
			name:      "supported level preserved",
			spec:      reasoningSpec,
			desired:   model.ThinkingLevelHigh,
			wantLevel: model.ThinkingLevelHigh,
			wantParam: "high",
			wantOK:    true,
		},
		{
			name:      "ultra clamps downward to max",
			spec:      reasoningSpec,
			desired:   model.ThinkingLevelUltra,
			wantLevel: model.ThinkingLevelMax,
			wantParam: "max",
			wantOK:    true,
		},
		{
			name:      "xhigh clamps downward to high",
			spec:      reasoningSpec,
			desired:   model.ThinkingLevelXHigh,
			wantLevel: model.ThinkingLevelHigh,
			wantParam: "high",
			wantOK:    true,
		},
		{
			name:      "unsupported medium clamps downward to low",
			spec:      reasoningSpec,
			desired:   model.ThinkingLevelMedium,
			wantLevel: model.ThinkingLevelLow,
			wantParam: "low",
			wantOK:    true,
		},
		{
			name:      "never clamps upward from low to high",
			spec:      highOnlySpec,
			desired:   model.ThinkingLevelLow,
			wantLevel: model.ThinkingLevelOff,
		},
		{
			name:      "off stays off",
			spec:      reasoningSpec,
			desired:   model.ThinkingLevelOff,
			wantLevel: model.ThinkingLevelOff,
			wantParam: "none",
			wantOK:    true,
		},
		{
			name:      "empty falls back to clamped default",
			spec:      reasoningSpec,
			desired:   "",
			wantLevel: model.ThinkingLevelLow,
			wantParam: "low",
			wantOK:    true,
		},
	}

	for _, tc := range clampCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotLevel, gotParam, gotOK := model.ResolveThinkingParam(tc.spec, tc.desired)
			if gotLevel != tc.wantLevel || gotParam != tc.wantParam || gotOK != tc.wantOK {
				t.Fatalf("ResolveThinkingParam(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tc.desired, gotLevel, gotParam, gotOK, tc.wantLevel, tc.wantParam, tc.wantOK)
			}
		})
	}

	// Verify thinking_map_source = "user" lock and manual override protection on merge.
	reg, err := model.OpenModelRegistry(filepath.Join(t.TempDir(), "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.UpsertProvider("anthropic", testkit.ProviderCfg("Anthropic", model.WireAPIAnthropicMessages, "https://api.anthropic.com",
		testkit.ModelCfg("claude-sonnet-4-5", func(m *model.ModelConfig) {
			m.ContextWindow = 64000 // user custom threshold for earlier M3 compaction
			m.Reasoning = true
			m.ThinkingMapSource = model.ThinkingMapSourceAuto
		}),
		testkit.ModelCfg("claude-opus-4-6", func(m *model.ModelConfig) {
			m.Reasoning = true
			m.ThinkingMapSource = model.ThinkingMapSourceAuto
		}),
	)); err != nil {
		t.Fatal(err)
	}

	customMap := testkit.ThinkingMap(map[model.ThinkingLevel]string{
		model.ThinkingLevelOff:   "disabled",
		model.ThinkingLevelXHigh: "extra_high",
	})
	if err := reg.SetThinkingLevelMap("anthropic", "claude-sonnet-4-5", customMap); err != nil {
		t.Fatalf("SetThinkingLevelMap error: %v", err)
	}

	// Re-run auto-inference & merge for both models.
	inferredSonnet := model.InferModelConfig(model.WireAPIAnthropicMessages, model.MetadataHint{ID: "claude-sonnet-4-5"})
	inferredOpus := model.InferModelConfig(model.WireAPIAnthropicMessages, model.MetadataHint{ID: "claude-opus-4-6"})
	if err := reg.MergeDiscoveredModels("anthropic", []model.ModelConfig{inferredSonnet, inferredOpus}); err != nil {
		t.Fatalf("MergeDiscoveredModels error: %v", err)
	}

	locked, ok := reg.Model("anthropic", "claude-sonnet-4-5")
	if !ok {
		t.Fatal("locked model missing")
	}
	if locked.ThinkingMapSource != model.ThinkingMapSourceUser {
		t.Fatalf("ThinkingMapSource = %q, want user", locked.ThinkingMapSource)
	}
	if locked.ContextWindow != 64000 {
		t.Fatalf("ContextWindow override lost: got %d, want 64000", locked.ContextWindow)
	}
	if ptr := locked.ThinkingLevelMap[model.ThinkingLevelXHigh]; ptr == nil || *ptr != "extra_high" {
		t.Fatalf("user-locked ThinkingLevelMap overwritten: %#v", locked.ThinkingLevelMap)
	}

	autoModel, ok := reg.Model("anthropic", "claude-opus-4-6")
	if !ok {
		t.Fatal("auto model missing")
	}
	if autoModel.ThinkingMapSource != model.ThinkingMapSourceAuto || autoModel.ContextWindow != 200000 {
		t.Fatalf("auto model not inferred on merge: %#v", autoModel)
	}
	if ptr := autoModel.ThinkingLevelMap[model.ThinkingLevelMax]; ptr == nil || *ptr != "max" {
		t.Fatalf("claude-opus-4-6 max thinking map missing: %#v", autoModel.ThinkingLevelMap)
	}

	clamped, err := reg.ClampThinking("anthropic", "claude-sonnet-4-5", model.ThinkingLevelMax)
	if err != nil || clamped != model.ThinkingLevelXHigh {
		t.Fatalf("ClampThinking = (%q, %v), want (xhigh, nil)", clamped, err)
	}
}

func TestModelRegistryConcurrentRace(t *testing.T) {
	t.Parallel()

	modelsPath := filepath.Join(t.TempDir(), "models.json")
	reg, err := model.OpenModelRegistry(modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.UpsertProvider("openai", testkit.ProviderCfg("OpenAI", model.WireAPIOpenAIResponses, "https://api.openai.com/v1",
		testkit.ModelCfg("gpt-5", func(m *model.ModelConfig) {
			m.Reasoning = true
			m.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
				model.ThinkingLevelOff:  "none",
				model.ThinkingLevelHigh: "high",
			})
		}),
	)); err != nil {
		t.Fatal(err)
	}

	const workers = 6
	const iters = 15
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)

	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				switch id % 3 {
				case 0:
					if err := reg.UpsertModel("openai", testkit.ModelCfg(fmt.Sprintf("m-%d-%d", id, i))); err != nil {
						errCh <- err
					}
				case 1:
					_ = reg.GroupedModels()
					_ = reg.Models()
					_, _ = reg.Resolve("openai/gpt-5")
					if _, err := reg.ClampThinking("openai", "gpt-5", model.ThinkingLevelUltra); err != nil {
						errCh <- err
					}
				default:
					if err := reg.Reload(); err != nil {
						errCh <- err
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent ModelRegistry operation failed: %v", err)
	}
	assertZeroTmpFiles(t, filepath.Dir(modelsPath))
}

func TestInferModelConfigAndValidation(t *testing.T) {
	t.Parallel()

	inferCases := []struct {
		id            string
		wireAPI       model.WireAPI
		wantReasoning bool
		wantMinCtx    int
	}{
		{id: "claude-3-5-sonnet-20241022", wireAPI: model.WireAPIAnthropicMessages, wantReasoning: false, wantMinCtx: 200000},
		{id: "o3-mini", wireAPI: model.WireAPIOpenAIResponses, wantReasoning: true, wantMinCtx: 200000},
		{id: "deepseek-reasoner", wireAPI: model.WireAPIOpenAICompletions, wantReasoning: true, wantMinCtx: 131072},
		{id: "deepseek-chat", wireAPI: model.WireAPIOpenAICompletions, wantReasoning: false, wantMinCtx: 131072},
		{id: "gemini-3-pro", wireAPI: model.WireAPIGoogleGemini, wantReasoning: true, wantMinCtx: 1048576},
		{id: "custom-model", wireAPI: model.WireAPIGoogleGemini, wantReasoning: false, wantMinCtx: 128000},
	}
	for _, tc := range inferCases {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			got := model.InferModelConfig(tc.wireAPI, model.MetadataHint{ID: tc.id})
			if got.Reasoning != tc.wantReasoning || got.ContextWindow < tc.wantMinCtx ||
				got.ThinkingMapSource != model.ThinkingMapSourceAuto {
				t.Fatalf("InferModelConfig(%q) = %#v", tc.id, got)
			}
		})
	}

	reg, err := model.OpenModelRegistry(filepath.Join(t.TempDir(), "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	invalidConfigs := []model.ModelsConfig{
		{Version: 99, Providers: map[string]model.ProviderConfig{}},
		{Version: 1, Providers: map[string]model.ProviderConfig{"bad/id": {WireAPI: model.WireAPIOpenAIResponses}}},
		{Version: 1, Providers: map[string]model.ProviderConfig{"p": {WireAPI: "invalid"}}},
		{Version: 1, Providers: map[string]model.ProviderConfig{"p": {WireAPI: model.WireAPIOpenAIResponses, BaseURL: "ftp://bad"}}},
		{Version: 1, Providers: map[string]model.ProviderConfig{
			"p": testkit.ProviderCfg("P", model.WireAPIOpenAIResponses, "", testkit.ModelCfg("m"), testkit.ModelCfg("m")),
		}},
		{Version: 1, Providers: map[string]model.ProviderConfig{
			"p": testkit.ProviderCfg("P", model.WireAPIOpenAIResponses, "", testkit.ModelCfg("m", func(m *model.ModelConfig) { m.ContextWindow = -1 })),
		}},
		{Version: 1, Providers: map[string]model.ProviderConfig{
			"p": testkit.ProviderCfg("P", model.WireAPIOpenAIResponses, "", testkit.ModelCfg("m", func(m *model.ModelConfig) {
				m.Pricing = &model.Pricing{Source: model.PricingSourceConfigured, OutputPer1M: testkit.Ptr(-1.0)}
			})),
		}},
	}
	for i, bad := range invalidConfigs {
		if err := reg.SaveConfig(bad); !errors.Is(err, model.ErrInvalidModelConfig) {
			t.Fatalf("invalidConfigs[%d] err = %v, want ErrInvalidModelConfig", i, err)
		}
	}
}
