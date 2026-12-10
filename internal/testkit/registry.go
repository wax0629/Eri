package testkit

import "github.com/wax0629/eri/pkg/core/model"

// ProviderCfg constructs a ProviderConfig for test fixtures.
func ProviderCfg(name string, wireAPI model.WireAPI, baseURL string, models ...model.ModelConfig) model.ProviderConfig {
	if models == nil {
		models = []model.ModelConfig{}
	}
	return model.ProviderConfig{
		Name:    name,
		WireAPI: wireAPI,
		BaseURL: baseURL,
		Models:  models,
	}
}

// ModelCfg constructs a ModelConfig with optional mutation helpers.
func ModelCfg(id string, opts ...func(*model.ModelConfig)) model.ModelConfig {
	cfg := model.ModelConfig{
		ID:            id,
		SupportsTools: Ptr(true),
		Inputs:        []string{"text"},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// ThinkingMap builds a map[ThinkingLevel]*string where supported maps each level to its upstream
// parameter string and unsupported maps each listed level to explicit nil (JSON null).
func ThinkingMap(supported map[model.ThinkingLevel]string, unsupported ...model.ThinkingLevel) map[model.ThinkingLevel]*string {
	out := make(map[model.ThinkingLevel]*string, len(supported)+len(unsupported))
	for lvl, param := range supported {
		v := param
		out[lvl] = &v
	}
	for _, lvl := range unsupported {
		out[lvl] = nil
	}
	return out
}

// EnvLookup returns an environment lookup closure backed by vars for t.Parallel()-safe auth tests.
func EnvLookup(vars map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := vars[key]
		return v, ok
	}
}
