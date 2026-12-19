package model_test

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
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
					m.Reasoning = testkit.Ptr(true)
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

	beforeInfo, err := os.Stat(modelsPath)
	if err != nil {
		t.Fatalf("os.Stat(before) error: %v", err)
	}
	if err := reg.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig error: %v", err)
	}
	afterInfo, err := os.Stat(modelsPath)
	if err != nil {
		t.Fatalf("os.Stat(after) error: %v", err)
	}
	if runtime.GOOS != "windows" && os.SameFile(beforeInfo, afterInfo) {
		t.Fatal("SaveConfig overwrote models.json in place instead of atomically replacing the file")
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

	// Failed Reload on corrupted JSON or top-level null preserves valid in-memory registry.
	for _, raw := range []string{"{bad-json", "null", "  null\n"} {
		if err := os.WriteFile(modelsPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := reg.Reload(); err == nil {
			t.Fatalf("Reload() on %q succeeded, want error", raw)
		}
		if _, ok := reg.Model("anthropic", "claude-sonnet-4-5"); !ok {
			t.Fatalf("in-memory model lost after failed Reload(%q)", raw)
		}
	}

	// A valid empty JSON object clears models cleanly on Reload.
	emptyRegPath := filepath.Join(dir, "empty-reload-models.json")
	emptyReg, err := model.OpenModelRegistry(emptyRegPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := emptyReg.UpsertProvider("p", testkit.ProviderCfg("P", model.WireAPIOpenAIResponses, "", testkit.ModelCfg("m"))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emptyRegPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := emptyReg.Reload(); err != nil {
		t.Fatalf("Reload() on valid empty JSON object failed: %v", err)
	}
	if got := emptyReg.Models(); len(got) != 0 {
		t.Fatalf("Models() after empty object Reload = %#v, want empty", got)
	}

	// UpsertModel, DeleteModel, and DeleteProvider cascade favorite cleanup by resolved target (including bare/trimmed favorites).
	if err := reg.UpsertModel("anthropic", testkit.ModelCfg("claude-haiku-4-5")); err != nil {
		t.Fatalf("UpsertModel error: %v", err)
	}
	if err := reg.SetFavorites([]string{"anthropic/claude-sonnet-4-5", " claude-sonnet-4-5 ", " claude-haiku-4-5 "}); err != nil {
		t.Fatalf("SetFavorites error: %v", err)
	}
	if err := reg.DeleteModel("anthropic", "claude-sonnet-4-5"); err != nil {
		t.Fatalf("DeleteModel error: %v", err)
	}
	if got := reg.Config().Favorites; !reflect.DeepEqual(got, []string{" claude-haiku-4-5 "}) {
		t.Fatalf("Favorites after deleting claude-sonnet-4-5 = %#v, want only claude-haiku-4-5", got)
	}
	// Re-adding deleted model must not resurrect removed bare favorite.
	if err := reg.UpsertModel("anthropic", testkit.ModelCfg("claude-sonnet-4-5")); err != nil {
		t.Fatalf("re-add UpsertModel error: %v", err)
	}
	groupedAfterReadd := reg.GroupedModels()
	if len(groupedAfterReadd.Favorites) != 1 || groupedAfterReadd.Favorites[0].Ref != "anthropic/claude-haiku-4-5" {
		t.Fatalf("deleted favorite resurrected after re-add: %#v", groupedAfterReadd.Favorites)
	}
	if err := reg.DeleteProvider("anthropic"); err != nil {
		t.Fatalf("DeleteProvider error: %v", err)
	}
	if got := reg.Config().Favorites; len(got) != 0 {
		t.Fatalf("Favorites after DeleteProvider = %#v, want empty", got)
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

	// Resolve supports canonical ref, OpenRouter slashed model ID (both qualified and unqualified even when "anthropic" provider exists),
	// unique bare ID, and detects ambiguity.
	orSpec, err := reg.Resolve("openrouter/anthropic/claude-sonnet-4")
	if err != nil || orSpec.Provider != "openrouter" || orSpec.Model != "anthropic/claude-sonnet-4" {
		t.Fatalf("Resolve(openrouter slashed) = (%#v, %v)", orSpec, err)
	}
	unqualifiedSlashed, err := reg.Resolve("anthropic/claude-sonnet-4")
	if err != nil || unqualifiedSlashed.Provider != "openrouter" || unqualifiedSlashed.Model != "anthropic/claude-sonnet-4" {
		t.Fatalf("Resolve(unqualified slashed model ID) = (%#v, %v), want openrouter/anthropic/claude-sonnet-4", unqualifiedSlashed, err)
	}
	bareSpec, err := reg.Resolve("claude-haiku-4-5")
	if err != nil || bareSpec.Provider != "anthropic" {
		t.Fatalf("Resolve(unique bare) = (%#v, %v)", bareSpec, err)
	}
	if _, err := reg.Resolve("gpt-5"); !errors.Is(err, model.ErrAmbiguousModel) {
		t.Fatalf("Resolve(ambiguous gpt-5) err = %v, want ErrAmbiguousModel", err)
	}

	// Deleting "anthropic" must not drop a favorite that actually resolves to openrouter's "anthropic/claude-sonnet-4".
	if err := reg.SetFavorites([]string{"anthropic/claude-sonnet-4", "anthropic/claude-haiku-4-5"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.DeleteProvider("anthropic"); err != nil {
		t.Fatal(err)
	}
	if got := reg.Config().Favorites; !reflect.DeepEqual(got, []string{"anthropic/claude-sonnet-4"}) {
		t.Fatalf("Favorites after deleting anthropic = %#v, want [anthropic/claude-sonnet-4]", got)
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
			m.Reasoning = testkit.Ptr(true)
			m.ThinkingMapSource = model.ThinkingMapSourceAuto
		}),
		testkit.ModelCfg("claude-opus-4-6", func(m *model.ModelConfig) {
			m.Reasoning = testkit.Ptr(true)
			m.ThinkingMapSource = model.ThinkingMapSourceAuto
		}),
		model.ModelConfig{
			ID:            "custom-manual-model",
			SupportsTools: testkit.Ptr(false),
			Reasoning:     testkit.Ptr(true),
		},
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

	// Re-run auto-inference & merge for all models, including a manual model whose upstream metadata
	// reports supports_tools:true and reasoning:false.
	inferredSonnet := model.InferModelConfig(model.WireAPIAnthropicMessages, model.MetadataHint{ID: "claude-sonnet-4-5"})
	inferredOpus := model.InferModelConfig(model.WireAPIAnthropicMessages, model.MetadataHint{ID: "claude-opus-4-6"})
	inferredManual := model.InferModelConfig(model.WireAPIAnthropicMessages, model.MetadataHint{
		ID:            "custom-manual-model",
		SupportsTools: testkit.Ptr(true),
		HasReasoning:  testkit.Ptr(false),
	})
	if err := reg.MergeDiscoveredModels("anthropic", []model.ModelConfig{inferredSonnet, inferredOpus, inferredManual}); err != nil {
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

	// Verify explicit manual supports_tools:false and reasoning:true survive merge AND disk reload.
	reloadedReg, err := model.OpenModelRegistry(reg.Path())
	if err != nil {
		t.Fatalf("OpenModelRegistry reload error: %v", err)
	}
	manualSpec, ok := reloadedReg.Model("anthropic", "custom-manual-model")
	if !ok {
		t.Fatal("custom-manual-model missing after reload")
	}
	if manualSpec.SupportsTools {
		t.Fatalf("manual supports_tools:false was overwritten to true after merge+reload: %#v", manualSpec)
	}
	if !manualSpec.Reasoning {
		t.Fatalf("manual reasoning:true was overwritten to false after merge+reload: %#v", manualSpec)
	}
	if manualClamped := model.ClampThinkingLevel(manualSpec, model.ThinkingLevelHigh); manualClamped != model.ThinkingLevelHigh {
		t.Fatalf("ClampThinkingLevel on manual reasoning:true model = %q, want high", manualClamped)
	}
	// A second discovery merge must continue preserving those manual settings.
	if err := reloadedReg.MergeDiscoveredModels("anthropic", []model.ModelConfig{inferredManual}); err != nil {
		t.Fatalf("second MergeDiscoveredModels error: %v", err)
	}
	manualSpec2, ok := reloadedReg.Model("anthropic", "custom-manual-model")
	if !ok || manualSpec2.SupportsTools || !manualSpec2.Reasoning {
		t.Fatalf("manual overrides lost on second merge: %#v, ok=%v", manualSpec2, ok)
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
			m.Reasoning = testkit.Ptr(true)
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
		{id: "custom-model", wireAPI: model.WireAPIGoogleGemini, wantReasoning: false, wantMinCtx: model.DefaultContextWindow},
	}
	for _, tc := range inferCases {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			got := model.InferModelConfig(tc.wireAPI, model.MetadataHint{ID: tc.id})
			gotReasoning := got.Reasoning != nil && *got.Reasoning
			if gotReasoning != tc.wantReasoning || got.ContextWindow < tc.wantMinCtx ||
				got.ThinkingMapSource != model.ThinkingMapSourceAuto {
				t.Fatalf("InferModelConfig(%q) = %#v", tc.id, got)
			}
		})
	}

	// Gemini 4 Neon / Hydrogen infer xhigh (default high); Carbon / Argon cap at high (default medium).
	neon := model.InferModelConfig(model.WireAPIGoogleGemini, model.MetadataHint{ID: "gemini-4-neon"})
	if neon.DefaultThinking != model.ThinkingLevelHigh ||
		neon.ThinkingLevelMap[model.ThinkingLevelXHigh] == nil ||
		*neon.ThinkingLevelMap[model.ThinkingLevelXHigh] != "xhigh" ||
		neon.ThinkingLevelMap[model.ThinkingLevelOff] != nil {
		t.Fatalf("InferModelConfig(gemini-4-neon) = %#v", neon)
	}
	carbon := model.InferModelConfig(model.WireAPIGoogleGemini, model.MetadataHint{ID: "gemini-4-carbon"})
	if carbon.DefaultThinking != model.ThinkingLevelMedium ||
		carbon.ThinkingLevelMap[model.ThinkingLevelHigh] == nil ||
		carbon.ThinkingLevelMap[model.ThinkingLevelXHigh] != nil ||
		carbon.ThinkingLevelMap[model.ThinkingLevelOff] != nil {
		t.Fatalf("InferModelConfig(gemini-4-carbon) = %#v", carbon)
	}

	// Verify unknown models default to exactly 272K while explicit small/large windows take precedence.
	if model.DefaultContextWindow != 272000 {
		t.Fatalf("DefaultContextWindow = %d, want 272000", model.DefaultContextWindow)
	}
	unknown := model.InferModelConfig(model.WireAPIOpenAIResponses, model.MetadataHint{ID: "acme-unknown-v1"})
	if unknown.ContextWindow != model.DefaultContextWindow {
		t.Fatalf("unknown model default context_window = %d, want %d", unknown.ContextWindow, model.DefaultContextWindow)
	}
	explicitSmall := model.InferModelConfig(model.WireAPIOpenAIResponses, model.MetadataHint{ID: "acme-unknown-v1", ContextWindow: 32000})
	if explicitSmall.ContextWindow != 32000 {
		t.Fatalf("explicit small context_window = %d, want 32000", explicitSmall.ContextWindow)
	}
	explicitLarge := model.InferModelConfig(model.WireAPIOpenAIResponses, model.MetadataHint{ID: "acme-unknown-v1", ContextWindow: 1000000})
	if explicitLarge.ContextWindow != 1000000 {
		t.Fatalf("explicit large context_window = %d, want 1000000", explicitLarge.ContextWindow)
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
			"p": testkit.ProviderCfg("P", model.WireAPIOpenAIResponses, "", testkit.ModelCfg("demo ")),
		}},
		{Version: 1, Providers: map[string]model.ProviderConfig{
			"p": testkit.ProviderCfg("P", model.WireAPIOpenAIResponses, "", testkit.ModelCfg(" demo")),
		}},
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
		{Version: 1, Providers: map[string]model.ProviderConfig{
			"p": testkit.ProviderCfg("P", model.WireAPIOpenAIResponses, "", testkit.ModelCfg("m", func(m *model.ModelConfig) {
				m.Pricing = &model.Pricing{Source: model.PricingSourceConfigured, InputUncachedPer1M: testkit.Ptr(math.NaN())}
			})),
		}},
		{Version: 1, Providers: map[string]model.ProviderConfig{
			"p": testkit.ProviderCfg("P", model.WireAPIOpenAIResponses, "", testkit.ModelCfg("m", func(m *model.ModelConfig) {
				m.Pricing = &model.Pricing{Source: model.PricingSourceConfigured, OutputPer1M: testkit.Ptr(math.Inf(1))}
			})),
		}},
		{Version: 1, Providers: map[string]model.ProviderConfig{
			"p": testkit.ProviderCfg("P", model.WireAPIOpenAIResponses, "", testkit.ModelCfg("m", func(m *model.ModelConfig) {
				m.Pricing = &model.Pricing{Source: model.PricingSourceConfigured, CacheReadPer1M: testkit.Ptr(math.Inf(-1))}
			})),
		}},
	}
	for i, bad := range invalidConfigs {
		if err := reg.SaveConfig(bad); !errors.Is(err, model.ErrInvalidModelConfig) {
			t.Fatalf("invalidConfigs[%d] err = %v, want ErrInvalidModelConfig", i, err)
		}
	}

	// BaseURL with userinfo credentials must be rejected without echoing the credentials in the error.
	const secretUser = "relayuser"
	const secretPass = "super-secret-userinfo-pw"
	userInfoErr := reg.UpsertProvider("leaky", model.ProviderConfig{
		WireAPI: model.WireAPIOpenAIResponses,
		BaseURL: "https://" + secretUser + ":" + secretPass + "@relay.example.com/v1",
	})
	if !errors.Is(userInfoErr, model.ErrInvalidModelConfig) {
		t.Fatalf("UpsertProvider(userinfo base_url) err = %v, want ErrInvalidModelConfig", userInfoErr)
	}
	if strings.Contains(userInfoErr.Error(), secretPass) || strings.Contains(userInfoErr.Error(), secretUser) {
		t.Fatalf("UpsertProvider(userinfo base_url) error echoed credentials: %v", userInfoErr)
	}

	// Finite zero pricing rates remain valid.
	if err := reg.UpsertProvider("free", testkit.ProviderCfg("Free", model.WireAPIOpenAIResponses, "https://free.example.com/v1",
		testkit.ModelCfg("free-model", func(m *model.ModelConfig) {
			m.Pricing = &model.Pricing{
				Source:             model.PricingSourceConfigured,
				InputUncachedPer1M: testkit.Ptr(0.0),
				OutputPer1M:        testkit.Ptr(0.0),
			}
		}),
	)); err != nil {
		t.Fatalf("UpsertProvider with finite zero pricing failed: %v", err)
	}
}

func TestModelRegistry_Default272KContextWindowAcrossResolutionPaths(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), "models.json")
	reg, err := model.OpenModelRegistry(cfgPath)
	if err != nil {
		t.Fatalf("OpenModelRegistry: %v", err)
	}

	// Register an unknown model omitting context_window alongside explicit small & large models.
	if err := reg.UpsertProvider("acme", model.ProviderConfig{
		Name:    "Acme",
		WireAPI: model.WireAPIOpenAIResponses,
		BaseURL: "https://acme.example.com/v1",
		Models: []model.ModelConfig{
			{ID: "acme-omitted-window"},
			{ID: "acme-small-32k", ContextWindow: 32000},
			{ID: "acme-large-1m", ContextWindow: 1000000},
		},
	}); err != nil {
		t.Fatalf("UpsertProvider: %v", err)
	}

	// Reopen from disk to verify config-load resolution path also fills DefaultContextWindow (272000).
	reopened, err := model.OpenModelRegistry(cfgPath)
	if err != nil {
		t.Fatalf("reopen OpenModelRegistry: %v", err)
	}

	resolvedOmitted, err := reopened.Resolve("acme/acme-omitted-window")
	if err != nil {
		t.Fatalf("Resolve(omitted): %v", err)
	}
	if resolvedOmitted.ContextWindow != model.DefaultContextWindow {
		t.Fatalf("Resolve(omitted).ContextWindow = %d, want %d", resolvedOmitted.ContextWindow, model.DefaultContextWindow)
	}

	modelLookup, ok := reopened.Model("acme", "acme-omitted-window")
	if !ok || modelLookup.ContextWindow != model.DefaultContextWindow {
		t.Fatalf("Model(omitted) = (%+v, %v), want ContextWindow=%d", modelLookup, ok, model.DefaultContextWindow)
	}

	smallSpec, err := reopened.Resolve("acme/acme-small-32k")
	if err != nil || smallSpec.ContextWindow != 32000 {
		t.Fatalf("Resolve(small) = (%+v, %v), want ContextWindow=32000", smallSpec, err)
	}
	largeSpec, err := reopened.Resolve("acme/acme-large-1m")
	if err != nil || largeSpec.ContextWindow != 1000000 {
		t.Fatalf("Resolve(large) = (%+v, %v), want ContextWindow=1000000", largeSpec, err)
	}

	// GroupedModels & Models listings must also surface 272K for omitted window entries.
	grouped := reopened.GroupedModels()
	if len(grouped.Providers) != 1 || len(grouped.Providers[0].Models) != 3 {
		t.Fatalf("GroupedModels = %+v", grouped)
	}
	if grouped.Providers[0].Models[0].Spec.ContextWindow != model.DefaultContextWindow {
		t.Fatalf("GroupedModels omitted ContextWindow = %d, want %d", grouped.Providers[0].Models[0].Spec.ContextWindow, model.DefaultContextWindow)
	}
}
