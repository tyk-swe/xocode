package acp

import (
	"slices"

	"github.com/tyk-swe/xocode/internal/domain"
)

type agentMode struct {
	runtime domain.RuntimeMode
	id      string
}

type customAgentsSource string

const (
	customAgentsNone    customAgentsSource = ""
	customAgentsKiro    customAgentsSource = "kiro"
	customAgentsCopilot customAgentsSource = "copilot"
)

type profile struct {
	modeOption             string
	modeFlag               string
	fullAccessFlag         string
	modes                  []agentMode
	noTools                bool
	supportsPlanMode       bool
	canCompactContext      bool
	supportsActiveSteering bool
	customAgents           customAgentsSource
}

var profiles = map[domain.ProviderDriverKind]profile{
	domain.DriverFx: {modeOption: "mode", modeFlag: "--permission-mode", modes: []agentMode{
		{domain.RuntimeModeApprovalRequired, "ask"},
		{domain.RuntimeModeAuto, "auto"},
		{domain.RuntimeModeFullAccess, "full-access"},
	}},
	domain.DriverAntigravity: {modeOption: "mode", fullAccessFlag: "--dangerously-skip-permissions", modes: []agentMode{
		{domain.RuntimeModeApprovalRequired, "default"},
		{domain.RuntimeModeAutoAcceptEdits, "accept-edits"},
		{domain.RuntimeModeFullAccess, "default"},
	}},
	domain.DriverPi: {noTools: true, modes: []agentMode{
		{domain.RuntimeModeFullAccess, ""},
	}},
	domain.DriverOpenCode: {
		supportsPlanMode:       true,
		canCompactContext:      true,
		supportsActiveSteering: true,
	},
	domain.DriverKiro: {
		supportsPlanMode:       true,
		canCompactContext:      true,
		supportsActiveSteering: true,
		customAgents:           customAgentsKiro,
	},
	domain.DriverCopilot: {
		supportsPlanMode:       true,
		canCompactContext:      true,
		supportsActiveSteering: false,
		customAgents:           customAgentsCopilot,
	},
}

func (p profile) interactionModes() []domain.InteractionMode {
	if p.supportsPlanMode {
		return []domain.InteractionMode{domain.InteractionModeDefault, domain.InteractionModePlan}
	}
	return []domain.InteractionMode{domain.InteractionModeDefault}
}

func (p profile) runtimeModes() []domain.RuntimeMode {
	if len(p.modes) == 0 {
		return []domain.RuntimeMode{
			domain.RuntimeModeApprovalRequired,
			domain.RuntimeModeAutoAcceptEdits,
			domain.RuntimeModeAuto,
			domain.RuntimeModeFullAccess,
		}
	}
	modes := make([]domain.RuntimeMode, len(p.modes))
	for i, m := range p.modes {
		modes[i] = m.runtime
	}
	return modes
}

func (p profile) enforcement() domain.RuntimePolicyEnforcement {
	if p.modeOption == "" {
		return domain.RuntimePolicyClientBoundary
	}
	return domain.RuntimePolicyNative
}

func (p profile) agentModeFor(mode domain.RuntimeMode) (string, bool) {
	i := slices.IndexFunc(p.modes, func(m agentMode) bool { return m.runtime == mode })
	if i < 0 {
		return "", false
	}
	return p.modes[i].id, true
}

func (p profile) launchArgs(args []string, mode domain.RuntimeMode) []string {
	if mode == domain.RuntimeModeFullAccess && p.fullAccessFlag != "" {
		return slices.Concat(args, []string{p.fullAccessFlag})
	}
	agentMode, ok := p.agentModeFor(mode)
	if p.modeFlag == "" || !ok {
		return args
	}
	return slices.Concat(args, []string{p.modeFlag, agentMode})
}

func (p profile) visibleOptions(opts []SessionConfigOption) []SessionConfigOption {
	if p.modeOption == "" {
		return opts
	}
	return slices.DeleteFunc(slices.Clone(opts), func(o SessionConfigOption) bool { return o.EffectiveID() == p.modeOption })
}
