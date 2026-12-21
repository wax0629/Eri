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

var envPlaceholderRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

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

type modelsDoc struct {
	Favorites []string `json:"favorites"`
	Providers map[string]struct {
		WireAPI string `json:"wire_api"`
		Models  []struct {
			ID              string `json:"id"`
			WireAPI         string `json:"wire_api"`
			DefaultThinking string `json:"default_thinking"`
			Pricing         *struct {
				Source             string   `json:"source"`
				InputUncachedPer1M *float64 `json:"input_uncached_per_1m"`
				OutputPer1M        *float64 `json:"output_per_1m"`
			} `json:"pricing"`
		} `json:"models"`
	} `json:"providers"`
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
	thinking := cmp.Or(strings.TrimSpace(cliThinking), get(envThinking))
	if apiKey != "" || baseURL != "" || envMod != "" || wireAPI != "" {
		return buildEnvConfig(cmp.Or(strings.TrimSpace(cliModel), envMod), wireAPI, baseURL, apiKey, thinking, lookup)
	}
	return buildDevHomeConfig(repoRoot, strings.TrimSpace(cliModel), thinking, lookup)
}

func buildEnvConfig(modelID, wireAPI, baseURL, apiKey, thinking string, lookup func(string) (string, bool)) (*resolvedConfig, error) {
	if modelID == "" || apiKey == "" {
		return nil, errors.New("eval config: both model (--model or ERI_EVAL_MODEL) and ERI_EVAL_API_KEY are required")
	}
	track := normalizeTrack(modelID, wireAPI, thinking)
	mEntry := map[string]any{"id": track.ModelID, "display_name": track.ModelID, "context_window": 128000, "max_output": 8192, "supports_tools": true, "inputs": []string{"text"}}
	if track.ThinkingLevel != "off" {
		mEntry["default_thinking"] = track.ThinkingLevel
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
	return &resolvedConfig{Source: "env", ModelRef: "eval/" + track.ModelID, Track: track, ModelsJSON: mRaw, AuthJSON: aRaw, Secrets: []string{apiKey}, PassEnv: collectProxyEnv(lookup)}, nil
}

func buildDevHomeConfig(repoRoot, cliModel, cliThinking string, lookup func(string) (string, bool)) (*resolvedConfig, error) {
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
	ref, id, wire, defThink, hasPrice, err := pickModel(doc, cliModel)
	if err != nil {
		return nil, err
	}
	secrets, envPass := extractAuthSecretsAndEnv(aRaw, lookup)
	return &resolvedConfig{
		Source: "dev-home", ModelRef: ref, HasPricing: hasPrice,
		Track:      normalizeTrack(id, wire, cmp.Or(cliThinking, defThink)),
		ModelsJSON: mRaw, AuthJSON: aRaw, Secrets: secrets, PassEnv: append(envPass, collectProxyEnv(lookup)...),
	}, nil
}

func pickModel(doc modelsDoc, req string) (ref, id, wire, defThink string, hasPrice bool, err error) {
	resolve := func(q string) (r, mid, w, dt string, hp bool, rErr error) {
		pWant, mWant, hasSlash := strings.Cut(q, "/")
		hits := 0
		for pID, prov := range doc.Providers {
			if hasSlash && pID != pWant {
				continue
			}
			for _, m := range prov.Models {
				if (hasSlash && m.ID == mWant) || (!hasSlash && m.ID == q) {
					hits++
					r, mid, w, dt = pID+"/"+m.ID, m.ID, cmp.Or(m.WireAPI, prov.WireAPI), m.DefaultThinking
					hp = m.Pricing != nil && (m.Pricing.Source == "configured" || m.Pricing.Source == "estimated") && m.Pricing.InputUncachedPer1M != nil && m.Pricing.OutputPer1M != nil
				}
			}
		}
		if hits == 1 {
			return r, mid, w, dt, hp, nil
		}
		if hits > 1 {
			return "", "", "", "", false, fmt.Errorf("model %q is ambiguous", q)
		}
		return "", "", "", "", false, fmt.Errorf("model %q not found", q)
	}
	if req != "" {
		return resolve(req)
	}
	for _, fav := range doc.Favorites {
		if r, mid, w, dt, hp, rErr := resolve(fav); rErr == nil {
			return r, mid, w, dt, hp, nil
		}
	}
	pIDs := make([]string, 0, len(doc.Providers))
	for pid := range doc.Providers {
		pIDs = append(pIDs, pid)
	}
	slices.Sort(pIDs)
	for _, pid := range pIDs {
		if prov := doc.Providers[pid]; len(prov.Models) > 0 {
			return resolve(pid + "/" + prov.Models[0].ID)
		}
	}
	return "", "", "", "", false, errors.New("no models configured in models.json")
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

func extractAuthSecretsAndEnv(authRaw []byte, lookup func(string) (string, bool)) (secrets, envPass []string) {
	var doc struct {
		Providers map[string]struct{ Key, Token string } `json:"providers"`
	}
	if json.Unmarshal(authRaw, &doc) != nil {
		return nil, nil
	}
	for _, cred := range doc.Providers {
		for _, raw := range []string{cred.Key, cred.Token} {
			if raw == "" {
				continue
			}
			matches := envPlaceholderRe.FindAllStringSubmatch(raw, -1)
			if len(matches) == 0 && !slices.Contains(secrets, raw) {
				secrets = append(secrets, raw)
			}
			for _, m := range matches {
				if val, ok := lookup(m[1]); ok && val != "" {
					if kv := m[1] + "=" + val; !slices.Contains(envPass, kv) {
						envPass = append(envPass, kv)
					}
					if !slices.Contains(secrets, val) {
						secrets = append(secrets, val)
					}
				}
			}
		}
	}
	return secrets, envPass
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
	for _, s := range secrets {
		if s != "" {
			text = strings.ReplaceAll(text, s, "[REDACTED]")
		}
	}
	return text
}
