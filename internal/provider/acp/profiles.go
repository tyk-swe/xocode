package acp

import (
	"slices"

	"github.com/tyk-swe/xocode/internal/domain"
)

type agentMode struct {
	runtime domain.RuntimeMode
	id      string
}

type profile struct {
	modeOption string
	modes      []agentMode
}

var profiles = map[domain.ProviderDriverKind]profile{
	domain.DriverFx: {modeOption: "mode", modes: []agentMode{
		{domain.RuntimeModeApprovalRequired, "ask"},
		{domain.RuntimeModeAuto, "auto"},
		{domain.RuntimeModeFullAccess, "full-access"},
	}},
	domain.DriverAntigravity: {modeOption: "mode", modes: []agentMode{
		{domain.RuntimeModeApprovalRequired, "default"},
		{domain.RuntimeModeAutoAcceptEdits, "auto_edit"},
		{domain.RuntimeModeFullAccess, "yolo"},
	}},
}

func (p profile) runtimeModes() []domain.RuntimeMode {
	if len(p.modes) == 0 {
		return []domain.RuntimeMode{domain.RuntimeModeApprovalRequired}
	}
	modes := make([]domain.RuntimeMode, len(p.modes))
	for i, m := range p.modes {
		modes[i] = m.runtime
	}
	return modes
}

func (p profile) agentModeFor(mode domain.RuntimeMode) (string, bool) {
	i := slices.IndexFunc(p.modes, func(m agentMode) bool { return m.runtime == mode })
	if i < 0 {
		return "", false
	}
	return p.modes[i].id, true
}

func (p profile) visibleOptions(opts []SessionConfigOption) []SessionConfigOption {
	if p.modeOption == "" {
		return opts
	}
	return slices.DeleteFunc(slices.Clone(opts), func(o SessionConfigOption) bool { return o.EffectiveID() == p.modeOption })
}
