package acp

import (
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
			if label == "" {
				label = "Reasoning Effort"
			}
			role = "reasoning"
			hasReasoning = true
		case "mode":
			if id == "" {
				id = "mode"
			}
			if label == "" {
				label = "Mode"
			}
			role = "mode"
		default:
			if id == "" {
				continue
			}
			if label == "" {
				label = id
			}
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
				chLabel := strings.TrimSpace(ch.Name)
				if chLabel == "" {
					chLabel = val
				}
				choices = append(choices, provider.ModelOptionChoice{
					ID:          val,
					Label:       chLabel,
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

func cloneDescriptors(in []provider.ModelOptionDescriptor) []provider.ModelOptionDescriptor {
	if len(in) == 0 {
		return nil
	}
	out := make([]provider.ModelOptionDescriptor, len(in))
	for i, d := range in {
		cp := d
		if len(d.Choices) > 0 {
			cp.Choices = append([]provider.ModelOptionChoice(nil), d.Choices...)
		}
		out[i] = cp
	}
	return out
}

func buildModelsFromACP(configOptions []SessionConfigOption, models *SessionModelState, configured []string) ([]provider.ModelInfo, string) {
	modelOpt, descriptors, hasReasoning := mapACPConfigOptions(configOptions)
	var discovered []provider.ModelInfo
	var defaultSlug string

	if modelOpt != nil {
		cur := strings.TrimSpace(modelOpt.CurrentStringValue())
		if cur != "" && !strings.EqualFold(cur, DefaultModelSentinel) {
			defaultSlug = cur
		}
		for _, ch := range modelOpt.SelectChoices() {
			id := provider.NormalizeModelSlug(ch.Value)
			if id == "" {
				continue
			}
			name := strings.TrimSpace(ch.Name)
			if name == "" {
				name = id
			}
			discovered = append(discovered, provider.ModelInfo{
				ID:                id,
				DisplayName:       name,
				Description:       derefString(ch.Description),
				IsDefault:         id == defaultSlug,
				SupportsReasoning: hasReasoning,
				Options:           cloneDescriptors(descriptors),
			})
		}
	} else if models != nil && len(models.AvailableModels) > 0 {
		cur := provider.NormalizeModelSlug(models.CurrentModelID)
		defaultSlug = cur
		for _, m := range models.AvailableModels {
			id := provider.NormalizeModelSlug(m.ModelID)
			if id == "" {
				continue
			}
			name := strings.TrimSpace(m.Name)
			if name == "" {
				name = id
			}
			discovered = append(discovered, provider.ModelInfo{
				ID:                id,
				DisplayName:       name,
				Description:       derefString(m.Description),
				IsDefault:         id == defaultSlug,
				SupportsReasoning: hasReasoning,
				Options:           cloneDescriptors(descriptors),
			})
		}
	}

	merged := provider.MergeModelCatalog(discovered, nil, configured)
	if len(discovered) == 0 && len(descriptors) > 0 {
		for i := range merged {
			merged[i].SupportsReasoning = hasReasoning
			merged[i].Options = cloneDescriptors(descriptors)
		}
	}
	return merged, defaultSlug
}

func (a *Adapter) cacheDiscoveredCatalog(configOptions []SessionConfigOption, models *SessionModelState) {
	built, defSlug := buildModelsFromACP(configOptions, models, nil)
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
	hasDiscovered := a.hasDiscovered
	discovered := a.discoveredModels
	discoveredDef := a.discoveredDefault
	a.catalogMu.RUnlock()

	var merged []provider.ModelInfo
	if hasDiscovered {
		merged = provider.MergeModelCatalog(discovered, nil, a.cfg.Models)
	} else {
		merged = provider.MergeModelCatalog(nil, nil, a.cfg.Models)
	}

	defModel := provider.NormalizeModelSlug(a.cfg.DefaultModel)
	if defModel == "" {
		defModel = provider.ResolveDefaultModel(merged, discoveredDef)
	}
	return merged, defModel
}

func (a *Adapter) DiscoverModels(ctx context.Context) (provider.ModelCatalog, error) {
	discoverCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		discoverCtx, cancel = context.WithTimeout(ctx, discoverDefaultTimeout)
		defer cancel()
	}

	fallback := func() provider.ModelCatalog {
		models, defModel := a.cachedModelsAndDefault()
		return provider.ModelCatalog{
			Models:       models,
			DefaultModel: defModel,
			Source:       "fallback",
		}
	}

	cwd := strings.TrimSpace(a.cfg.Workdir)
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}

	tr, err := SpawnTransport(discoverCtx, ProcessSpec{
		Command: a.cfg.Command,
		Args:    a.cfg.Args,
		Cwd:     cwd,
		Env:     a.cfg.Env,
	})
	if err != nil {
		return fallback(), nil
	}

	client := NewClient(tr, ClientOptions{
		ClientInfo: Implementation{Name: "xocode", Version: "0.1.0"},
	})
	client.Start()
	defer func() { _ = client.Close() }()

	if _, err := client.Initialize(discoverCtx); err != nil {
		return fallback(), nil
	}
	resp, err := client.NewSession(discoverCtx, cwd, nil)
	if err != nil {
		return fallback(), nil
	}

	cfgOpts := client.CurrentConfigOptions()
	modelState := client.CurrentModels()
	a.cacheDiscoveredCatalog(cfgOpts, modelState)

	caps := client.AgentCapabilities()
	if caps.SessionCapabilities != nil && resp.SessionID != "" {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		if caps.SessionCapabilities.Delete != nil {
			_ = tr.Call(closeCtx, MethodSessionDelete, map[string]string{"sessionId": resp.SessionID}, nil)
		} else if caps.SessionCapabilities.Close != nil {
			_ = tr.Call(closeCtx, MethodSessionClose, map[string]string{"sessionId": resp.SessionID}, nil)
		}
		closeCancel()
	}

	models, defModel := a.cachedModelsAndDefault()
	return provider.ModelCatalog{
		Models:       models,
		DefaultModel: defModel,
		Source:       "live",
	}, nil
}
