package teamloader

import (
	"context"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/tools"
)

type stubEffortProvider struct {
	base.Config
}

func (s *stubEffortProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	return nil, nil
}

func TestLoadWithEffortOverrides_RuleBasedRouter(t *testing.T) {
	t.Parallel()

	const yamlCfg = `models:
  router:
    provider: openai
    model: gpt-5-mini
    thinking_budget: high
    routing:
      - model: fast
        examples: ["hi"]
      - model: openai/gpt-5
        examples: ["hard"]
  fast:
    provider: openai
    model: gpt-5-nano
    thinking_budget: low
agents:
  routed:
    model: router
    instruction: Route work.
  direct:
    model: fast
    instruction: Direct work.
`

	type recordedLeaf struct {
		model      string
		budget     *latest.ThinkingBudget
		noThinking bool
	}

	runLoad := func(t *testing.T, overrides []string) ([]recordedLeaf, *latest.ThinkingBudget) {
		t.Helper()

		var leaves []recordedLeaf
		factory := func(_ context.Context, cfg *latest.ModelConfig, _ environment.Provider, opts ...options.Opt) (provider.Provider, error) {
			applied := options.Apply(opts...)
			var budgetCopy *latest.ThinkingBudget
			if cfg.ThinkingBudget != nil {
				budgetCopy = new(*cfg.ThinkingBudget)
			}
			leaves = append(leaves, recordedLeaf{
				model:      cfg.Model,
				budget:     budgetCopy,
				noThinking: applied.NoThinking(),
			})
			return &stubEffortProvider{
				Config: base.Config{
					ModelConfig:  *cfg,
					ModelOptions: applied,
				},
			}, nil
		}

		registry := provider.NewRegistry(map[string]provider.Factory{"openai": factory})
		runConfig := &config.RuntimeConfig{
			EnvProviderOverride:    environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test"}),
			ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
		}

		res, err := LoadWithConfig(
			t.Context(),
			config.NewBytesSource("router.yaml", []byte(yamlCfg)),
			runConfig,
			WithProviderRegistry(registry),
			WithEffortOverrides(overrides),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = res.Team.Dispose(t.Context()) })

		routedAg, err := res.Team.Agent("routed")
		require.NoError(t, err)
		require.Len(t, routedAg.ConfiguredModels(), 1)
		routerBudget := routedAg.ConfiguredModels()[0].BaseConfig().ModelConfig.ThinkingBudget
		return leaves, routerBudget
	}

	t.Run("scoped override reaches router fallback and all routed targets without mutating shared models", func(t *testing.T) {
		t.Parallel()

		leaves, routerBudget := runLoad(t, []string{"routed=xhigh"})
		// Order: router leaves (fallback gpt-5-mini, named fast gpt-5-nano, inline gpt-5), then direct agent (fast gpt-5-nano).
		require.Len(t, leaves, 4)

		assert.Equal(t, &latest.ThinkingBudget{Effort: "xhigh"}, routerBudget)

		assert.Equal(t, "gpt-5-mini", leaves[0].model)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "xhigh"}, leaves[0].budget)

		assert.Equal(t, "gpt-5-nano", leaves[1].model)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "xhigh"}, leaves[1].budget)

		assert.Equal(t, "gpt-5", leaves[2].model)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "xhigh"}, leaves[2].budget)

		// Direct agent shares `fast` and was not overridden: keeps YAML `low`.
		assert.Equal(t, "gpt-5-nano", leaves[3].model)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "low"}, leaves[3].budget)
	})

	t.Run("none disables thinking on all router leaves while leaving direct agent intact", func(t *testing.T) {
		t.Parallel()

		leaves, routerBudget := runLoad(t, []string{"routed=none"})
		require.Len(t, leaves, 4)

		assert.Equal(t, &latest.ThinkingBudget{Effort: "none"}, routerBudget)

		for i := range 3 {
			assert.True(t, leaves[i].noThinking, "router leaf %d (%s) should have thinking disabled", i, leaves[i].model)
		}
		assert.False(t, leaves[3].noThinking)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "low"}, leaves[3].budget)
	})
}

func TestLoadWithEffortOverrides_HarnessValidation(t *testing.T) {
	t.Parallel()

	const yamlCfg = `agents:
  worker:
    harness:
      type: opencode
    instruction: Work.
`

	runConfig := &config.RuntimeConfig{
		EnvProviderOverride:    environment.NewMapEnvProvider(nil),
		ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
	}

	_, err := LoadWithConfig(
		t.Context(),
		config.NewBytesSource("harness.yaml", []byte(yamlCfg)),
		runConfig,
		WithEffortOverrides([]string{"none"}),
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "harness.effort can only be used")
}

func TestLoadWithEffortOverrides_RouterFallbackContextIsolation(t *testing.T) {
	t.Parallel()

	type leafSnapshot struct {
		model         string
		budget        *latest.ThinkingBudget
		contextWindow *int64
		displayModel  string
		providerOpts  map[string]any
	}

	loadLeaves := func(t *testing.T, yamlCfg string, overrides []string) []leafSnapshot {
		t.Helper()

		var leaves []leafSnapshot
		factory := func(_ context.Context, cfg *latest.ModelConfig, _ environment.Provider, opts ...options.Opt) (provider.Provider, error) {
			applied := options.Apply(opts...)
			var budgetCopy *latest.ThinkingBudget
			if cfg.ThinkingBudget != nil {
				budgetCopy = new(*cfg.ThinkingBudget)
			}
			var cwCopy *int64
			if cfg.ContextWindow != nil {
				cwCopy = new(*cfg.ContextWindow)
			}
			var optsCopy map[string]any
			if len(cfg.ProviderOpts) > 0 {
				optsCopy = maps.Clone(cfg.ProviderOpts)
			}
			leaves = append(leaves, leafSnapshot{
				model:         cfg.Model,
				budget:        budgetCopy,
				contextWindow: cwCopy,
				displayModel:  cfg.DisplayModel,
				providerOpts:  optsCopy,
			})
			return &stubEffortProvider{
				Config: base.Config{
					ModelConfig:  *cfg,
					ModelOptions: applied,
				},
			}, nil
		}

		registry := provider.NewRegistry(map[string]provider.Factory{"dmr": factory, "anthropic": factory})
		runConfig := &config.RuntimeConfig{
			EnvProviderOverride: environment.NewMapEnvProvider(map[string]string{"ANTHROPIC_API_KEY": "test"}),
			ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{
				Providers: map[string]modelsdev.Provider{
					"anthropic": {Models: map[string]modelsdev.Model{
						"claude-haiku-4-5":          {Name: "Claude Haiku 4.5 (latest)", Limit: modelsdev.Limit{Context: 200000}},
						"claude-haiku-4-5-20251001": {Name: "Claude Haiku 4.5", Limit: modelsdev.Limit{Context: 200000}},
					}},
				},
			}),
		}

		res, err := LoadWithConfig(
			t.Context(),
			config.NewBytesSource("router.yaml", []byte(yamlCfg)),
			runConfig,
			WithProviderRegistry(registry),
			WithEffortOverrides(overrides),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = res.Team.Dispose(t.Context()) })
		return leaves
	}

	t.Run("same provider/model inline rule does not inherit router context_window or display_model", func(t *testing.T) {
		t.Parallel()

		// Both the router's unnamed self-fallback and an inline routing rule
		// resolve from anthropic/claude-haiku-4-5 to the pinned ID
		// anthropic/claude-haiku-4-5-20251001, which has no entry in models.
		// Only the fallback may inherit context_window and display_model;
		// both leaves must receive the --effort override.
		const yamlCfg = `models:
  router:
    provider: anthropic
    model: claude-haiku-4-5
    context_window: 32768
    routing:
      - model: anthropic/claude-haiku-4-5
        examples: ["match"]
agents:
  root:
    model: router
    instruction: Route work.
`
		leaves := loadLeaves(t, yamlCfg, []string{"high"})
		require.Len(t, leaves, 2)

		// Leaf 0: fallback inherits router context_window & display_model and gets effort override.
		assert.Equal(t, "claude-haiku-4-5-20251001", leaves[0].model)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "high"}, leaves[0].budget)
		require.NotNil(t, leaves[0].contextWindow)
		assert.Equal(t, int64(32768), *leaves[0].contextWindow)
		assert.Equal(t, "claude-haiku-4-5", leaves[0].displayModel)

		// Leaf 1: matched inline rule gets effort override, NOT the router's context settings.
		assert.Equal(t, "claude-haiku-4-5-20251001", leaves[1].model)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "high"}, leaves[1].budget)
		assert.Nil(t, leaves[1].contextWindow)
		assert.Empty(t, leaves[1].displayModel)
	})

	t.Run("router without context_window does not forward context_size to fallback", func(t *testing.T) {
		t.Parallel()

		const yamlCfg = `models:
  router:
    provider: dmr
    model: ai/qwen3
    provider_opts:
      context_size: 32768
    routing:
      - model: dmr/ai/gemma3
        examples: ["hi"]
agents:
  root:
    model: router
    instruction: Route work.
`
		leaves := loadLeaves(t, yamlCfg, []string{"high"})
		require.Len(t, leaves, 2)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "high"}, leaves[0].budget)
		assert.Nil(t, leaves[0].contextWindow)
		assert.Nil(t, leaves[0].providerOpts)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "high"}, leaves[1].budget)
	})
}

func withDMREngineForTest(engine string) Opt {
	return func(opts *loadOptions) error {
		opts.dmrEngine = func(context.Context) string { return engine }
		return nil
	}
}

func TestLoadWithEffortOverrides_SharedDMRConflict(t *testing.T) {
	t.Parallel()

	stubFactory := func(_ context.Context, cfg *latest.ModelConfig, _ environment.Provider, opts ...options.Opt) (provider.Provider, error) {
		return &stubEffortProvider{
			Config: base.Config{
				ModelConfig:  *cfg,
				ModelOptions: options.Apply(opts...),
			},
		}, nil
	}

	const sharedYAML = `models:
  local:
    provider: dmr
    model: ai/qwen3
    thinking_budget: high
agents:
  coder:
    model: local
    instruction: Code.
  reviewer:
    model: local
    instruction: Review.
`

	const autoYAML = `agents:
  coder:
    model: auto
    instruction: Code.
  reviewer:
    model: auto
    instruction: Review.
`

	load := func(t *testing.T, yamlCfg string, overrides []string, gateway, engine string, defaultModel *latest.ModelConfig) (*LoadResult, error) {
		t.Helper()
		registry := provider.NewRegistry(map[string]provider.Factory{"dmr": stubFactory})
		runConfig := &config.RuntimeConfig{
			ModelsGateway:          gateway,
			DefaultModel:           defaultModel,
			EnvProviderOverride:    environment.NewMapEnvProvider(nil),
			ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
		}
		res, err := LoadWithConfig(
			t.Context(),
			config.NewBytesSource("dmr.yaml", []byte(yamlCfg)),
			runConfig,
			WithProviderRegistry(registry),
			WithEffortOverrides(overrides),
			withDMREngineForTest(engine),
		)
		if err == nil {
			t.Cleanup(func() { _ = res.Team.Dispose(t.Context()) })
		}
		return res, err
	}

	t.Run("rejects conflicting per-agent efforts on shared local llama.cpp DMR model", func(t *testing.T) {
		t.Parallel()
		_, err := load(t, sharedYAML, []string{"coder=low", "reviewer=high"}, "", "llama.cpp", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conflicting reasoning budgets")
		assert.Contains(t, err.Error(), "ai/qwen3")
	})

	t.Run("accepts conflicting per-agent efforts on shared local vLLM DMR model", func(t *testing.T) {
		t.Parallel()
		res, err := load(t, sharedYAML, []string{"coder=low", "reviewer=high"}, "", "vllm", nil)
		require.NoError(t, err)

		coder, err := res.Team.Agent("coder")
		require.NoError(t, err)
		reviewer, err := res.Team.Agent("reviewer")
		require.NoError(t, err)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "low"}, coder.ConfiguredModels()[0].BaseConfig().ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "high"}, reviewer.ConfiguredModels()[0].BaseConfig().ModelConfig.ThinkingBudget)
	})

	t.Run("rejects single-agent override conflicting with YAML budget on shared local llama.cpp DMR model", func(t *testing.T) {
		t.Parallel()
		_, err := load(t, sharedYAML, []string{"coder=low"}, "", "llama.cpp", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conflicting reasoning budgets")
	})

	t.Run("allows matching effective budgets on shared local llama.cpp DMR model", func(t *testing.T) {
		t.Parallel()
		_, err := load(t, sharedYAML, []string{"high"}, "", "llama.cpp", nil)
		require.NoError(t, err)
		_, err = load(t, sharedYAML, []string{"coder=xhigh", "reviewer=max"}, "", "llama.cpp", nil)
		require.NoError(t, err)
	})

	t.Run("allows different efforts when routed through models gateway", func(t *testing.T) {
		t.Parallel()
		_, err := load(t, sharedYAML, []string{"coder=low", "reviewer=high"}, "http://127.0.0.1:9999", "llama.cpp", nil)
		require.NoError(t, err)
	})

	t.Run("rejects conflicting per-agent efforts on auto-selected local llama.cpp DMR model", func(t *testing.T) {
		t.Parallel()
		autoDMR := &latest.ModelConfig{Provider: "dmr", Model: "ai/qwen3"}
		_, err := load(t, autoYAML, []string{"coder=low", "reviewer=high"}, "", "llama.cpp", autoDMR)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conflicting reasoning budgets")
		assert.Contains(t, err.Error(), "ai/qwen3")
	})

	t.Run("accepts conflicting per-agent efforts on auto-selected local vLLM DMR model", func(t *testing.T) {
		t.Parallel()
		autoDMR := &latest.ModelConfig{Provider: "dmr", Model: "ai/qwen3"}
		res, err := load(t, autoYAML, []string{"coder=low", "reviewer=high"}, "", "vllm", autoDMR)
		require.NoError(t, err)

		coder, err := res.Team.Agent("coder")
		require.NoError(t, err)
		reviewer, err := res.Team.Agent("reviewer")
		require.NoError(t, err)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "low"}, coder.ConfiguredModels()[0].BaseConfig().ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "high"}, reviewer.ConfiguredModels()[0].BaseConfig().ModelConfig.ThinkingBudget)
	})

	t.Run("treats omitted base_url and explicit catalog default DMR URL as the same endpoint", func(t *testing.T) {
		t.Parallel()

		const defaultURLYAML = `models:
  local_implicit:
    provider: dmr
    model: ai/qwen3
  local_explicit_default:
    provider: dmr
    model: ai/qwen3
    base_url: http://model-runner.docker.internal/engines/v1/
agents:
  coder:
    model: local_implicit
    instruction: Code.
  reviewer:
    model: local_explicit_default
    instruction: Review.
`
		_, err := load(t, defaultURLYAML, []string{"coder=low", "reviewer=high"}, "", "llama.cpp", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conflicting reasoning budgets")
		assert.Contains(t, err.Error(), "ai/qwen3")

		_, err = load(t, defaultURLYAML, []string{"coder=low", "reviewer=high"}, "", "vllm", nil)
		require.NoError(t, err)
	})

	t.Run("ValidateStoredModelOverrides catches saved /model conflicts on llama.cpp and allows vLLM", func(t *testing.T) {
		t.Parallel()

		const separateYAML = `models:
  m1:
    provider: openai
    model: gpt-5-mini
  m2:
    provider: openai
    model: gpt-5
agents:
  coder:
    model: m1
    instruction: Code.
  reviewer:
    model: m2
    instruction: Review.
`
		registry := provider.NewRegistry(map[string]provider.Factory{
			"openai": stubFactory,
			"dmr":    stubFactory,
		})
		runConfig := &config.RuntimeConfig{
			EnvProviderOverride:    environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test"}),
			ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
		}

		stored := map[string]string{
			"coder":    "dmr/ai/qwen3",
			"reviewer": "dmr/ai/qwen3",
		}

		llamaRes, err := LoadWithConfig(
			t.Context(),
			config.NewBytesSource("separate.yaml", []byte(separateYAML)),
			runConfig,
			WithProviderRegistry(registry),
			WithEffortOverrides([]string{"coder=low", "reviewer=high"}),
			withDMREngineForTest("llama.cpp"),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = llamaRes.Team.Dispose(t.Context()) })

		err = ValidateStoredModelOverrides(t.Context(), llamaRes, stored, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conflicting reasoning budgets")
		assert.Contains(t, err.Error(), "ai/qwen3")

		vllmRes, err := LoadWithConfig(
			t.Context(),
			config.NewBytesSource("separate.yaml", []byte(separateYAML)),
			runConfig,
			WithProviderRegistry(registry),
			WithEffortOverrides([]string{"coder=low", "reviewer=high"}),
			withDMREngineForTest("vllm"),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = vllmRes.Team.Dispose(t.Context()) })

		require.NoError(t, ValidateStoredModelOverrides(t.Context(), vllmRes, stored, ""))
	})

	t.Run("ValidateStoredModelOverrides catches saved /model colliding with another agent's configured local DMR model", func(t *testing.T) {
		t.Parallel()

		const mixedYAML = `models:
  local:
    provider: dmr
    model: ai/qwen3
  remote:
    provider: openai
    model: gpt-5
agents:
  coder:
    model: local
    instruction: Code.
  reviewer:
    model: remote
    instruction: Review.
`
		registry := provider.NewRegistry(map[string]provider.Factory{
			"openai": stubFactory,
			"dmr":    stubFactory,
		})
		runConfig := &config.RuntimeConfig{
			EnvProviderOverride:    environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test"}),
			ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
		}

		res, err := LoadWithConfig(
			t.Context(),
			config.NewBytesSource("mixed.yaml", []byte(mixedYAML)),
			runConfig,
			WithProviderRegistry(registry),
			WithEffortOverrides([]string{"coder=low", "reviewer=high"}),
			withDMREngineForTest("llama.cpp"),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = res.Team.Dispose(t.Context()) })

		err = ValidateStoredModelOverrides(t.Context(), res, map[string]string{"reviewer": "dmr/ai/qwen3"}, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conflicting reasoning budgets")
		assert.Contains(t, err.Error(), "ai/qwen3")

		// A deleted saved named selection on coder cannot be restored at runtime,
		// so coder stays on its configured local DMR model and still collides with
		// reviewer's restored local DMR selection.
		err = ValidateStoredModelOverrides(t.Context(), res, map[string]string{
			"coder":    "deleted_model",
			"reviewer": "dmr/ai/qwen3",
		}, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conflicting reasoning budgets")
		assert.Contains(t, err.Error(), "ai/qwen3")
	})
}
