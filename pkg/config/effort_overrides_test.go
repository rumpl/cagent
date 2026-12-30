package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/effort"
)

func TestValidateEffortOverrides(t *testing.T) {
	t.Parallel()

	t.Run("accepts valid overrides", func(t *testing.T) {
		t.Parallel()

		cases := [][]string{
			nil,
			{"none"},
			{"minimal"},
			{"low"},
			{"medium"},
			{"high"},
			{"xhigh"},
			{"max"},
			{"adaptive"},
			{"adaptive/low"},
			{"adaptive/high"},
			{"HIGH"},
			{"  Adaptive/Medium  "},
			{"coder=xhigh", "reviewer=low"},
			{"coder=xhigh,reviewer=low"},
			{"low", "coder=high"},
		}
		for _, overrides := range cases {
			require.NoError(t, ValidateEffortOverrides(overrides), "overrides=%v", overrides)
		}
	})

	t.Run("rejects invalid overrides", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name      string
			overrides []string
			wantErr   []string
		}{
			{
				name:      "empty string",
				overrides: []string{""},
				wantErr:   []string{"empty effort", effort.ValidNames()},
			},
			{
				name:      "whitespace only",
				overrides: []string{"   "},
				wantErr:   []string{"empty effort", effort.ValidNames()},
			},
			{
				name:      "unknown level",
				overrides: []string{"turbo"},
				wantErr:   []string{"invalid effort", "turbo", effort.ValidNames()},
			},
			{
				name:      "unknown adaptive sub-level",
				overrides: []string{"adaptive/minimal"},
				wantErr:   []string{"invalid effort", "adaptive/minimal", effort.ValidNames()},
			},
			{
				name:      "empty agent name",
				overrides: []string{"=high"},
				wantErr:   []string{"empty agent name"},
			},
			{
				name:      "empty level after agent",
				overrides: []string{"coder="},
				wantErr:   []string{"empty effort", effort.ValidNames()},
			},
			{
				name:      "invalid level for agent",
				overrides: []string{"coder=bogus"},
				wantErr:   []string{"invalid effort", "bogus", effort.ValidNames()},
			},
			{
				name:      "invalid entry in comma-packed overrides",
				overrides: []string{"coder=high,reviewer=bogus"},
				wantErr:   []string{"invalid effort", "bogus", effort.ValidNames()},
			},
			{
				name:      "mixed global and agent-scoped in single comma string",
				overrides: []string{"high,reviewer=low"},
				wantErr:   []string{"invalid effort", effort.ValidNames()},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				err := ValidateEffortOverrides(tt.overrides)
				require.Error(t, err)
				for _, substr := range tt.wantErr {
					assert.Contains(t, err.Error(), substr)
				}
			})
		}
	})
}

func TestResolveEffortOverrides(t *testing.T) {
	t.Parallel()

	newCfg := func() *latest.Config {
		return &latest.Config{
			Agents: latest.Agents{
				{Name: "root", Model: "openai/gpt-5"},
				{Name: "coder", Model: "openai/gpt-5"},
				{Name: "reviewer", Model: "anthropic/claude-sonnet-4-5"},
			},
		}
	}

	t.Run("empty overrides returns nil", func(t *testing.T) {
		t.Parallel()
		resolved, err := ResolveEffortOverrides(newCfg(), nil)
		require.NoError(t, err)
		assert.Nil(t, resolved)
	})

	t.Run("unscoped override applies to all agents and normalizes case", func(t *testing.T) {
		t.Parallel()
		resolved, err := ResolveEffortOverrides(newCfg(), []string{"  HIGH  "})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"root":     "high",
			"coder":    "high",
			"reviewer": "high",
		}, resolved)
	})

	t.Run("per-agent overrides apply only to targeted agents", func(t *testing.T) {
		t.Parallel()
		resolved, err := ResolveEffortOverrides(newCfg(), []string{"coder=xhigh", "reviewer=none"})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"coder":    "xhigh",
			"reviewer": "none",
		}, resolved)
	})

	t.Run("comma-packed per-agent overrides", func(t *testing.T) {
		t.Parallel()
		resolved, err := ResolveEffortOverrides(newCfg(), []string{"coder=adaptive/high,reviewer=low"})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"coder":    "adaptive/high",
			"reviewer": "low",
		}, resolved)
	})

	t.Run("ordering: later override wins", func(t *testing.T) {
		t.Parallel()
		resolved, err := ResolveEffortOverrides(newCfg(), []string{"low", "coder=xhigh", "reviewer=adaptive"})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"root":     "low",
			"coder":    "xhigh",
			"reviewer": "adaptive",
		}, resolved)
	})

	t.Run("unknown agent returns error", func(t *testing.T) {
		t.Parallel()
		_, err := ResolveEffortOverrides(newCfg(), []string{"ghost=high"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown agent 'ghost'")
	})

	t.Run("validates harness-specific effort rules", func(t *testing.T) {
		t.Parallel()

		harnessCfg := func(harnessType string) *latest.Config {
			return &latest.Config{
				Agents: latest.Agents{
					{
						Name:    "worker",
						Harness: &latest.HarnessConfig{Type: harnessType},
					},
				},
			}
		}

		// Accepted by harness type.
		got, err := ResolveEffortOverrides(harnessCfg("claude-code"), []string{"high"})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"worker": "high"}, got)

		got, err = ResolveEffortOverrides(harnessCfg("pi"), []string{"none"})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"worker": "none"}, got)

		// Rejected by harness type.
		_, err = ResolveEffortOverrides(harnessCfg("opencode"), []string{"none"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "harness.effort can only be used")

		_, err = ResolveEffortOverrides(harnessCfg("claude-code"), []string{"adaptive"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "harness.effort must be one of")

		_, err = ResolveEffortOverrides(harnessCfg("codex"), []string{"max"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "harness.effort for codex must be one of")
	})
}
