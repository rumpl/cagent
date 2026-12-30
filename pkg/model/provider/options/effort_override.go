//go:build !js || !wasm || !docker_agent_wasm_small

package options

type effortOverrideOption struct {
	effortOverride string
}

// EffortOverride returns an explicit CLI effort override propagated to direct
// and routed leaf providers, or "" when unset.
func (c *ModelOptions) EffortOverride() string {
	return c.effortOverride
}

// WithEffortOverride sets an explicit thinking-effort override that propagates
// to direct providers and rule-based router leaves without mutating shared
// model definitions.
func WithEffortOverride(effort string) Opt {
	return func(cfg *ModelOptions) {
		cfg.effortOverride = effort
	}
}

func appendEffortOverrideOption(out []Opt, m ModelOptions) []Opt {
	if m.effortOverride != "" {
		out = append(out, WithEffortOverride(m.effortOverride))
	}
	return out
}
