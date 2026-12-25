package acp

import (
	"cmp"
	"context"
	"os"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/provider"
)

const discoverDefaultTimeout = 8 * time.Second

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func mapACPConfigOptions(configOptions []SessionConfigOption) (modelOpt *SessionConfigOption, descriptors []provider.ModelOptionDescriptor, hasReasoning bool) {
	descriptors = make([]provider.ModelOptionDescriptor, 0, len(configOptions))
	for i := range configOptions {
		opt := configOptions[i]
		cat := strings.ToLower(strings.TrimSpace(opt.Category))
		if cat == "model" {
			cp := opt
			modelOpt = &cp
			continue
		}

		id := strings.TrimSpace(opt.EffectiveID())
		label := strings.TrimSpace(opt.Name)
		role := ""

		switch cat {
		case "thought_level", "thinking":
			id = "effort"
			label = cmp.Or(label, "Reasoning Effort")
			role = "reasoning"
			hasReasoning = true
		case "mode":
			id = cmp.Or(id, "mode")
			label = cmp.Or(label, "Mode")
			role = provider.ModelOptionRoleMode
		default:
			if id == "" {
				continue
			}
			label = cmp.Or(label, id)
		}

		switch opt.Type {
		case "select":
			rawChoices := opt.SelectChoices()
			if len(rawChoices) == 0 {
				continue
			}
			cur := opt.CurrentStringValue()
			choices := make([]provider.ModelOptionChoice, 0, len(rawChoices))
			for _, ch := range rawChoices {
				val := strings.TrimSpace(ch.Value)
				if val == "" {
					continue
				}
				choices = append(choices, provider.ModelOptionChoice{
					ID:          val,
					Label:       cmp.Or(strings.TrimSpace(ch.Name), val),
					Description: derefString(ch.Description),
					IsDefault:   val == cur,
				})
			}
			if len(choices) == 0 {
				continue
			}
			descriptors = append(descriptors, provider.ModelOptionDescriptor{
				ID:      id,
				Label:   label,
				Kind:    provider.ModelOptionSelect,
				Role:    role,
				Choices: choices,
			})
		case "boolean":
			defBool, _ := opt.CurrentBoolValue()
			descriptors = append(descriptors, provider.ModelOptionDescriptor{
				ID:          id,
				Label:       label,
				Kind:        provider.ModelOptionBoolean,
				Role:        role,
				DefaultBool: defBool,
			})
		}
	}
	return modelOpt, descriptors, hasReasoning
}

func buildModelsFromACP(configOptions []SessionConfigOption, models *SessionModelState, configured []string) ([]provider.ModelInfo, string) {
	modelOpt, descriptors, hasReasoning := mapACPConfigOptions(configOptions)
	var discovered []provider.ModelInfo
	var defaultSlug string

	appendEntry := func(rawID, rawName string, desc *string) {
		id := provider.NormalizeModelSlug(rawID)
		if id == "" {
			return
		}
		discovered = append(discovered, provider.ModelInfo{
			ID:                id,
			DisplayName:       cmp.Or(strings.TrimSpace(rawName), id),
			Description:       derefString(desc),
			IsDefault:         id == defaultSlug,
			SupportsReasoning: hasReasoning,
			Options:           provider.CloneOptionDescriptors(descriptors),
		})
	}

	if modelOpt != nil {
		cur := strings.TrimSpace(modelOpt.CurrentStringValue())
		if cur != "" && !strings.EqualFold(cur, DefaultModelSentinel) {
			defaultSlug = cur
		}
		for _, ch := range modelOpt.SelectChoices() {
			appendEntry(ch.Value, ch.Name, ch.Description)
		}
	} else if models != nil && len(models.AvailableModels) > 0 {
		defaultSlug = provider.NormalizeModelSlug(models.CurrentModelID)
		for _, m := range models.AvailableModels {
			appendEntry(m.ModelID, m.Name, m.Description)
		}
	}

	merged := provider.MergeModelCatalog(discovered, nil, configured)
	if len(discovered) == 0 && len(descriptors) > 0 {
		for i := range merged {
			merged[i].SupportsReasoning = hasReasoning
			merged[i].Options = provider.CloneOptionDescriptors(descriptors)
		}
	}
	return merged, defaultSlug
}

func (a *Adapter) discoverSessionCustomAgents(workdir string) []customAgentDefinition {
	p := a.profile()
	if p.customAgents == customAgentsNone {
		return nil
	}
	return discoverCustomAgents(p.customAgents, a.cfg.HomeDir, cmp.Or(strings.TrimSpace(workdir), strings.TrimSpace(a.cfg.Workdir)))
}

func (a *Adapter) withCustomAgentOptions(configOptions []SessionConfigOption, workdir string) []SessionConfigOption {
	agents := a.discoverSessionCustomAgents(workdir)
	if len(agents) == 0 {
		return configOptions
	}
	return mergeCustomAgentConfigOption(configOptions, agents)
}

func (a *Adapter) cacheDiscoveredCatalog(configOptions []SessionConfigOption, models *SessionModelState, workdir string) {
	mergedOpts := a.withCustomAgentOptions(a.profile().visibleOptions(configOptions), workdir)
	built, defSlug := buildModelsFromACP(mergedOpts, models, nil)
	if len(built) == 0 {
		return
	}
	a.catalogMu.Lock()
	a.discoveredModels = built
	a.discoveredDefault = defSlug
	a.hasDiscovered = true
	a.catalogMu.Unlock()
}

func (a *Adapter) cachedModelsAndDefault() ([]provider.ModelInfo, string) {
	a.catalogMu.RLock()
	hasDiscovered, discovered, discoveredDef := a.hasDiscovered, a.discoveredModels, a.discoveredDefault
	a.catalogMu.RUnlock()

	var primary []provider.ModelInfo
	if hasDiscovered {
		primary = discovered
	}
	merged := provider.MergeModelCatalog(primary, nil, a.cfg.Models)
	if !hasDiscovered && a.profile().customAgents != customAgentsNone && len(merged) > 0 {
		opts := a.withCustomAgentOptions(nil, a.cfg.Workdir)
		if _, descriptors, _ := mapACPConfigOptions(opts); len(descriptors) > 0 {
			for i := range merged {
				if len(merged[i].Options) == 0 {
					merged[i].Options = provider.CloneOptionDescriptors(descriptors)
				}
			}
		}
	}
	defModel := provider.NormalizeModelSlug(a.cfg.DefaultModel)
	if defModel == "" {
		defModel = provider.ResolveDefaultModel(merged, discoveredDef)
	}
	return merged, defModel
}

type liveProbeOutcome struct {
	initResp *InitializeResponse
	caps     AgentCapabilities
}

func (a *Adapter) runLiveSessionProbe(ctx context.Context) (liveProbeOutcome, error) {
	cwd := strings.TrimSpace(a.cfg.Workdir)
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}

	resolvedEnv, err := provider.ResolveEnvMap(ctx, a.cfg.Env, a.cfg.RevealSecret)
	if err != nil {
		return liveProbeOutcome{}, err
	}

	tr, err := SpawnTransport(ctx, ProcessSpec{
		Command: a.cfg.Command,
		Args:    a.cfg.Args,
		Cwd:     cwd,
		Env:     resolvedEnv,
	})
	if err != nil {
		return liveProbeOutcome{}, err
	}

	client := NewClient(tr, ClientOptions{
		ClientInfo: Implementation{Name: "xocode", Version: "0.1.0"},
	})
	client.Start()
	defer func() { _ = client.Close() }()

	initResp, err := a.handshake(ctx, client)
	if err != nil {
		return liveProbeOutcome{initResp: initResp}, err
	}
	caps := client.AgentCapabilities()
	a.cacheDiscoveredCapabilities(caps)

	resp, err := client.NewSession(ctx, cwd, nil)
	if err != nil {
		return liveProbeOutcome{initResp: initResp, caps: caps}, err
	}

	a.cacheDiscoveredCatalog(client.CurrentConfigOptions(), client.CurrentModels(), a.cfg.Workdir)
	a.cacheModelSwitchSupport(client.SupportsModelSwitching())
	a.cacheDiscoveredSessionFeatures(
		hasNativePlanMode(client.CurrentModes(), client.CurrentConfigOptions(), a.profile().modeOption),
		hasCompactCommand(client.AvailableCommands()),
	)

	if caps.SessionCapabilities != nil && resp.SessionID != "" {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		if caps.SessionCapabilities.Delete != nil {
			_ = tr.Call(closeCtx, MethodSessionDelete, map[string]string{"sessionId": resp.SessionID}, nil)
		} else if caps.SessionCapabilities.Close != nil {
			_ = tr.Call(closeCtx, MethodSessionClose, map[string]string{"sessionId": resp.SessionID}, nil)
		}
		closeCancel()
	}
	return liveProbeOutcome{initResp: initResp, caps: caps}, nil
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	discoverCtx, cancel := provider.WithDefaultTimeout(ctx, discoverDefaultTimeout)
	defer cancel()

	fallback := func() provider.ModelCatalog {
		models, defModel := a.cachedModelsAndDefault()
		return provider.ModelCatalog{Models: models, DefaultModel: defModel, Source: "fallback"}
	}

	if _, err := a.runLiveSessionProbe(discoverCtx); err != nil {
		return fallback(), nil
	}

	models, defModel := a.cachedModelsAndDefault()
	return provider.ModelCatalog{Models: models, DefaultModel: defModel, Source: "live"}, nil
}
