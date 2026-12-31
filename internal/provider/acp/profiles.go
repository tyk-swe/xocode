package acp

import (
	"context"
	"fmt"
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
	modeOption     string
	modeFlag       string
	fullAccessFlag string
	modes          []agentMode
	noTools        bool
	customAgents   customAgentsSource
	policyAnswers  bool
}

var profiles = map[domain.ProviderDriverKind]profile{
	domain.DriverCursor: {
		modeOption:     "mode",
		modeFlag:       "--mode",
		fullAccessFlag: "--force",
		modes: []agentMode{
			{domain.RuntimeModeApprovalRequired, "ask"},
			{domain.RuntimeModeAuto, "agent"},
			{domain.RuntimeModeFullAccess, "agent"},
		},
	},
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
	domain.DriverOpenCode: {},
	domain.DriverKiro: {modeOption: "autopilot", policyAnswers: true, customAgents: customAgentsKiro, modes: []agentMode{
		{domain.RuntimeModeApprovalRequired, "off"},
		{domain.RuntimeModeFullAccess, "on"},
	}},
	domain.DriverCopilot: {
		customAgents: customAgentsCopilot,
	},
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

func (p profile) applyTextGenerationMode(ctx context.Context, client *Client, sessionID string) error {
	if !p.policyAnswers {
		return nil
	}
	mode, ok := p.agentModeFor(domain.RuntimeModeApprovalRequired)
	if !ok {
		return nil
	}
	opts := client.CurrentConfigOptions()
	if !slices.ContainsFunc(opts, func(o SessionConfigOption) bool { return o.EffectiveID() == p.modeOption }) {
		return fmt.Errorf("agent does not offer the %q option that keeps it from running tools", p.modeOption)
	}
	return client.SetConfigOption(ctx, sessionID, p.modeOption, mode)
}

func (p profile) answersByPolicy() bool {
	return len(p.modes) == 0 || p.policyAnswers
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
