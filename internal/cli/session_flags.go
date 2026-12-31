package cli

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/domain"
)

type DraftOverrides struct {
	Scratch         bool
	ProviderID      domain.ProviderInstanceID
	Model           string
	Options         map[string]any
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	Worktree        *bool
	Branch          string
	BaseRef         string
	AdditionalDirs  []string
}

type sessionLaunchFlags struct {
	provider    string
	models      []string
	effort      string
	fast        bool
	mode        string
	interaction string
	useWorktree bool
	branch      string
	baseBranch  string
	scratch     bool
	attach      []string
	addDirs     []string
}

var sessionLaunchFlagNames = []string{
	"provider",
	"model",
	"effort",
	"fast",
	"permissions",
	"mode",
	"interaction",
	"worktree",
	"branch",
	"base",
	"scratch",
	"attach",
	"add-dir",
}

func (f *sessionLaunchFlags) bind(cmd *cobra.Command, st *rootState) {
	flags := cmd.Flags()
	flags.BoolVar(&f.scratch, "scratch", false, "Start in a private scratch directory")
	flags.StringVar(&f.provider, "provider", "", "Provider instance ID (e.g. claude, codex, or custom ACP ID)")
	flags.StringArrayVarP(&f.models, "model", "m", nil, "Model ID to use for the thread (on thread start, repeat as [provider/]model for one worktree thread per model)")
	flags.StringVar(&f.effort, "effort", "", "Reasoning effort level (none, minimal, low, medium, high, xhigh, max, ultra, ultrathink)")
	flags.BoolVar(&f.fast, "fast", false, "Enable fast mode / priority service tier when supported")
	flags.StringVar(&f.mode, "permissions", "", "Permissions / runtime_mode ("+domain.ValidRuntimeModesDescription()+")")
	flags.StringVar(&f.mode, "mode", "", "Alias for --permissions (runtime_mode: "+domain.ValidRuntimeModesDescription()+")")
	cmd.MarkFlagsMutuallyExclusive("permissions", "mode")
	flags.StringVar(&f.interaction, "interaction", "", "Interaction mode / interaction_mode ("+domain.ValidInteractionModesDescription()+")")
	flags.BoolVar(&f.useWorktree, "worktree", false, "Isolate thread in a dedicated Git worktree")
	flags.StringVar(&f.branch, "branch", "", "Branch name when creating a worktree")
	flags.StringVar(&f.baseBranch, "base", "", "Base Git ref when creating a worktree")
	flags.StringArrayVar(&f.attach, "attach", nil, "Attach an image or file to the initial prompt (repeatable)")
	flags.StringArrayVar(&f.addDirs, "add-dir", nil, "Grant the thread access to an additional directory (repeatable)")
	_ = cmd.RegisterFlagCompletionFunc("provider", st.completeProviderFlag)
	_ = cmd.RegisterFlagCompletionFunc("model", st.completeModelFlag)
	_ = cmd.RegisterFlagCompletionFunc("effort", completeEffortFlag)
	_ = cmd.RegisterFlagCompletionFunc("permissions", completeRuntimeModeFlag)
	_ = cmd.RegisterFlagCompletionFunc("mode", completeRuntimeModeFlag)
	_ = cmd.RegisterFlagCompletionFunc("interaction", completeInteractionModeFlag)
	_ = cmd.RegisterFlagCompletionFunc("add-dir", completeDirectoryFlag)
}

func (f *sessionLaunchFlags) anyChanged(cmd *cobra.Command) bool {
	flags := cmd.Flags()
	for _, name := range sessionLaunchFlagNames {
		if flags.Changed(name) {
			return true
		}
	}
	return false
}

type resolvedSessionLaunch struct {
	Scratch         bool
	Models          []string
	ModelSelection  domain.ModelSelection
	RuntimeMode     domain.RuntimeMode
	InteractionMode domain.InteractionMode
	Worktree        *bool
	Branch          string
	BaseRef         string
	Attach          []string
	AddDirs         []string
}

func (f *sessionLaunchFlags) resolve(cmd *cobra.Command) (resolvedSessionLaunch, error) {
	effort, err := domain.NormalizeEffort(f.effort)
	if err != nil {
		return resolvedSessionLaunch{}, err
	}

	branch := strings.TrimSpace(f.branch)
	baseBranch := strings.TrimSpace(f.baseBranch)
	worktreeChanged := cmd.Flags().Changed("worktree")
	if worktreeChanged && !f.useWorktree && (branch != "" || baseBranch != "") {
		return resolvedSessionLaunch{}, fmt.Errorf("--branch and --base cannot be used with --worktree=false")
	}
	if f.scratch && ((worktreeChanged && f.useWorktree) || branch != "" || baseBranch != "") {
		return resolvedSessionLaunch{}, fmt.Errorf("--scratch cannot be used with --worktree, --branch, or --base")
	}

	var runtimeMode domain.RuntimeMode
	if strings.TrimSpace(f.mode) != "" {
		parsed, err := domain.ParseRuntimeMode(f.mode)
		if err != nil {
			return resolvedSessionLaunch{}, err
		}
		runtimeMode = parsed
	}

	var interactionMode domain.InteractionMode
	if strings.TrimSpace(f.interaction) != "" {
		parsed, err := domain.ParseInteractionMode(f.interaction)
		if err != nil {
			return resolvedSessionLaunch{}, err
		}
		interactionMode = parsed
	}

	var worktree *bool
	if worktreeChanged {
		v := f.useWorktree
		worktree = &v
	}

	var model string
	var models []string
	for _, raw := range f.models {
		model = strings.TrimSpace(raw)
		if model != "" && !slices.Contains(models, model) {
			models = append(models, model)
		}
	}

	return resolvedSessionLaunch{
		Scratch: f.scratch,
		Models:  models,
		ModelSelection: domain.ModelSelection{
			InstanceID: domain.ProviderInstanceID(strings.TrimSpace(f.provider)),
			Model:      model,
			Options:    modelFlags(cmd, effort, f.fast),
		},
		RuntimeMode:     runtimeMode,
		InteractionMode: interactionMode,
		Worktree:        worktree,
		Branch:          branch,
		BaseRef:         baseBranch,
		Attach:          slices.Clone(f.attach),
		AddDirs:         slices.Clone(f.addDirs),
	}, nil
}

func (r resolvedSessionLaunch) draftOverrides() *DraftOverrides {
	var worktree *bool
	if r.Worktree != nil {
		v := *r.Worktree
		worktree = &v
	}
	var options map[string]any
	if len(r.ModelSelection.Options) > 0 {
		options = maps.Clone(r.ModelSelection.Options)
	}
	return &DraftOverrides{
		Scratch:         r.Scratch,
		ProviderID:      r.ModelSelection.InstanceID,
		Model:           r.ModelSelection.Model,
		Options:         options,
		RuntimeMode:     r.RuntimeMode,
		InteractionMode: r.InteractionMode,
		Worktree:        worktree,
		Branch:          r.Branch,
		BaseRef:         r.BaseRef,
		AdditionalDirs:  slices.Clone(r.AddDirs),
	}
}
