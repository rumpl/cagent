package teamloader

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider/catalog"
	"github.com/docker/docker-agent/pkg/model/provider/dmr/dmrmodels"
	"github.com/docker/docker-agent/pkg/team"
)

type dmrModelKey struct {
	baseURL string
	model   string
}

type dmrBudgetUse struct {
	agent  string
	budget int64
}

type dmrBudgetConflictChecker struct {
	providers     map[string]latest.ProviderConfig
	modelsGateway string
	engineOnce    func() string
	seen          map[dmrModelKey]dmrBudgetUse
}

func newDMRBudgetConflictChecker(
	ctx context.Context,
	providers map[string]latest.ProviderConfig,
	modelsGateway string,
	detectEngine func(context.Context) string,
) *dmrBudgetConflictChecker {
	if detectEngine == nil {
		detectEngine = defaultDetectDMREngine
	}
	return &dmrBudgetConflictChecker{
		providers:     providers,
		modelsGateway: modelsGateway,
		engineOnce: sync.OnceValue(func() string {
			return detectEngine(ctx)
		}),
		seen: make(map[dmrModelKey]dmrBudgetUse),
	}
}

func (c *dmrBudgetConflictChecker) check(agentName string, leaf latest.ModelConfig, effortOverride string) error {
	key, ok := localDMRModelKey(c.providers, leaf, c.modelsGateway)
	if !ok {
		return nil
	}
	tb := leaf.ThinkingBudget
	if effortOverride != "" {
		tb = &latest.ThinkingBudget{Effort: effortOverride}
	} else if tb == nil {
		tb = c.providers[leaf.Provider].ThinkingBudget
	}
	budget, hasBudget := resolveDMRReasoningBudget(tb)
	if !hasBudget {
		return nil
	}
	if prev, exists := c.seen[key]; exists && prev.budget != budget {
		if dmrUsesModelWideBudget(key.baseURL, c.engineOnce) {
			return fmt.Errorf(
				"conflicting reasoning budgets for shared local DMR model %q: agent %q resolves to %d while agent %q resolves to %d (llama.cpp configures reasoning-budget model-wide and cannot isolate per-agent budgets)",
				key.model, prev.agent, prev.budget, agentName, budget,
			)
		}
	} else if !exists {
		c.seen[key] = dmrBudgetUse{agent: agentName, budget: budget}
	}
	return nil
}

// validateSharedDMREffortBudgets rejects conflicting effective llama.cpp
// reasoning budgets when multiple agents share a local DMR model, since
// llama.cpp configures reasoning-budget model-wide via /engines/_configure
// and cannot isolate per-agent budgets. Engines that handle reasoning budgets
// per request (such as vLLM) are allowed.
func validateSharedDMREffortBudgets(
	ctx context.Context,
	cfg *latest.Config,
	effortOverrides map[string]string,
	modelsGateway string,
	autoModel func() latest.ModelConfig,
	detectEngine func(context.Context) string,
) error {
	if len(effortOverrides) == 0 {
		return nil
	}

	checker := newDMRBudgetConflictChecker(ctx, cfg.Providers, modelsGateway, detectEngine)
	for _, a := range cfg.Agents {
		if a.Harness != nil {
			continue
		}
		var refs []string
		for name := range strings.SplitSeq(a.Model, ",") {
			if name = strings.TrimSpace(name); name != "" {
				refs = append(refs, name)
			}
		}
		refs = append(refs, a.GetFallbackModels()...)

		for _, ref := range refs {
			for _, leaf := range resolveModelLeaves(cfg.Models, ref, autoModel) {
				if err := checker.check(a.Name, leaf, effortOverrides[a.Name]); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ValidateStoredModelOverrides checks that restoring stored /model selections
// alongside a load's explicit CLI effort overrides will not configure
// conflicting model-wide reasoning budgets on a shared local llama.cpp DMR model.
// Kept as a package-level function rather than a method on LoadResult so builds
// that do not call it (such as wasm-small) can dead-code-eliminate it.
func ValidateStoredModelOverrides(ctx context.Context, r *LoadResult, storedModels map[string]string, modelsGateway string) error {
	if r == nil || r.Team == nil || len(storedModels) == 0 || len(r.AgentEffortOverrides) == 0 {
		return nil
	}
	return validateStoredDMREffortBudgets(ctx, r.Team, r.Models, r.Providers, storedModels, r.AgentEffortOverrides, modelsGateway, r.dmrEngine)
}

func validateStoredDMREffortBudgets(
	ctx context.Context,
	t *team.Team,
	models map[string]latest.ModelConfig,
	providers map[string]latest.ProviderConfig,
	storedModels map[string]string,
	effortOverrides map[string]string,
	modelsGateway string,
	detectEngine func(context.Context) string,
) error {
	checker := newDMRBudgetConflictChecker(ctx, providers, modelsGateway, detectEngine)

	agentNames := t.AgentNames()
	slices.Sort(agentNames)
	for _, agentName := range agentNames {
		ag, err := t.Agent(agentName)
		if err != nil || ag.HasHarness() {
			continue
		}
		effort := effortOverrides[agentName]

		var leaves []latest.ModelConfig
		if modelRef := strings.TrimSpace(storedModels[agentName]); modelRef != "" {
			leaves = resolveStoredModelRefLeaves(models, modelRef)
		}
		if len(leaves) > 0 {
			for _, leaf := range leaves {
				if err := checker.check(agentName, leaf, effort); err != nil {
					return err
				}
			}
		} else {
			for _, mdl := range ag.ConfiguredModels() {
				bc := mdl.BaseConfig()
				for _, leaf := range expandRouterLeaves(models, bc.CloneSource()) {
					if err := checker.check(agentName, leaf, effort); err != nil {
						return err
					}
				}
			}
		}

		for _, mdl := range ag.FallbackModels() {
			bc := mdl.BaseConfig()
			for _, leaf := range expandRouterLeaves(models, bc.CloneSource()) {
				if err := checker.check(agentName, leaf, effort); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func resolveStoredModelRefLeaves(models map[string]latest.ModelConfig, modelRef string) []latest.ModelConfig {
	if mc, exists := models[modelRef]; exists {
		if mc.Provider == "" && strings.Contains(mc.Model, ",") {
			return resolveAlloyModelRefLeaves(models, mc.Model)
		}
		return expandRouterLeaves(models, mc)
	}
	if strings.Contains(modelRef, ",") {
		return resolveAlloyModelRefLeaves(models, modelRef)
	}
	return resolveModelLeaves(models, modelRef, nil)
}

func resolveAlloyModelRefLeaves(models map[string]latest.ModelConfig, spec string) []latest.ModelConfig {
	var leaves []latest.ModelConfig
	for ref := range strings.SplitSeq(spec, ",") {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		part := resolveModelLeaves(models, ref, nil)
		if len(part) == 0 {
			return nil
		}
		leaves = append(leaves, part...)
	}
	return leaves
}

func defaultDetectDMREngine(ctx context.Context) string {
	if os.Getenv("MODEL_RUNNER_HOST") != "" {
		return ""
	}
	_, engine, err := dmrmodels.DockerModelEndpointAndEngine(ctx)
	if err != nil {
		return ""
	}
	return engine
}

func dmrUsesModelWideBudget(baseURL string, engineOnce func() string) bool {
	if !catalog.IsDefaultEndpoint("dmr", baseURL) {
		// Custom base_url skips engine discovery in pkg/model/provider/dmr,
		// which defaults to configuring llamacpp.reasoning-budget model-wide.
		return true
	}
	engine := engineOnce()
	return engine == "" || engine == "llama.cpp"
}

func resolveModelLeaves(models map[string]latest.ModelConfig, ref string, autoModel func() latest.ModelConfig) []latest.ModelConfig {
	m, exists := models[ref]
	if !exists {
		if ref == "auto" && autoModel != nil {
			m = autoModel()
		} else {
			parsed, err := latest.ParseModelRef(ref)
			if err != nil {
				return nil
			}
			m = parsed
		}
	}
	return expandRouterLeaves(models, m)
}

func expandRouterLeaves(models map[string]latest.ModelConfig, m latest.ModelConfig) []latest.ModelConfig {
	if len(m.Routing) == 0 {
		return []latest.ModelConfig{m}
	}

	leaves := make([]latest.ModelConfig, 0, len(m.Routing)+1)
	fallbackSpec := m.Provider + "/" + m.Model
	if fb, ok := models[fallbackSpec]; ok {
		leaves = append(leaves, fb)
	} else {
		leaves = append(leaves, latest.ModelConfig{
			Provider:            m.Provider,
			Model:               m.Model,
			BaseURL:             m.BaseURL,
			BypassModelsGateway: m.BypassModelsGateway,
		})
	}
	for _, rule := range m.Routing {
		if rule.Model == "" {
			continue
		}
		if target, ok := models[rule.Model]; ok {
			leaves = append(leaves, target)
		} else if parsed, err := latest.ParseModelRef(rule.Model); err == nil {
			leaves = append(leaves, parsed)
		}
	}
	return leaves
}

func normalizeDMREndpoint(baseURL string) string {
	if catalog.IsDefaultEndpoint("dmr", baseURL) {
		if host := os.Getenv("MODEL_RUNNER_HOST"); host != "" {
			return strings.TrimRight(host, "/") + "/engines/v1"
		}
		return ""
	}
	return strings.TrimRight(baseURL, "/")
}

func localDMRModelKey(providers map[string]latest.ProviderConfig, m latest.ModelConfig, modelsGateway string) (dmrModelKey, bool) {
	providerType := m.Provider
	baseURL := m.BaseURL
	if pCfg, exists := providers[m.Provider]; exists {
		if pCfg.APIType != "" {
			providerType = pCfg.APIType
		}
		if baseURL == "" {
			baseURL = pCfg.BaseURL
		}
	}
	if providerType != "dmr" || m.Model == "" {
		return dmrModelKey{}, false
	}
	if modelsGateway != "" && !m.BypassModelsGateway && !latest.HasCustomBaseURL(m, providers) {
		return dmrModelKey{}, false
	}
	return dmrModelKey{baseURL: normalizeDMREndpoint(baseURL), model: m.Model}, true
}

// resolveDMRReasoningBudget mirrors pkg/model/provider/dmr.resolveReasoningBudget.
func resolveDMRReasoningBudget(tb *latest.ThinkingBudget) (int64, bool) {
	if tb == nil {
		return 0, false
	}
	if tb.IsDisabled() {
		return 0, true
	}
	if tb.Tokens != 0 || tb.Effort == "" {
		return int64(tb.Tokens), true
	}
	if tb.IsAdaptive() {
		return -1, true
	}
	if tok, ok := tb.EffortTokens(); ok {
		return int64(tok), true
	}
	return -1, true
}
