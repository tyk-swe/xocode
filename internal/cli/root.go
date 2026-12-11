package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

type Option func(*cliConfig)

type TUIRequest struct {
	App            *app.App
	InitialProject domain.ProjectID
	Version        string
}

type TUIRunner func(ctx context.Context, req TUIRequest) error

type InteractiveCheck func(stdin io.Reader, stdout io.Writer) bool

type cliConfig struct {
	appOpts          []app.Option
	stdin            io.Reader
	stdout           io.Writer
	stderr           io.Writer
	tuiRunner        TUIRunner
	interactiveCheck InteractiveCheck
	acpRegistry      acpregistry.Client
}

func WithAppOptions(opts ...app.Option) Option {
	return func(c *cliConfig) {
		c.appOpts = append(c.appOpts, opts...)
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

func WithInteractiveCheck(fn InteractiveCheck) Option {
	return func(c *cliConfig) {
		c.interactiveCheck = fn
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
	asJSON  bool
}

func (s *rootState) effectiveHomeDir() (string, error) {
	if strings.TrimSpace(s.homeDir) != "" {
		return filepath.Clean(s.homeDir), nil
	}
	return config.ResolveHomeDir()
}

func (s *rootState) openApp(ctx context.Context, extra ...app.Option) (*app.App, error) {
	var opts []app.Option
	if strings.TrimSpace(s.homeDir) != "" {
		opts = append(opts, app.WithHomeDir(s.homeDir))
	}
	opts = append(opts, s.cfg.appOpts...)
	return app.Open(ctx, append(opts, extra...)...)
}

func (s *rootState) openReader(ctx context.Context) (*app.App, error) {
	return s.openApp(ctx, app.WithSharedRead())
}

func (s *rootState) openController(ctx context.Context) (*app.App, error) {
	a, err := s.openApp(ctx)
	if errors.Is(err, app.ErrHomeInUse) {
		return s.openReader(ctx)
	}
	return a, err
}

func (s *rootState) openSender(ctx context.Context, relayable bool) (*app.App, error) {
	if relayable {
		return s.openController(ctx)
	}
	a, err := s.openApp(ctx)
	if errors.Is(err, app.ErrHomeInUse) {
		return nil, fmt.Errorf("%w; use --queue or --steer to send to the running process", err)
	}
	return a, err
}

func (s *rootState) withApp(cmd *cobra.Command, open func(context.Context) (*app.App, error), fn func(context.Context, *app.App) error) error {
	ctx := cmd.Context()
	a, err := open(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = a.Close(context.Background()) }()
	return fn(ctx, a)
}

func (s *rootState) withReader(cmd *cobra.Command, fn func(context.Context, *app.App) error) error {
	return s.withApp(cmd, s.openReader, fn)
}

func (s *rootState) withWriter(cmd *cobra.Command, fn func(context.Context, *app.App) error) error {
	return s.withApp(cmd, func(ctx context.Context) (*app.App, error) { return s.openApp(ctx) }, fn)
}

func (s *rootState) withController(cmd *cobra.Command, fn func(context.Context, *app.App) error) error {
	return s.withApp(cmd, s.openController, fn)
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

func loadProjection(ctx context.Context, a *app.App, threadID domain.ThreadID) (domain.ThreadProjection, error) {
	proj, found, err := a.Engine().GetThreadProjection(ctx, threadID)
	if err == nil && !found {
		err = fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, threadID)
	}
	return proj, err
}

func resolveOptionalProjectID(ctx context.Context, a *app.App, projectFlag string) (domain.ProjectID, error) {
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

func looksLikePath(arg string) bool {
	if arg == "." || arg == ".." || strings.HasPrefix(arg, "~") || filepath.IsAbs(arg) {
		return true
	}
	return strings.ContainsAny(arg, `/\`)
}

func unknownCommandError(cmd *cobra.Command, arg string) error {
	if suggestions := cmd.SuggestionsFor(arg); len(suggestions) > 0 {
		return fmt.Errorf("unknown command %q for %q\n\nDid you mean this?\n\t%s\n\nRun '%s --help' for usage",
			arg, cmd.CommandPath(), strings.Join(suggestions, "\n\t"), cmd.CommandPath())
	}
	return fmt.Errorf("unknown command %q for %q (run '%s --help' for usage)", arg, cmd.CommandPath(), cmd.CommandPath())
}

func NewRootCommand(opts ...Option) *cobra.Command {
	cfg := cliConfig{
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

	root := &cobra.Command{
		Use:   "xocode [path]",
		Short: "Single-binary Go CLI & TUI coding-agent orchestrator",
		Long: `xocode is an embedded Orchestrator V2 coding-agent CLI and TUI supporting
Claude Code, Codex, and custom ACP agents with hidden-ref Git checkpoints,
worktrees, approvals, steering, forking, subagents, and durable workflows.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) >= 1 {
				if _, err := os.Stat(args[0]); err != nil && !looksLikePath(args[0]) {
					return unknownCommandError(cmd, args[0])
				}
			}
			return cobra.MaximumNArgs(1)(cmd, args)
		},
		SilenceUsage:               true,
		SilenceErrors:              true,
		SuggestionsMinimumDistance: 2,
		RunE: func(cmd *cobra.Command, args []string) error {
			if st.cfg.tuiRunner == nil {
				return fmt.Errorf("interactive TUI runner is not configured")
			}
			if !st.isInteractiveTTY() {
				return fmt.Errorf("interactive TUI requires a terminal (run `xocode --help` for CLI commands or `xocode thread start` to run non-interactively)")
			}
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				req := TUIRequest{App: a, Version: currentBuildInfo().Version}
				targetPath := ""
				if len(args) == 1 {
					targetPath = args[0]
				} else if cwd, err := os.Getwd(); err == nil {
					targetPath = cwd
				}
				if targetPath != "" {
					proj, _, err := a.EnsureProject(ctx, targetPath)
					if err != nil {
						return err
					}
					req.InitialProject = proj.ID
				}
				return st.cfg.tuiRunner(ctx, req)
			})
		},
	}

	root.SetIn(cfg.stdin)
	root.SetOut(cfg.stdout)
	root.SetErr(cfg.stderr)

	root.PersistentFlags().StringVar(&st.homeDir, "home", "", "Override xocode home directory (default $XOCODE_HOME or ~/.xocode)")
	root.PersistentFlags().BoolVar(&st.asJSON, "json", false, "Emit machine-readable JSON output")

	root.AddCommand(
		newProjectCmd(st),
		newThreadCmd(st),
		newCheckpointCmd(st),
		newWorkflowCmd(st),
		newProviderCmd(st),
		newConfigCmd(st),
		newDoctorCmd(st),
		newVersionCmd(st),
		newMCPBridgeCmd(),
		newACPMCPCallCmd(),
	)

	return root
}

func Execute(ctx context.Context, opts ...Option) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := NewRootCommand(opts...)
	return cmd.ExecuteContext(ctx)
}

func resolveProjectForFlag(ctx context.Context, a *app.App, projectFlag string, ensureIfMissing bool) (domain.Project, error) {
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
