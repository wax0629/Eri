//go:build eval_agent

package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

const (
	envWireAPI = "ERI_EVAL_WIRE_API"
	envBaseURL = "ERI_EVAL_BASE_URL"
	//nolint:gosec // Environment variable name, not a credential literal.
	envAPIKey   = "ERI_EVAL_API_KEY"
	envModel    = "ERI_EVAL_MODEL"
	envThinking = "ERI_EVAL_THINKING"
)

var (
	envPlaceholderRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
	thinkingOrder    = []string{"off", "low", "medium", "high", "xhigh", "max", "ultra"}
)

func isValidThinkingLevel(lvl string) bool {
	return slices.Contains(thinkingOrder, strings.ToLower(strings.TrimSpace(lvl)))
}

func thinkingRank(lvl string) int {
	if idx := slices.Index(thinkingOrder, lvl); idx >= 0 {
		return idx
	}
	return 0
}

type trackKey struct {
	ModelID       string `json:"model_id"`
	WireAPI       string `json:"wire_api"`
	ThinkingLevel string `json:"thinking_level"`
}

func normalizeTrack(modelID, wireAPI, thinking string) trackKey {
	return trackKey{
		ModelID:       strings.TrimSpace(modelID),
		WireAPI:       cmp.Or(strings.ToLower(strings.TrimSpace(wireAPI)), "openai-completions"),
		ThinkingLevel: cmp.Or(strings.ToLower(strings.TrimSpace(thinking)), "off"),
	}
}

func (k trackKey) String() string { return k.ModelID + "|" + k.WireAPI + "|" + k.ThinkingLevel }

type resolvedConfig struct {
	Source, ModelRef     string
	Track                trackKey
	HasPricing           bool
	ModelsJSON, AuthJSON []byte
	Secrets, PassEnv     []string
}

type modelEntryDoc struct {
	ID               string             `json:"id"`
	WireAPI          string             `json:"wire_api"`
	Reasoning        *bool              `json:"reasoning"`
	DefaultThinking  string             `json:"default_thinking"`
	ThinkingLevelMap map[string]*string `json:"thinking_level_map"`
	Pricing          *struct {
		Source             string   `json:"source"`
		InputUncachedPer1M *float64 `json:"input_uncached_per_1m"`
		OutputPer1M        *float64 `json:"output_per_1m"`
	} `json:"pricing"`
}

type providerEntryDoc struct {
	WireAPI string            `json:"wire_api"`
	Models  []json.RawMessage `json:"models"`
}

type modelsDoc struct {
	Version   int                        `json:"version"`
	Favorites []string                   `json:"favorites"`
	Providers map[string]json.RawMessage `json:"providers"`
}

type parsedModelMatch struct {
	ProviderID  string
	ModelRef    string
	WireAPI     string
	Entry       modelEntryDoc
	RawProvider json.RawMessage
	RawModel    json.RawMessage
	HasPricing  bool
}

func resolveEvalConfig(repoRoot, cliModel, cliThinking string, lookup func(string) (string, bool)) (*resolvedConfig, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	dotEnv := loadDotEnv(filepath.Join(repoRoot, ".env.eval"))
	get := func(k string) string {
		if v, ok := lookup(k); ok {
			return strings.TrimSpace(v)
		}
		return strings.TrimSpace(dotEnv[k])
	}
	wireAPI, baseURL, apiKey, envMod := get(envWireAPI), get(envBaseURL), get(envAPIKey), get(envModel)
	explicitThinking := strings.ToLower(cmp.Or(strings.TrimSpace(cliThinking), get(envThinking)))
	if explicitThinking != "" && !isValidThinkingLevel(explicitThinking) {
		return nil, fmt.Errorf("invalid thinking level %q (allowed: %s)", explicitThinking, strings.Join(thinkingOrder, "|"))
	}
	if apiKey != "" || baseURL != "" || envMod != "" || wireAPI != "" {
		return buildEnvConfig(cmp.Or(strings.TrimSpace(cliModel), envMod), wireAPI, baseURL, apiKey, explicitThinking, lookup)
	}
	return buildDevHomeConfig(repoRoot, strings.TrimSpace(cliModel), explicitThinking, lookup)
}

func buildEnvConfig(modelID, wireAPI, baseURL, apiKey, thinking string, lookup func(string) (string, bool)) (*resolvedConfig, error) {
	if modelID == "" || apiKey == "" {
		return nil, errors.New("eval config: both model (--model or ERI_EVAL_MODEL) and ERI_EVAL_API_KEY are required")
	}
	if thinking != "" && !isValidThinkingLevel(thinking) {
		return nil, fmt.Errorf("invalid thinking level %q", thinking)
	}
	track := normalizeTrack(modelID, wireAPI, thinking)
	mEntry := map[string]any{
		"id": track.ModelID, "display_name": track.ModelID,
		"context_window": 128000, "max_output": 8192,
		"supports_tools": true, "inputs": []string{"text"},
		"default_thinking": track.ThinkingLevel,
	}
	if track.ThinkingLevel != "off" {
		mEntry["reasoning"] = true
		mEntry["thinking_level_map"] = buildAllLevelsThinkingMap()
	}
	prov := map[string]any{"name": "EvalEnv", "wire_api": track.WireAPI, "models": []any{mEntry}}
	if baseURL != "" {
		prov["base_url"] = baseURL
	}
	cred := map[string]any{"type": "bearer", "token": apiKey}
	if track.WireAPI == "anthropic-messages" || track.WireAPI == "google-gemini" {
		cred = map[string]any{"type": "api_key", "key": apiKey}
	}
	mRaw, mErr := json.MarshalIndent(map[string]any{"version": 1, "favorites": []string{"eval/" + track.ModelID}, "providers": map[string]any{"eval": prov}}, "", "  ")
	aRaw, aErr := json.MarshalIndent(map[string]any{"version": 1, "providers": map[string]any{"eval": cred}}, "", "  ")
	if err := errors.Join(mErr, aErr); err != nil {
		return nil, err
	}
	return &resolvedConfig{
		Source: "env", ModelRef: "eval/" + track.ModelID, Track: track,
		ModelsJSON: mRaw, AuthJSON: aRaw, Secrets: []string{apiKey}, PassEnv: collectProxyEnv(lookup),
	}, nil
}

func buildAllLevelsThinkingMap() map[string]string {
	m := make(map[string]string, len(thinkingOrder))
	for _, lvl := range thinkingOrder {
		m[lvl] = lvl
	}
	return m
}

func buildDevHomeConfig(repoRoot, cliModel, explicitThinking string, lookup func(string) (string, bool)) (*resolvedConfig, error) {
	devHome, err := findDevHome(repoRoot)
	if err != nil {
		return nil, err
	}
	//nolint:gosec // Read-only copy from repository-local .runtime/dev configuration.
	mRaw, mErr := os.ReadFile(filepath.Join(devHome, "models.json"))
	//nolint:gosec // Read-only copy from repository-local .runtime/dev credentials.
	aRaw, aErr := os.ReadFile(filepath.Join(devHome, "auth.json"))
	if err := errors.Join(mErr, aErr); err != nil {
		return nil, err
	}
	var doc modelsDoc
	if err := json.Unmarshal(mRaw, &doc); err != nil {
		return nil, fmt.Errorf("parse models.json: %w", err)
	}
	matched, err := pickModel(doc, cliModel)
	if err != nil {
		return nil, err
	}
	effectiveThinking := clampModelThinking(matched.Entry, explicitThinking)
	if explicitThinking != "" && effectiveThinking != explicitThinking {
		return nil, fmt.Errorf("requested thinking=%q is unsupported by model %q (host clamps to %q); adjust --thinking or model thinking_level_map", explicitThinking, matched.ModelRef, effectiveThinking)
	}
	scopedModels, err := buildScopedModelsJSON(matched)
	if err != nil {
		return nil, err
	}
	scopedAuth, secrets, err := buildScopedAuthJSON(aRaw, matched.ProviderID, lookup)
	if err != nil {
		return nil, err
	}
	return &resolvedConfig{
		Source:     "dev-home",
		ModelRef:   matched.ModelRef,
		HasPricing: matched.HasPricing,
		Track:      normalizeTrack(matched.Entry.ID, matched.WireAPI, effectiveThinking),
		ModelsJSON: scopedModels,
		AuthJSON:   scopedAuth,
		Secrets:    secrets,
		PassEnv:    collectProxyEnv(lookup),
	}, nil
}

func clampModelThinking(m modelEntryDoc, desired string) string {
	reasoning := m.Reasoning != nil && *m.Reasoning
	if !reasoning {
		return "off"
	}
	d := strings.ToLower(strings.TrimSpace(desired))
	if !isValidThinkingLevel(d) {
		def := strings.ToLower(strings.TrimSpace(m.DefaultThinking))
		if isValidThinkingLevel(def) {
			d = def
		} else {
			return "off"
		}
	}
	if d == "off" {
		return "off"
	}
	for rank := thinkingRank(d); rank >= 1; rank-- {
		lvl := thinkingOrder[rank]
		if mapped, ok := m.ThinkingLevelMap[lvl]; ok && mapped != nil && strings.TrimSpace(*mapped) != "" {
			return lvl
		}
	}
	return "off"
}

func buildScopedModelsJSON(m parsedModelMatch) ([]byte, error) {
	var provObj map[string]any
	if err := json.Unmarshal(m.RawProvider, &provObj); err != nil {
		return nil, fmt.Errorf("decode provider %q: %w", m.ProviderID, err)
	}
	provObj["models"] = []json.RawMessage{m.RawModel}
	return json.MarshalIndent(map[string]any{
		"version":   1,
		"favorites": []string{m.ModelRef},
		"providers": map[string]any{m.ProviderID: provObj},
	}, "", "  ")
}

// buildScopedAuthJSON isolates credentials to the selected provider and resolves ${ENV_VAR}
// placeholders into the temporary 0600 auth.json so auth env vars are never exposed to eri serve or bash.
func buildScopedAuthJSON(authRaw []byte, providerID string, lookup func(string) (string, bool)) ([]byte, []string, error) {
	var doc struct {
		Version   int                        `json:"version"`
		Providers map[string]json.RawMessage `json:"providers"`
	}
	if err := json.Unmarshal(authRaw, &doc); err != nil {
		return nil, nil, fmt.Errorf("parse auth.json: %w", err)
	}
	rawCred, ok := doc.Providers[providerID]
	if !ok {
		return nil, nil, fmt.Errorf("auth credential not found for selected provider %q", providerID)
	}
	var credObj map[string]any
	if err := json.Unmarshal(rawCred, &credObj); err != nil {
		return nil, nil, fmt.Errorf("decode auth credential for %q: %w", providerID, err)
	}
	var secrets []string
	addSecret := func(s string) {
		if s != "" && !slices.Contains(secrets, s) {
			secrets = append(secrets, s)
		}
	}
	for _, field := range []string{"key", "token"} {
		raw, isStr := credObj[field].(string)
		if !isStr || raw == "" {
			continue
		}
		var expandErr error
		expanded := envPlaceholderRe.ReplaceAllStringFunc(raw, func(match string) string {
			sub := envPlaceholderRe.FindStringSubmatch(match)
			val, found := lookup(sub[1])
			if !found || strings.TrimSpace(val) == "" {
				expandErr = fmt.Errorf("auth credential for %q references unset env %s", providerID, sub[1])
				return match
			}
			addSecret(val)
			return val
		})
		if expandErr != nil {
			return nil, nil, expandErr
		}
		credObj[field] = expanded
		addSecret(expanded)
	}
	out, err := json.MarshalIndent(map[string]any{
		"version":   1,
		"providers": map[string]any{providerID: credObj},
	}, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return out, secrets, nil
}

func pickModel(doc modelsDoc, req string) (parsedModelMatch, error) {
	type providerParsed struct {
		id     string
		raw    json.RawMessage
		parsed providerEntryDoc
		models []modelEntryDoc
	}
	pIDs := make([]string, 0, len(doc.Providers))
	for pid := range doc.Providers {
		pIDs = append(pIDs, pid)
	}
	slices.Sort(pIDs)
	provs := make([]providerParsed, 0, len(pIDs))
	for _, pid := range pIDs {
		var p providerEntryDoc
		if err := json.Unmarshal(doc.Providers[pid], &p); err != nil {
			return parsedModelMatch{}, fmt.Errorf("parse provider %q: %w", pid, err)
		}
		ms := make([]modelEntryDoc, len(p.Models))
		for i, rm := range p.Models {
			if err := json.Unmarshal(rm, &ms[i]); err != nil {
				return parsedModelMatch{}, fmt.Errorf("parse provider %q model[%d]: %w", pid, i, err)
			}
		}
		provs = append(provs, providerParsed{id: pid, raw: doc.Providers[pid], parsed: p, models: ms})
	}
	makeMatch := func(pp providerParsed, idx int) parsedModelMatch {
		m := pp.models[idx]
		hp := m.Pricing != nil && (m.Pricing.Source == "configured" || m.Pricing.Source == "estimated") && m.Pricing.InputUncachedPer1M != nil && m.Pricing.OutputPer1M != nil
		return parsedModelMatch{
			ProviderID:  pp.id,
			ModelRef:    pp.id + "/" + m.ID,
			WireAPI:     cmp.Or(m.WireAPI, pp.parsed.WireAPI),
			Entry:       m,
			RawProvider: pp.raw,
			RawModel:    pp.parsed.Models[idx],
			HasPricing:  hp,
		}
	}
	// Mirrors pkg/core/model.ModelRegistry.Resolve: try "<provider>/<model>" first, then full-ID fallback.
	resolve := func(q string) (parsedModelMatch, error) {
		q = strings.TrimSpace(q)
		if pWant, mWant, hasSlash := strings.Cut(q, "/"); hasSlash {
			for _, pp := range provs {
				if pp.id != pWant {
					continue
				}
				for i, m := range pp.models {
					if m.ID == mWant {
						return makeMatch(pp, i), nil
					}
				}
			}
		}
		var matches []parsedModelMatch
		for _, pp := range provs {
			for i, m := range pp.models {
				if m.ID == q {
					matches = append(matches, makeMatch(pp, i))
				}
			}
		}
		switch len(matches) {
		case 1:
			return matches[0], nil
		case 0:
			return parsedModelMatch{}, fmt.Errorf("model %q not found", q)
		default:
			return parsedModelMatch{}, fmt.Errorf("model %q is ambiguous", q)
		}
	}
	if req != "" {
		return resolve(req)
	}
	for _, fav := range doc.Favorites {
		if m, err := resolve(fav); err == nil {
			return m, nil
		}
	}
	for _, pp := range provs {
		if len(pp.models) > 0 {
			return makeMatch(pp, 0), nil
		}
	}
	return parsedModelMatch{}, errors.New("no models configured in models.json")
}

func (c *resolvedConfig) materializeHome(homeDir string) error {
	authPath := filepath.Join(homeDir, "auth.json")
	if err := errors.Join(
		os.MkdirAll(homeDir, 0o700),
		os.WriteFile(filepath.Join(homeDir, "models.json"), c.ModelsJSON, 0o600),
		os.WriteFile(authPath, c.AuthJSON, 0o600),
	); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		return os.Chmod(authPath, 0o600)
	}
	return nil
}

func findDevHome(repoRoot string) (string, error) {
	cands := []string{filepath.Join(repoRoot, ".runtime", "dev")}
	cmd := exec.Command("git", "rev-parse", "--git-common-dir")
	cmd.Dir = repoRoot
	if out, err := cmd.Output(); err == nil {
		common := strings.TrimSpace(string(out))
		if !filepath.IsAbs(common) {
			common = filepath.Join(repoRoot, common)
		}
		if mainRoot := filepath.Dir(filepath.Clean(common)); mainRoot != filepath.Clean(repoRoot) {
			cands = append(cands, filepath.Join(mainRoot, ".runtime", "dev"))
		}
	}
	for _, dir := range cands {
		if _, err := os.Stat(filepath.Join(dir, "models.json")); err == nil {
			return dir, nil
		}
	}
	return "", fmt.Errorf("no ERI_EVAL_* env set and no .runtime/dev/models.json found (checked %v)", cands)
}

func loadDotEnv(path string) map[string]string {
	out := map[string]string{}
	//nolint:gosec // Loading explicit local .env.eval configuration when present.
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }()
	for sc := bufio.NewScanner(f); sc.Scan(); {
		if line := strings.TrimSpace(sc.Text()); line != "" && !strings.HasPrefix(line, "#") {
			if k, v, ok := strings.Cut(strings.TrimSpace(strings.TrimPrefix(line, "export ")), "="); ok && strings.TrimSpace(k) != "" {
				out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
			}
		}
	}
	return out
}

func collectProxyEnv(lookup func(string) (string, bool)) []string {
	var out []string
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy"} {
		if v, ok := lookup(k); ok && strings.TrimSpace(v) != "" {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func redactSecrets(text string, secrets []string) string {
	sorted := make([]string, 0, len(secrets))
	for _, s := range secrets {
		if s != "" {
			sorted = append(sorted, s)
		}
	}
	slices.SortFunc(sorted, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, s := range sorted {
		text = strings.ReplaceAll(text, s, "[REDACTED]")
	}
	return text
}

func redactAndTrim(text string, secrets []string, maxLen int) string {
	return trimLine(redactSecrets(text, secrets), maxLen)
}
