package mcpserver

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
)

const maxBatchThreads = 20

type capabilitiesInput struct {
	Search  string `json:"search,omitempty" jsonschema:"Match all words across provider, model ID, label and aliases."`
	Refresh bool   `json:"refresh,omitempty" jsonschema:"Recheck installed providers and discover available models before searching."`
}

type capabilityModelOption struct {
	ID      string                   `json:"id"`
	Kind    provider.ModelOptionKind `json:"kind"`
	Role    string                   `json:"role,omitempty"`
	Values  []any                    `json:"values"`
	Default any                      `json:"default,omitempty"`
}

type capabilityModel struct {
	ID            string                  `json:"id"`
	Label         string                  `json:"label,omitempty"`
	Options       []capabilityModelOption `json:"options,omitempty"`
	Favorite      bool                    `json:"favorite,omitempty"`
	Default       bool                    `json:"default,omitempty"`
	Legacy        bool                    `json:"legacy,omitempty"`
	ContextWindow int                     `json:"contextWindow,omitempty"`
}

type providerCapability struct {
	ProviderInstanceID           domain.ProviderInstanceID `json:"providerInstanceId"`
	DriverKind                   domain.ProviderDriverKind `json:"driverKind"`
	DisplayName                  string                    `json:"displayName,omitempty"`
	Models                       []capabilityModel         `json:"models"`
	OmittedModels                int                       `json:"omittedModels,omitempty"`
	RuntimeModes                 []domain.RuntimeMode      `json:"runtimeModes,omitempty"`
	InteractionModes             []domain.InteractionMode  `json:"interactionModes,omitempty"`
	SupportsMCPTools             bool                      `json:"supportsMcpTools"`
	CanRunChildTask              bool                      `json:"canRunChildTask"`
	CanRunCrossProviderChildTask bool                      `json:"canRunCrossProviderChildTask"`
	Constraints                  []string                  `json:"constraints"`
}

type capabilitiesFeatures struct {
	AppOwnedSubagents     bool `json:"appOwnedSubagents"`
	AsyncPolling          bool `json:"asyncPolling"`
	Cancellation          bool `json:"cancellation"`
	BatchThreadCreation   bool `json:"batchThreadCreation"`
	ThreadManagement      bool `json:"threadManagement"`
	IncrementalThreadRead bool `json:"incrementalThreadRead"`
	ScheduledTasks        bool `json:"scheduledTasks"`
	HostWrites            bool `json:"hostWrites"`
	PullRequests          bool `json:"pullRequests"`
	Issues                bool `json:"issues"`
	Attachments           bool `json:"attachments"`
	BackgroundWait        bool `json:"backgroundWait"`
	MaxRunningTasks       int  `json:"maxRunningTasks"`
	RunningTasks          int  `json:"runningTasks"`
	MaxBatchThreads       int  `json:"maxBatchThreads"`
}

type capabilitiesOutput struct {
	ParentThreadID              *domain.ThreadID           `json:"parentThreadId"`
	InheritedProviderInstanceID *domain.ProviderInstanceID `json:"inheritedProviderInstanceId"`
	InheritedOptions            map[string]any             `json:"inheritedOptions,omitempty"`
	InheritedModel              *string                    `json:"inheritedModel"`
	RuntimeMode                 domain.RuntimeMode         `json:"runtimeMode"`
	InteractionMode             domain.InteractionMode     `json:"interactionMode"`
	Providers                   []providerCapability       `json:"providers"`
	Features                    capabilitiesFeatures       `json:"features"`
}

func (b *toolkitBuilder) handleCapabilities(ctx context.Context, input capabilitiesInput) (capabilitiesOutput, error) {
	var proj domain.ThreadProjection
	var parentID *domain.ThreadID
	var inheritedProvider *domain.ProviderInstanceID
	var inheritedModel *string
	if b.scope.ThreadID != "" {
		var err error
		proj, err = b.projection(ctx, b.scope.ThreadID)
		if err != nil {
			return capabilitiesOutput{}, err
		}
		tid := proj.Thread.ID
		pid := proj.Thread.ProviderInstanceID
		model := proj.Thread.ModelSelection.Model
		parentID = &tid
		inheritedProvider = &pid
		inheritedModel = &model
	} else {
		proj = domain.ThreadProjection{Thread: b.scope.externalCallerThread()}
		if b.backend.Config != nil {
			sel := b.backend.Config().DefaultModelSelection()
			proj.Thread.ProviderInstanceID = sel.InstanceID
			proj.Thread.ModelSelection = sel
			if sel.InstanceID != "" {
				pid := sel.InstanceID
				inheritedProvider = &pid
			}
			if sel.Model != "" {
				model := sel.Model
				inheritedModel = &model
			}
		}
	}
	favorites, err := b.backend.Store.Favorites().List(ctx)
	if err != nil {
		return capabilitiesOutput{}, mapOrchestratorError(err)
	}
	load := b.backend.Providers
	if input.Refresh && b.backend.RefreshProviders != nil {
		load = b.backend.RefreshProviders
	}
	terms := strings.Fields(strings.ToLower(input.Search))
	providers := []providerCapability{}
	if load != nil {
		for _, probe := range load(ctx) {
			capItem := describeProviderCap(probe, terms, proj, b.scope.IsSubagent, favorites)
			if len(terms) == 0 || len(capItem.Models) > 0 || matchesCatalog(terms, probe, provider.ModelInfo{}) {
				providers = append(providers, capItem)
			}
		}
	}
	slices.SortFunc(providers, func(a, b providerCapability) int {
		return cmp.Compare(a.ProviderInstanceID, b.ProviderInstanceID)
	})
	isThread := b.scope.ThreadID != ""
	return capabilitiesOutput{
		ParentThreadID:              parentID,
		InheritedProviderInstanceID: inheritedProvider,
		InheritedModel:              inheritedModel,
		InheritedOptions:            proj.Thread.ModelSelection.Options,
		RuntimeMode:                 proj.Thread.RuntimeMode,
		InteractionMode:             proj.Thread.InteractionMode,
		Providers:                   providers,
		Features: capabilitiesFeatures{
			AppOwnedSubagents:     isThread && !b.scope.IsSubagent,
			AsyncPolling:          true,
			Cancellation:          true,
			BatchThreadCreation:   isThread && !b.scope.IsSubagent,
			ThreadManagement:      true,
			IncrementalThreadRead: true,
			ScheduledTasks:        b.backend.Scheduler != nil && !b.scope.IsSubagent,
			MaxBatchThreads:       maxBatchThreads,
			MaxRunningTasks:       orchestrator.MaxRunningDelegatedTasks,
			RunningTasks:          len(proj.RunningTasks()),
			HostWrites:            hasHostAccess(proj.Thread),
			PullRequests:          b.scope.ForgeAvailable,
			Issues:                b.scope.ForgeAvailable || b.scope.IssueTracker,
			BackgroundWait:        b.scope.BackgroundWait,
			Attachments:           isThread && b.backend.Attachments != nil,
		},
	}, nil
}

func matchesCatalog(terms []string, probe provider.ProbeResult, model provider.ModelInfo) bool {
	haystack := strings.ToLower(strings.Join([]string{string(probe.InstanceID), string(probe.Driver), probe.DisplayName, model.ID, model.DisplayName, strings.Join(model.Aliases, " ")}, " "))
	for _, term := range terms {
		if !strings.Contains(haystack, term) {
			return false
		}
	}
	return true
}

func describeProviderCap(probe provider.ProbeResult, terms []string, proj domain.ThreadProjection, child bool, favorites []domain.ModelRef) providerCapability {
	const shortList = 8
	thread := proj.Thread
	models := make([]capabilityModel, 0, min(len(probe.Models), shortList))
	omitted := 0
	for _, m := range probe.Models {
		favorite := slices.Contains(favorites, domain.ModelRef{InstanceID: probe.InstanceID, Model: m.ID})
		isDefault := m.IsDefault || m.ID == probe.DefaultModel
		current := probe.InstanceID == thread.ProviderInstanceID && m.ID == thread.ModelSelection.Model
		if len(terms) > 0 {
			if !matchesCatalog(terms, probe, m) {
				continue
			}
		} else if !isDefault && !current && !favorite && !m.IsCustom && (len(models) >= shortList || m.IsLegacy) {
			omitted++
			continue
		}
		cm := capabilityModel{ID: m.ID, Favorite: favorite, Default: isDefault, Legacy: m.IsLegacy, ContextWindow: m.ContextWindow}
		if m.DisplayName != "" && m.DisplayName != m.ID {
			cm.Label = m.DisplayName
		}
		for _, opt := range m.Options {
			if opt.Role == provider.ModelOptionRoleMode && !hasHostAccess(thread) {
				continue
			}
			vals := make([]any, 0, len(opt.Choices))
			var def any
			for _, ch := range opt.Choices {
				vals = append(vals, ch.ID)
				if ch.IsDefault {
					def = ch.ID
				}
			}
			if opt.Kind == provider.ModelOptionBoolean {
				vals = []any{false, true}
				def = opt.DefaultBool
			}
			cm.Options = append(cm.Options, capabilityModelOption{ID: opt.ID, Kind: opt.Kind, Role: opt.Role, Values: vals, Default: def})
		}
		models = append(models, cm)
	}
	modes := slices.DeleteFunc([]domain.RuntimeMode{
		domain.RuntimeModeApprovalRequired,
		domain.RuntimeModeAutoAcceptEdits,
		domain.RuntimeModeAuto,
		domain.RuntimeModeFullAccess,
	}, func(mode domain.RuntimeMode) bool {
		return !probe.Capabilities.SupportsRuntimeMode(mode) || domain.IsRuntimeModeAbove(mode, thread.RuntimeMode)
	})
	interactions := slices.DeleteFunc([]domain.InteractionMode{domain.InteractionModeDefault, domain.InteractionModePlan}, func(mode domain.InteractionMode) bool {
		return !probe.Capabilities.SupportsInteractionMode(mode) || thread.InteractionMode == domain.InteractionModePlan && mode != domain.InteractionModePlan
	})
	constraints := []string{}
	if !probe.Available {
		constraints = append(constraints, "Provider unavailable. Check its setup and refresh the catalog.")
	}
	if len(modes) == 0 || len(interactions) == 0 {
		constraints = append(constraints, "The provider has no compatible mode within this thread's permissions.")
	}
	if child {
		constraints = append(constraints, "Delegated children cannot delegate further work.")
	} else if len(proj.RunningTasks()) >= orchestrator.MaxRunningDelegatedTasks {
		constraints = append(constraints, "The thread has reached its limit of running tasks.")
	}

	return providerCapability{
		ProviderInstanceID:           probe.InstanceID,
		DriverKind:                   probe.Driver,
		DisplayName:                  probe.DisplayName,
		Models:                       models,
		RuntimeModes:                 modes,
		InteractionModes:             interactions,
		OmittedModels:                omitted,
		SupportsMCPTools:             probe.Capabilities.Tools.SupportsMCPTools,
		CanRunChildTask:              len(constraints) == 0,
		CanRunCrossProviderChildTask: len(constraints) == 0,
		Constraints:                  constraints,
	}
}
