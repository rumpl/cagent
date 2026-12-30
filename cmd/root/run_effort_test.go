package root

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/teamloader"
	"github.com/docker/docker-agent/pkg/tools"
)

type stubRunEffortProvider struct {
	base.Config
}

func (s *stubRunEffortProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	return nil, nil
}

func TestRunEffortRejectsInvalidBeforeExecution(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "interactive invalid effort",
			args: []string{"--effort", "turbo", "nonexistent-config.yaml"},
			want: []string{"invalid effort", "turbo", effort.ValidNames()},
		},
		{
			name: "exec invalid effort",
			args: []string{"--exec", "--effort", "invalid", "nonexistent-config.yaml", "hello"},
			want: []string{"invalid effort", "invalid", effort.ValidNames()},
		},
		{
			name: "per-agent invalid effort",
			args: []string{"--exec", "--effort", "coder=high", "--effort", "reviewer=bogus", "nonexistent-config.yaml", "hello"},
			want: []string{"invalid effort", "bogus", effort.ValidNames()},
		},
		{
			name: "empty effort",
			args: []string{"--effort", "", "nonexistent-config.yaml"},
			want: []string{"empty effort", effort.ValidNames()},
		},
		{
			name: "empty agent name",
			args: []string{"--effort", "=high", "nonexistent-config.yaml"},
			want: []string{"empty agent name"},
		},
		{
			name: "mutually exclusive with remote",
			args: []string{"--remote", "http://127.0.0.1:8080", "--effort", "high", "nonexistent-config.yaml"},
			want: []string{"remote", "effort"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cmd := newRunCmd()
			cmd.SetContext(t.Context())
			cmd.SetArgs(tt.args)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)

			err := cmd.Execute()
			require.Error(t, err)
			for _, substr := range tt.want {
				assert.Contains(t, err.Error(), substr)
			}
		})
	}
}

func TestRunEffortOverridesAndPrecedence(t *testing.T) {
	t.Parallel()

	const yamlCfg = `agents:
  coder:
    model: shared
    instruction: Write code.
  reviewer:
    model: shared
    instruction: Review code.
  planner:
    model: token_model
    instruction: Plan work.
models:
  shared:
    provider: openai
    model: gpt-5
    thinking_budget: medium
  token_model:
    provider: anthropic
    model: claude-sonnet-4-5
    thinking_budget: 8192
`

	loadWithEffort := func(t *testing.T, effortFlags []string) map[string]*base.Config {
		t.Helper()

		flags := &runExecFlags{
			effortOverrides: effortFlags,
			runConfig: config.RuntimeConfig{
				EnvProviderForTests: environment.NewEnvListProvider([]string{
					"OPENAI_API_KEY=test-key",
					"ANTHROPIC_API_KEY=test-key",
				}),
				ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
			},
		}

		src := config.NewBytesSource("test.yaml", []byte(yamlCfg))
		req := flags.loadTeamRequest(src)
		require.Equal(t, effortFlags, req.EffortOverrides)

		res, err := flags.loadAgentFrom(t.Context(), req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = res.Team.Dispose(t.Context()) })

		configs := make(map[string]*base.Config)
		for _, name := range []string{"coder", "reviewer", "planner"} {
			ag, err := res.Team.Agent(name)
			require.NoError(t, err)
			models := ag.ConfiguredModels()
			require.Len(t, models, 1)
			configs[name] = new(models[0].BaseConfig())
		}
		return configs
	}

	t.Run("no override preserves YAML thinking_budget", func(t *testing.T) {
		t.Parallel()

		cfgs := loadWithEffort(t, nil)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "medium"}, cfgs["coder"].ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "medium"}, cfgs["reviewer"].ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Tokens: 8192}, cfgs["planner"].ModelConfig.ThinkingBudget)
	})

	t.Run("single unscoped override applies to all agents and overrides YAML effort and tokens", func(t *testing.T) {
		t.Parallel()

		cfgs := loadWithEffort(t, []string{"high"})
		assert.Equal(t, &latest.ThinkingBudget{Effort: "high"}, cfgs["coder"].ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "high"}, cfgs["reviewer"].ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "high"}, cfgs["planner"].ModelConfig.ThinkingBudget)
	})

	t.Run("per-agent overrides isolate agents sharing the same model", func(t *testing.T) {
		t.Parallel()

		cfgs := loadWithEffort(t, []string{"coder=xhigh", "reviewer=low"})
		assert.Equal(t, &latest.ThinkingBudget{Effort: "xhigh"}, cfgs["coder"].ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "low"}, cfgs["reviewer"].ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Tokens: 8192}, cfgs["planner"].ModelConfig.ThinkingBudget)
	})

	t.Run("none disables YAML thinking_budget", func(t *testing.T) {
		t.Parallel()

		cfgs := loadWithEffort(t, []string{"coder=none", "planner=none"})
		assert.Nil(t, cfgs["coder"].ModelConfig.ThinkingBudget)
		assert.True(t, cfgs["coder"].ModelOptions.NoThinking())
		assert.Equal(t, &latest.ThinkingBudget{Effort: "medium"}, cfgs["reviewer"].ModelConfig.ThinkingBudget)
		assert.False(t, cfgs["reviewer"].ModelOptions.NoThinking())
		assert.Nil(t, cfgs["planner"].ModelConfig.ThinkingBudget)
		assert.True(t, cfgs["planner"].ModelOptions.NoThinking())
	})

	t.Run("unscoped plus per-agent ordering", func(t *testing.T) {
		t.Parallel()

		cfgs := loadWithEffort(t, []string{"low", "coder=max"})
		assert.Equal(t, &latest.ThinkingBudget{Effort: "max"}, cfgs["coder"].ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "low"}, cfgs["reviewer"].ModelConfig.ThinkingBudget)
		assert.Equal(t, &latest.ThinkingBudget{Effort: "low"}, cfgs["planner"].ModelConfig.ThinkingBudget)
	})

	t.Run("unknown agent in effort override fails load", func(t *testing.T) {
		t.Parallel()

		flags := &runExecFlags{
			effortOverrides: []string{"ghost=high"},
			runConfig: config.RuntimeConfig{
				EnvProviderForTests: environment.NewEnvListProvider([]string{
					"OPENAI_API_KEY=test-key",
					"ANTHROPIC_API_KEY=test-key",
				}),
				ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
			},
		}
		src := config.NewBytesSource("test.yaml", []byte(yamlCfg))
		_, err := flags.loadAgentFrom(t.Context(), flags.loadTeamRequest(src))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown agent 'ghost'")
	})
}

func TestRunEffortPreservedOnResumeWithStoredModelOverride(t *testing.T) {
	t.Parallel()

	const yamlCfg = `agents:
  root:
    model: default_model
    instruction: Be helpful.
models:
  default_model:
    provider: openai
    model: gpt-5-mini
    thinking_budget: medium
  alternate:
    provider: openai
    model: gpt-5
    thinking_budget: high
`

	for _, tt := range []struct {
		name           string
		effortFlags    []string
		wantNoThinking bool
		wantBudget     *latest.ThinkingBudget
	}{
		{
			name:           "resume with --effort none disables thinking on saved /model selection",
			effortFlags:    []string{"none"},
			wantNoThinking: true,
			wantBudget:     nil,
		},
		{
			name:           "resume with --effort low overrides saved /model YAML thinking_budget",
			effortFlags:    []string{"low"},
			wantNoThinking: false,
			wantBudget:     &latest.ThinkingBudget{Effort: "low"},
		},
		{
			name:           "resume without --effort keeps saved /model YAML thinking_budget",
			effortFlags:    nil,
			wantNoThinking: false,
			wantBudget:     &latest.ThinkingBudget{Effort: "high"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			store := session.NewInMemorySessionStore()

			saved := session.New(session.WithID("resume-effort-test"))
			saved.SetAgentModelOverride("root", "alternate")
			require.NoError(t, store.AddSession(t.Context(), saved))

			flags := &runExecFlags{
				effortOverrides: tt.effortFlags,
				runConfig: config.RuntimeConfig{
					EnvProviderForTests:    environment.NewEnvListProvider([]string{"OPENAI_API_KEY=test-key"}),
					ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
				},
			}

			src := config.NewBytesSource("test.yaml", []byte(yamlCfg))
			loadResult, err := flags.loadAgentFrom(t.Context(), flags.loadTeamRequest(src))
			require.NoError(t, err)
			t.Cleanup(func() { _ = loadResult.Team.Dispose(t.Context()) })

			_, _, err = flags.createLocalRuntimeAndSession(
				t.Context(),
				loadResult,
				runtime.CreateSessionRequest{ResumeSessionID: saved.ID},
				store,
			)
			require.NoError(t, err)

			ag, err := loadResult.Team.Agent("root")
			require.NoError(t, err)
			effective := ag.EffectiveModels()
			require.Len(t, effective, 1)

			cfg := effective[0].BaseConfig()
			assert.Equal(t, "gpt-5", cfg.ModelConfig.Model, "resumed session must keep saved /model selection")
			assert.Equal(t, tt.wantNoThinking, cfg.ModelOptions.NoThinking())
			assert.Equal(t, tt.wantBudget, cfg.ModelConfig.ThinkingBudget)
		})
	}
}

func TestRunEffortPreservedOnResumeWithGatewayCatalogAlias(t *testing.T) {
	t.Parallel()

	const gatewayURL = "http://127.0.0.1:9999"
	const yamlCfg = `agents:
  root:
    model: default_model
    instruction: Be helpful.
models:
  default_model:
    provider: openai
    model: gpt-5-mini
    thinking_budget: medium
`

	for _, tt := range []struct {
		name           string
		effortFlags    []string
		wantNoThinking bool
		wantBudget     *latest.ThinkingBudget
	}{
		{
			name:           "resume saved catalog alias through gateway with --effort none",
			effortFlags:    []string{"none"},
			wantNoThinking: true,
			wantBudget:     nil,
		},
		{
			name:           "resume saved catalog alias through gateway with --effort low",
			effortFlags:    []string{"low"},
			wantNoThinking: false,
			wantBudget:     &latest.ThinkingBudget{Effort: "low"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			store := session.NewInMemorySessionStore()

			saved := session.New(session.WithID("resume-gateway-alias-test"))
			saved.SetAgentModelOverride("root", "mistral/mistral-large-latest")
			require.NoError(t, store.AddSession(t.Context(), saved))

			flags := &runExecFlags{
				effortOverrides: tt.effortFlags,
				runConfig: config.RuntimeConfig{
					ModelsGateway:          gatewayURL,
					EnvProviderForTests:    environment.NewEnvListProvider(nil),
					ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
				},
			}

			src := config.NewBytesSource("test.yaml", []byte(yamlCfg))
			loadResult, err := flags.loadAgentFrom(t.Context(), flags.loadTeamRequest(src))
			require.NoError(t, err)
			t.Cleanup(func() { _ = loadResult.Team.Dispose(t.Context()) })

			_, _, err = flags.createLocalRuntimeAndSession(
				t.Context(),
				loadResult,
				runtime.CreateSessionRequest{ResumeSessionID: saved.ID},
				store,
			)
			require.NoError(t, err)

			ag, err := loadResult.Team.Agent("root")
			require.NoError(t, err)
			effective := ag.EffectiveModels()
			require.Len(t, effective, 1)

			cfg := effective[0].BaseConfig()
			assert.Equal(t, "mistral", cfg.ModelConfig.Provider)
			assert.Equal(t, "mistral-large-latest", cfg.ModelConfig.Model)
			assert.Equal(t, gatewayURL, cfg.ModelOptions.Gateway(), "reapplying --effort must keep the configured models gateway")
			assert.Equal(t, tt.wantNoThinking, cfg.ModelOptions.NoThinking())
			assert.Equal(t, tt.wantBudget, cfg.ModelConfig.ThinkingBudget)
		})
	}
}

func TestRunEffortRejectsConflictingSharedLocalDMRModelsOnResume(t *testing.T) {
	// Pin MODEL_RUNNER_HOST so engine discovery never invokes `docker model status`
	// on the host (which could select vLLM) and deterministically exercises the
	// model-wide llama.cpp budget path.
	t.Setenv("MODEL_RUNNER_HOST", "http://127.0.0.1:12434")

	const yamlCfg = `agents:
  coder:
    model: m1
    instruction: Code.
  reviewer:
    model: m2
    instruction: Review.
models:
  m1:
    provider: openai
    model: gpt-5-mini
  m2:
    provider: openai
    model: gpt-5
`

	store := session.NewInMemorySessionStore()

	saved := session.New(session.WithID("resume-dmr-conflict-test"))
	saved.SetAgentModelOverride("coder", "dmr/ai/qwen3")
	saved.SetAgentModelOverride("reviewer", "dmr/ai/qwen3")
	require.NoError(t, store.AddSession(t.Context(), saved))

	flags := &runExecFlags{
		effortOverrides: []string{"coder=low", "reviewer=high"},
		runConfig: config.RuntimeConfig{
			EnvProviderForTests:    environment.NewEnvListProvider([]string{"OPENAI_API_KEY=test-key"}),
			ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
		},
	}

	src := config.NewBytesSource("test.yaml", []byte(yamlCfg))
	loadResult, err := flags.loadAgentFrom(t.Context(), flags.loadTeamRequest(src))
	require.NoError(t, err)
	t.Cleanup(func() { _ = loadResult.Team.Dispose(t.Context()) })

	// Stub the DMR factory so this test can never dial or mutate a real host runner,
	// and assert that conflict rejection happens before any DMR provider is built.
	loadResult.ProviderRegistry = provider.NewRegistry(map[string]provider.Factory{
		"dmr": func(_ context.Context, cfg *latest.ModelConfig, _ environment.Provider, _ ...options.Opt) (provider.Provider, error) {
			t.Fatalf("unexpected DMR provider construction for %s", cfg.Model)
			return nil, nil
		},
	})

	_, _, err = flags.createLocalRuntimeAndSession(
		t.Context(),
		loadResult,
		runtime.CreateSessionRequest{
			AgentName:       "coder",
			ResumeSessionID: saved.ID,
		},
		store,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "conflicting reasoning budgets")
	assert.Contains(t, err.Error(), "ai/qwen3")
}

func TestRunEffortRejectsResumeConflictWhenStoredProviderFailsAndFallsBackToLocalDMR(t *testing.T) {
	t.Setenv("MODEL_RUNNER_HOST", "http://127.0.0.1:12434")

	const yamlCfg = `agents:
  coder:
    model: local
    instruction: Code.
  reviewer:
    model: remote
    instruction: Review.
models:
  local:
    provider: dmr
    model: ai/qwen3
  remote:
    provider: openai
    model: gpt-5
`

	store := session.NewInMemorySessionStore()

	// coder's saved custom/model parses as a valid provider/model ref but fails
	// provider construction because "custom" no longer exists, leaving coder on
	// its configured local dmr/ai/qwen3 (low). Restoring reviewer's saved
	// dmr/ai/qwen3 (high) must be rejected before reviewer's DMR provider is built.
	saved := session.New(session.WithID("resume-dmr-fallback-conflict-test"))
	saved.SetAgentModelOverride("coder", "custom/model")
	saved.SetAgentModelOverride("reviewer", "dmr/ai/qwen3")
	require.NoError(t, store.AddSession(t.Context(), saved))

	stubFactory := func(_ context.Context, cfg *latest.ModelConfig, _ environment.Provider, opts ...options.Opt) (provider.Provider, error) {
		return &stubRunEffortProvider{
			Config: base.Config{
				ModelConfig:  *cfg,
				ModelOptions: options.Apply(opts...),
			},
		}, nil
	}

	flags := &runExecFlags{
		effortOverrides: []string{"coder=low", "reviewer=high"},
		runConfig: config.RuntimeConfig{
			EnvProviderOverride:    environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test-key"}),
			ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
		},
	}
	loadResult, err := teamloader.LoadWithConfig(
		t.Context(),
		config.NewBytesSource("test.yaml", []byte(yamlCfg)),
		&flags.runConfig,
		teamloader.WithProviderRegistry(provider.NewRegistry(map[string]provider.Factory{
			"dmr":    stubFactory,
			"openai": stubFactory,
		})),
		teamloader.WithEffortOverrides([]string{"coder=low", "reviewer=high"}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = loadResult.Team.Dispose(t.Context()) })

	// After team load, fail the test if resume tries to construct any DMR provider.
	loadResult.ProviderRegistry = provider.NewRegistry(map[string]provider.Factory{
		"dmr": func(_ context.Context, cfg *latest.ModelConfig, _ environment.Provider, _ ...options.Opt) (provider.Provider, error) {
			t.Fatalf("unexpected DMR provider construction during resume for %s", cfg.Model)
			return nil, nil
		},
		"openai": stubFactory,
	})

	_, _, err = flags.createLocalRuntimeAndSession(
		t.Context(),
		loadResult,
		runtime.CreateSessionRequest{
			AgentName:       "coder",
			ResumeSessionID: saved.ID,
		},
		store,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "conflicting reasoning budgets")
	assert.Contains(t, err.Error(), "ai/qwen3")
}

func TestRunResumeWithCyclicSavedRouterDoesNotRecurse(t *testing.T) {
	t.Parallel()

	const yamlCfg = `agents:
  root:
    model: default_model
    instruction: Be helpful.
models:
  default_model:
    provider: openai
    model: gpt-5-mini
  review_router:
    provider: openai
    model: gpt-5
    routing:
      - model: review_router
        examples: ["loop"]
`

	for _, tt := range []struct {
		name        string
		effortFlags []string
	}{
		{name: "without --effort", effortFlags: nil},
		{name: "with --effort", effortFlags: []string{"low"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			store := session.NewInMemorySessionStore()
			saved := session.New(session.WithID("resume-cyclic-router"))
			saved.SetAgentModelOverride("root", "review_router")
			require.NoError(t, store.AddSession(t.Context(), saved))

			flags := &runExecFlags{
				effortOverrides: tt.effortFlags,
				runConfig: config.RuntimeConfig{
					EnvProviderForTests:    environment.NewEnvListProvider([]string{"OPENAI_API_KEY=test-key"}),
					ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
				},
			}

			src := config.NewBytesSource("test.yaml", []byte(yamlCfg))
			loadResult, err := flags.loadAgentFrom(t.Context(), flags.loadTeamRequest(src))
			require.NoError(t, err)
			t.Cleanup(func() { _ = loadResult.Team.Dispose(t.Context()) })

			_, _, err = flags.createLocalRuntimeAndSession(
				t.Context(),
				loadResult,
				runtime.CreateSessionRequest{ResumeSessionID: saved.ID},
				store,
			)
			require.NoError(t, err)

			ag, err := loadResult.Team.Agent("root")
			require.NoError(t, err)
			effective := ag.EffectiveModels()
			require.Len(t, effective, 1)
			assert.Equal(t, "gpt-5-mini", effective[0].BaseConfig().ModelConfig.Model)
		})
	}
}
