package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
)

type Option func(*cliConfig)

type TUIRequest struct {
	Backend          *client.UI
	HomeDir          string
	InitialProject   domain.ProjectID
	InitialThread    domain.ThreadID
	InitialDraft     *DraftOverrides
	OpenThreadPicker bool
	Version          string
}

type TUIRunner func(ctx context.Context, req TUIRequest) error

type InteractiveCheck func(stdin io.Reader, stdout io.Writer) bool

type cliConfig struct {
	connect          Connector
	hasCustomConnect bool
	stdin            io.Reader
	stdout           io.Writer
	stderr           io.Writer
	tuiRunner        TUIRunner
	interactiveCheck InteractiveCheck
	acpRegistry      acpregistry.Client
	vendorUpgrader   *provider.UpgradeCoordinator
	triageLookPath   TriageLookPath
	triageLauncher   TriageLauncher
}

type Connector func(context.Context, string) (*client.Client, func(), error)

func WithConnector(connect Connector) Option {
	return func(c *cliConfig) {
		c.connect = connect
		c.hasCustomConnect = true
	}
}

func WithStdin(stdin io.Reader) Option {
	return func(c *cliConfig) {
		c.stdin = stdin
	}
}

func WithStreams(stdout, stderr io.Writer) Option {
	return func(c *cliConfig) {
		c.stdout = stdout
		c.stderr = stderr
	}
}

func WithTUIRunner(fn TUIRunner) Option {
	return func(c *cliConfig) {
		c.tuiRunner = fn
	}
}

func WithACPRegistry(client acpregistry.Client) Option {
	return func(c *cliConfig) {
		c.acpRegistry = client
	}
}

func WithVendorUpgrader(coord *provider.UpgradeCoordinator) Option {
	return func(c *cliConfig) {
		c.vendorUpgrader = coord
	}
}

func WithInteractiveCheck(fn InteractiveCheck) Option {
	return func(c *cliConfig) {
		c.interactiveCheck = fn
	}
}

func WithTriageLookPath(fn TriageLookPath) Option {
	return func(c *cliConfig) {
		c.triageLookPath = fn
	}
}

func WithTriageLauncher(fn TriageLauncher) Option {
	return func(c *cliConfig) {
		c.triageLauncher = fn
	}
}

func IsInteractiveTTY(stdin io.Reader, stdout io.Writer) bool {
	return isTerminalFile(stdin) && isTerminalFile(stdout)
}

func isTerminalFile(v any) bool {
	f, ok := v.(uv.File)
	if !ok || f == nil {
		return false
	}
	_, _, err := uv.NewConsole(f, f, nil).GetSize()
	return err == nil
}

type rootState struct {
	cfg     cliConfig
	homeDir string
	envName string
	asJSON  bool
}

func (s *rootState) effectiveHomeDir() (string, error) {
	if strings.TrimSpace(s.homeDir) != "" {
		return filepath.Clean(s.homeDir), nil
	}
	return config.ResolveHomeDir()
}

func (s *rootState) writeJSON(cmd *cobra.Command, v any) error {
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (s *rootState) writeResult(cmd *cobra.Command, payload any, format string, args ...any) error {
	if s.asJSON {
		return s.writeJSON(cmd, payload)
	}
	fmt.Fprintf(cmd.OutOrStdout(), format, args...)
	return nil
}

func (s *rootState) writeStatus(cmd *cobra.Command, quiet bool, format string, args ...any) {
	if s.asJSON || quiet {
		return
	}
	fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...)
}

func providerProbeStatus(enabled, installed, available bool) string {
	switch {
	case !enabled:
		return "disabled"
	case available:
		return "available"
	case installed:
		return "installed (unavailable)"
	default:
		return "missing"
	}
}

func newTabWriter(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
}

func writeList[T any](
	st *rootState,
	cmd *cobra.Command,
	items []T,
	emptyMsg string,
	header string,
	row func(io.Writer, T),
) error {
	if items == nil {
		items = []T{}
	}
	if st.asJSON {
		return st.writeJSON(cmd, items)
	}
	if len(items) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), emptyMsg)
		return nil
	}
	tw := newTabWriter(cmd.OutOrStdout())
	fmt.Fprintln(tw, header)
	for _, item := range items {
		row(tw, item)
	}
	return tw.Flush()
}

func loadProjection(ctx context.Context, a *client.Client, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	proj, found, err := a.GetThread(ctx, threadID)
	if err == nil && !found {
		err = fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, threadID)
	}
	return proj, err
}

func resolveOptionalProjectID(ctx context.Context, a *client.Client, projectFlag string) (domain.ProjectID, error) {
	if strings.TrimSpace(projectFlag) == "" {
		return "", nil
	}
	p, err := a.ResolveProject(ctx, projectFlag)
	if err != nil {
		return "", err
	}
	return p.ID, nil
}

func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func valueOrDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func (s *rootState) isInteractiveTTY() bool {
	if s.cfg.interactiveCheck != nil {
		return s.cfg.interactiveCheck(s.cfg.stdin, s.cfg.stdout)
	}
	_, inFile := s.cfg.stdin.(*os.File)
	_, outFile := s.cfg.stdout.(*os.File)
	if inFile && outFile {
		return IsInteractiveTTY(s.cfg.stdin, s.cfg.stdout)
	}
	return true
}

func hasExplicitPathPrefix(arg string) bool {
	if arg == "." || arg == ".." || arg == "~" || filepath.IsAbs(arg) {
		return true
	}
	for _, prefix := range []string{"./", `.\`, "../", `..\`, "~/", `~\`} {
		if strings.HasPrefix(arg, prefix) {
			return true
		}
	}
	return false
}

func looksLikePath(arg string) bool {
	if hasExplicitPathPrefix(arg) {
		return true
	}
	if strings.ContainsAny(arg, " \t\r\n") {
		return false
	}
	return strings.ContainsAny(arg, `/\`)
}

func validateLaunchProvider(ctx context.Context, backend *client.UI, providerID domain.ProviderInstanceID) error {
	if providerID == "" {
		return nil
	}
	providers, err := backend.ListProviders(ctx)
	if err != nil {
		return err
	}
	configured := make([]string, 0, len(providers))
	for _, p := range providers {
		if p.InstanceID == providerID {
			return nil
		}
		configured = append(configured, string(p.InstanceID))
	}
	slices.Sort(configured)
	if len(configured) == 0 {
		return fmt.Errorf("unknown provider %q (no providers configured)", providerID)
	}
	return fmt.Errorf("unknown provider %q (available providers: %s)", providerID, strings.Join(configured, ", "))
}

func unknownCommandError(cmd *cobra.Command, arg string) error {
	if suggestions := cmd.SuggestionsFor(arg); len(suggestions) > 0 {
		return fmt.Errorf("unknown command %q for %q\n\nDid you mean this?\n\t%s\n\nRun '%s --help' for usage",
			arg, cmd.CommandPath(), strings.Join(suggestions, "\n\t"), cmd.CommandPath())
	}
	return fmt.Errorf("unknown command %q for %q (run '%s --help' for usage)", arg, cmd.CommandPath(), cmd.CommandPath())
}

func usageError(cmd *cobra.Command, err error) error {
	return fmt.Errorf("%w\nUsage: %s\nRun '%s --help' for details", err, cmd.UseLine(), cmd.CommandPath())
}

func configureSubcommands(parent *cobra.Command) {
	for _, cmd := range parent.Commands() {
		if !cmd.Runnable() && cmd.HasSubCommands() {
			cmd.Args = nil
			cmd.SuggestionsMinimumDistance = parent.SuggestionsMinimumDistance
			cmd.RunE = func(cmd *cobra.Command, args []string) error {
				if len(args) > 0 {
					return unknownCommandError(cmd, args[0])
				}
				return cmd.Help()
			}
		} else if validate := cmd.Args; validate != nil {
			cmd.Args = func(cmd *cobra.Command, args []string) error {
				if err := validate(cmd, args); err != nil {
					return usageError(cmd, err)
				}
				return nil
			}
		}
		configureSubcommands(cmd)
	}
}

func (s *rootState) ensureInteractiveTUI() error {
	if s.cfg.tuiRunner == nil {
		return fmt.Errorf("interactive TUI runner is not configured")
	}
	if !s.isInteractiveTTY() {
		return fmt.Errorf("interactive TUI requires a terminal (run `xocode --help` for CLI commands or `xocode thread start` to run non-interactively)")
	}
	return nil
}

func isExistingOrPathLike(arg string) bool {
	if looksLikePath(arg) {
		return true
	}
	_, err := os.Stat(arg)
	return err == nil
}

func hasMatchingSubcommandSuggestion(cmd *cobra.Command, first, second string) bool {
	if strings.ContainsAny(first, " \t\r\n") {
		return false
	}
	suggestions := cmd.SuggestionsFor(first)
	if len(suggestions) == 0 {
		return false
	}
	for _, name := range suggestions {
		for _, child := range cmd.Commands() {
			if child.Name() != name {
				continue
			}
			for _, sub := range child.Commands() {
				if sub.Name() == second || slices.Contains(sub.Aliases, second) {
					return true
				}
			}
		}
	}
	return false
}

func isSubcommandTypo(cmd *cobra.Command, args []string) bool {
	if len(args) == 0 || isExistingOrPathLike(args[0]) {
		return false
	}
	if len(args) == 1 {
		return !strings.ContainsAny(args[0], " \t\r\n")
	}
	return hasMatchingSubcommandSuggestion(cmd, args[0], args[1])
}

func splitRootPathAndPrompt(args []string) (pathArg string, promptArgs []string) {
	if len(args) == 0 {
		return "", nil
	}
	if isExistingOrPathLike(args[0]) {
		return args[0], args[1:]
	}
	return "", args
}

func resolveRootPromptInput(cmd *cobra.Command, promptFlag, fileFlag string, promptArgs []string) (string, bool, error) {
	promptChanged := cmd.Flags().Changed("prompt")
	file := strings.TrimSpace(fileFlag)
	if promptChanged && file != "" {
		return "", false, fmt.Errorf("cannot combine --prompt (-p) and --file (-f)")
	}
	if promptChanged && len(promptArgs) > 0 {
		return "", false, fmt.Errorf("cannot combine --prompt (-p) with positional prompt arguments")
	}
	if file != "" {
		if len(promptArgs) > 0 {
			return "", false, fmt.Errorf("cannot combine --file (-f) with positional prompt arguments")
		}
		if file == "-" {
			return "", false, fmt.Errorf("--file - is not supported for interactive TUI launch (use `xocode thread start -f -` instead)")
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return "", false, fmt.Errorf("read prompt file %q: %w", file, err)
		}
		return strings.TrimSpace(string(data)), true, nil
	}
	if promptChanged {
		return strings.TrimSpace(promptFlag), true, nil
	}
	if len(promptArgs) > 0 {
		return strings.TrimSpace(strings.Join(promptArgs, " ")), true, nil
	}
	return "", false, nil
}

const resumePickerSentinel = " "

func mostRecentlyUpdatedThread(shells []domain.ThreadShell) (domain.ThreadShell, bool) {
	active := make([]domain.ThreadShell, 0, len(shells))
	for _, s := range shells {
		if s.DeletedAt == nil && s.ArchivedAt == nil {
			active = append(active, s)
		}
	}
	if len(active) == 0 {
		return domain.ThreadShell{}, false
	}
	return slices.MinFunc(active, func(a, b domain.ThreadShell) int {
		return cmp.Or(
			b.UpdatedAt.Compare(a.UpdatedAt),
			cmp.Compare(a.ID, b.ID),
		)
	}), true
}

func resolveResumeTarget(resumeChanged bool, resumeValue string, args []string) (threadID string, openPicker bool, pathArg string) {
	if len(args) == 1 {
		pathArg = args[0]
	}
	if !resumeChanged {
		return "", false, pathArg
	}
	if resumeValue != resumePickerSentinel {
		trimmed := strings.TrimSpace(resumeValue)
		if trimmed == "" {
			return "", true, pathArg
		}
		return trimmed, false, pathArg
	}
	if len(args) == 1 && !isExistingOrPathLike(args[0]) {
		trimmed := strings.TrimSpace(args[0])
		if trimmed == "" {
			return "", true, ""
		}
		return trimmed, false, ""
	}
	return "", true, pathArg
}

func NewRootCommand(opts ...Option) *cobra.Command {
	cfg := cliConfig{
		connect:     connectServer,
		stdin:       os.Stdin,
		stdout:      os.Stdout,
		stderr:      os.Stderr,
		acpRegistry: acpregistry.Client{HTTP: http.DefaultClient, IndexURL: acpregistry.DefaultIndexURL},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	st := &rootState{cfg: cfg}
	client.SetSSHClientVersion(currentBuildInfo().Version)
	var (
		continueLatest bool
		resumeValue    string
		promptFlag     string
		fileFlag       string
		cdFlag         string
		session        sessionLaunchFlags
	)

	root := &cobra.Command{
		Use:   "xocode [path|prompt]",
		Short: "Single-binary Go CLI & TUI coding-agent orchestrator",
		Long: `xocode automatically starts a local server shared by CLI and TUI clients.
Closing a terminal leaves accepted work running. Use xocode server status
to check the server and xocode server stop to shut it down. Supports
Claude Code, Codex, and custom ACP agents with hidden-ref Git checkpoints,
worktrees, approvals, steering, forking, subagents, and durable workflows.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("resume") {
				if len(args) >= 1 && !isExistingOrPathLike(args[0]) && resumeValue != resumePickerSentinel {
					return unknownCommandError(cmd, args[0])
				}
				return cobra.MaximumNArgs(1)(cmd, args)
			}
			if !cmd.Flags().Changed("prompt") && !cmd.Flags().Changed("file") && isSubcommandTypo(cmd, args) {
				return unknownCommandError(cmd, args[0])
			}
			return nil
		},
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if cmd.Flags().Changed("resume") && resumeValue == resumePickerSentinel && len(args) == 0 {
				return st.completeThreadIDValues(cmd, toComplete)
			}
			return nil, cobra.ShellCompDirectiveFilterDirs
		},
		SilenceUsage:               true,
		SilenceErrors:              true,
		SuggestionsMinimumDistance: 2,
		RunE: func(cmd *cobra.Command, args []string) error {
			resumeChanged := cmd.Flags().Changed("resume")
			if continueLatest && resumeChanged {
				return fmt.Errorf("cannot combine --continue (-c) and --resume (-r)")
			}

			var (
				resumeID   string
				openPicker bool
				pathArg    string
				promptArgs []string
			)
			if resumeChanged {
				resumeID, openPicker, pathArg = resolveResumeTarget(resumeChanged, resumeValue, args)
			} else {
				pathArg, promptArgs = splitRootPathAndPrompt(args)
			}

			hasNewThreadFlags := session.anyChanged(cmd) || cmd.Flags().Changed("prompt") || cmd.Flags().Changed("file") || len(promptArgs) > 0
			if continueLatest && hasNewThreadFlags {
				return fmt.Errorf("cannot combine --continue (-c) with new-thread flags or an initial prompt")
			}
			if resumeChanged && hasNewThreadFlags {
				return fmt.Errorf("cannot combine --resume (-r) with new-thread flags or an initial prompt")
			}

			cdPath := strings.TrimSpace(cdFlag)
			if cdPath != "" && pathArg != "" {
				return fmt.Errorf("cannot combine --cd (-C) with a positional path argument")
			}
			explicitPath := cmp.Or(cdPath, pathArg)

			launch, err := session.resolve(cmd)
			if err != nil {
				return err
			}
			if launch.Scratch && explicitPath != "" {
				return fmt.Errorf("--scratch cannot be combined with a path or --cd (-C)")
			}

			promptText, hasPrompt, err := resolveRootPromptInput(cmd, promptFlag, fileFlag, promptArgs)
			if err != nil {
				return err
			}
			if hasPrompt && promptText == "" && len(launch.Attach) == 0 {
				return fmt.Errorf("prompt must not be empty without attachments")
			}

			if err := st.ensureInteractiveTUI(); err != nil {
				return err
			}

			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				backend, err := a.TUIBackend(ctx)
				if err != nil {
					return err
				}
				homeDir, _ := st.effectiveHomeDir()
				req := TUIRequest{
					Backend:          backend,
					HomeDir:          homeDir,
					OpenThreadPicker: openPicker,
					Version:          currentBuildInfo().Version,
				}
				if resumeID != "" {
					proj, err := resolveThreadProjection(ctx, a, resumeID)
					if err != nil {
						return err
					}
					req.InitialThread = proj.Thread.ID
					req.InitialProject = proj.Thread.ProjectID
					return st.cfg.tuiRunner(ctx, req)
				}
				targetPath := explicitPath
				if !launch.Scratch && targetPath == "" && strings.TrimSpace(st.envName) == "" {
					if cwd, err := os.Getwd(); err == nil {
						targetPath = cwd
					}
				}
				var workspaceRoot string
				if !launch.Scratch && targetPath != "" {
					proj, _, err := a.EnsureProject(ctx, targetPath)
					if err != nil {
						return err
					}
					req.InitialProject = proj.ID
					workspaceRoot = proj.WorkspaceRoot
				}
				if continueLatest {
					shells, err := a.ListThreads(ctx, app.ThreadFilter{ProjectID: req.InitialProject})
					if err != nil {
						return err
					}
					if latest, ok := mostRecentlyUpdatedThread(shells); ok {
						req.InitialThread = latest.ID
						if req.InitialProject == "" {
							req.InitialProject = latest.ProjectID
						}
					}
					return st.cfg.tuiRunner(ctx, req)
				}
				if (hasPrompt || len(launch.Attach) > 0) && !launch.Scratch && req.InitialProject == "" {
					if env := strings.TrimSpace(st.envName); env != "" {
						return fmt.Errorf("starting a thread on remote environment %q requires a target project (pass -C <remote-path> or --scratch)", env)
					}
					return fmt.Errorf("starting a thread requires a target project (pass -C <path> or --scratch)")
				}
				if err := validateLaunchProvider(ctx, backend, launch.ModelSelection.InstanceID); err != nil {
					return err
				}
				if strings.TrimSpace(st.envName) == "" && len(launch.AddDirs) > 0 {
					normalizedDirs, err := orchestrator.NormalizeAdditionalDirs(launch.AddDirs, workspaceRoot)
					if err != nil {
						return err
					}
					launch.AddDirs = normalizedDirs
				}
				if hasPrompt || len(launch.Attach) > 0 {
					created, err := a.CreateThread(ctx, app.CreateThreadInput{
						Scratch:         launch.Scratch,
						ProjectID:       req.InitialProject,
						ModelSelection:  launch.ModelSelection,
						RuntimeMode:     launch.RuntimeMode,
						InteractionMode: launch.InteractionMode,
						Worktree:        launch.Worktree,
						Branch:          launch.Branch,
						BaseRef:         launch.BaseRef,
						AdditionalDirs:  launch.AddDirs,
						InitialMessage:  promptText,
						AttachmentPaths: launch.Attach,
						Source:          domain.CreationSourceTUI,
					})
					if err != nil {
						return err
					}
					req.InitialThread = created.Thread.ID
					req.InitialProject = created.Thread.ProjectID
					return st.cfg.tuiRunner(ctx, req)
				}
				if session.anyChanged(cmd) {
					req.InitialDraft = launch.draftOverrides()
				}
				return st.cfg.tuiRunner(ctx, req)
			})
		},
	}

	root.SetIn(cfg.stdin)
	root.SetOut(cfg.stdout)
	root.SetErr(cfg.stderr)

	root.Flags().BoolVarP(&continueLatest, "continue", "c", false, "Resume the most recent thread")
	root.Flags().StringVarP(&resumeValue, "resume", "r", "", "Resume a thread by ID, or open the thread picker when omitted")
	root.Flags().Lookup("resume").NoOptDefVal = resumePickerSentinel
	_ = root.RegisterFlagCompletionFunc("resume", st.completeThreadIDFlag)
	root.Flags().StringVarP(&promptFlag, "prompt", "p", "", "Start a new thread immediately with an initial prompt")
	root.Flags().StringVarP(&fileFlag, "file", "f", "", "Read initial prompt from file")
	root.Flags().StringVarP(&cdFlag, "cd", "C", "", "Target project directory")
	_ = root.RegisterFlagCompletionFunc("cd", completeDirectoryFlag)
	session.bind(root, st)

	root.PersistentFlags().StringVar(&st.homeDir, "home", "", "Override xocode home directory (default $XOCODE_HOME or ~/.xocode)")
	root.PersistentFlags().StringVar(&st.envName, "env", "", "Connect to a linked remote peer environment instead of the local server")
	root.PersistentFlags().BoolVar(&st.asJSON, "json", false, "Emit machine-readable JSON output")
	root.PersistentFlags().Bool("debug", false, "Include raw technical details in error output")
	_ = root.RegisterFlagCompletionFunc("home", completeDirectoryFlag)
	_ = root.RegisterFlagCompletionFunc("env", st.completeEnvironmentFlag)

	const (
		groupCore       = "core"
		groupAutomation = "automation"
		groupSettings   = "settings"
		groupServer     = "server"
	)

	root.AddGroup(
		&cobra.Group{ID: groupCore, Title: "Core workflows:"},
		&cobra.Group{ID: groupAutomation, Title: "Automation and tools:"},
		&cobra.Group{ID: groupSettings, Title: "Providers and settings:"},
		&cobra.Group{ID: groupServer, Title: "Server and environments:"},
	)

	addGrouped := func(groupID string, cmds ...*cobra.Command) {
		for _, c := range cmds {
			c.GroupID = groupID
			root.AddCommand(c)
		}
	}

	addGrouped(groupCore,
		newThreadCmd(st),
		newProjectCmd(st),
		newCheckpointCmd(st),
		newPRCmd(st),
		newIssueCmd(st),
		newGitCmd(st),
	)
	addGrouped(groupAutomation,
		newWorkflowCmd(st),
		newScheduleCmd(st),
		newMCPCmd(st),
	)
	addGrouped(groupSettings,
		newProviderCmd(st),
		newConfigCmd(st),
		newPolicyCmd(st),
		newUsageCmd(st),
		newDoctorCmd(st),
		newTriageCmd(st),
		newVersionCmd(st),
	)
	addGrouped(groupServer,
		newServerCmd(st),
		newServeCmd(st),
		newServiceCmd(st),
		newPairCmd(st),
		newEnvironmentCmd(st),
		newTraceCmd(st),
	)

	root.AddCommand(
		newSSHHelperCmd(st),
		newMCPBridgeCmd(),
		newACPMCPCallCmd(),
	)

	root.InitDefaultCompletionCmd()
	root.SetFlagErrorFunc(usageError)
	configureSubcommands(root)
	for _, c := range root.Commands() {
		if c.Name() == "completion" {
			c.GroupID = groupSettings
			break
		}
	}

	return root
}

func Execute(ctx context.Context, opts ...Option) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := NewRootCommand(opts...)
	return cmd.ExecuteContext(ctx)
}

func resolveProjectForFlag(ctx context.Context, a *client.Client, projectFlag string, ensureIfMissing bool) (domain.Project, error) {
	if strings.TrimSpace(projectFlag) != "" {
		p, resolveErr := a.ResolveProject(ctx, projectFlag)
		if resolveErr == nil {
			return p, nil
		}
		if ensureIfMissing {
			if info, err := os.Stat(projectFlag); err == nil && info.IsDir() {
				p, _, err := a.EnsureProject(ctx, projectFlag)
				return p, err
			}
		}
		return domain.Project{}, resolveErr
	}

	cwd, err := os.Getwd()
	if err != nil {
		return domain.Project{}, fmt.Errorf("determine working directory: %w", err)
	}
	if p, err := a.ResolveProject(ctx, cwd); err == nil {
		return p, nil
	}
	if ensureIfMissing {
		p, _, err := a.EnsureProject(ctx, cwd)
		return p, err
	}
	return domain.Project{}, fmt.Errorf("no registered project found for %s (run `xocode project add .` or pass --project)", cwd)
}

func parseKeyValuePairs(pairs []string, flagName string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(pairs))
	for _, kv := range pairs {
		k, v, ok := strings.Cut(kv, "=")
		key := strings.TrimSpace(k)
		if !ok || key == "" {
			return nil, fmt.Errorf("invalid %s %q (expected key=value)", flagName, kv)
		}
		out[key] = v
	}
	return out, nil
}

func truncateText(s string, maxLen int) string {
	line := strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	if maxLen <= 0 || len(line) <= maxLen {
		return line
	}
	if maxLen <= 3 {
		return ansi.Truncate(line, maxLen, "")
	}
	return ansi.Truncate(line, maxLen, "...")
}
