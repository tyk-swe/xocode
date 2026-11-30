package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui"
)

// Option configures CLI command construction (used by tests to inject mock adapters or capture output).
type Option func(*cliConfig)

type cliConfig struct {
	appOpts   []app.Option
	stdout    io.Writer
	stderr    io.Writer
	tuiRunner func(ctx context.Context, backend tui.Backend, opts ...tui.Option) error
}

// WithAppOptions appends app.Options passed whenever a CLI command boots the embedded App runtime.
func WithAppOptions(opts ...app.Option) Option {
	return func(c *cliConfig) {
		c.appOpts = append(c.appOpts, opts...)
	}
}

// WithStreams overrides stdout and stderr writers on the root Cobra command.
func WithStreams(stdout, stderr io.Writer) Option {
	return func(c *cliConfig) {
		c.stdout = stdout
		c.stderr = stderr
	}
}

// WithTUIRunner overrides the interactive TUI launch function (useful in tests).
func WithTUIRunner(fn func(ctx context.Context, backend tui.Backend, opts ...tui.Option) error) Option {
	return func(c *cliConfig) {
		c.tuiRunner = fn
	}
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

func (s *rootState) writeJSON(cmd *cobra.Command, v any) error {
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func newTabWriter(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
}

// NewRootCommand constructs the complete xocode Cobra command tree.
func NewRootCommand(opts ...Option) *cobra.Command {
	cfg := cliConfig{
		stdout:    os.Stdout,
		stderr:    os.Stderr,
		tuiRunner: tui.Run,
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
Claude Code, Codex, Antigravity, Grok, Fx, Kiro, ACP Registry, OpenCode, Pi,
Muse Code, and custom ACP agents with hidden-ref Git checkpoints, worktrees,
approvals, steering, forking, subagents, and durable workflows.`,
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openApp(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			var tuiOpts []tui.Option
			targetPath := ""
			if len(args) == 1 {
				targetPath = args[0]
			} else if cwd, err := os.Getwd(); err == nil {
				if isRepo, _ := checkpoint.IsGitRepo(ctx, cwd); isRepo {
					targetPath = cwd
				} else if existing, ok, _ := a.Store().Projects().FindActiveByWorkspaceRoot(ctx, filepath.Clean(cwd)); ok {
					tuiOpts = append(tuiOpts, tui.WithInitialProject(existing.ID))
				}
			}

			if targetPath != "" {
				proj, _, err := a.EnsureProject(ctx, targetPath)
				if err != nil {
					return err
				}
				tuiOpts = append(tuiOpts, tui.WithInitialProject(proj.ID))
			}

			tuiOpts = append(tuiOpts, tui.WithVersion(Version))
			runner := st.cfg.tuiRunner
			if runner == nil {
				runner = tui.Run
			}
			return runner(ctx, a.TUIBackend(), tuiOpts...)
		},
	}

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
	)

	return root
}

// Execute builds and executes the root xocode command with ctx.
func Execute(ctx context.Context, opts ...Option) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := NewRootCommand(opts...)
	return cmd.ExecuteContext(ctx)
}

func resolveProjectForFlag(ctx context.Context, a *app.App, projectFlag string, ensureIfMissing bool) (domain.Project, error) {
	if strings.TrimSpace(projectFlag) != "" {
		if p, err := a.ResolveProject(ctx, projectFlag); err == nil {
			return p, nil
		}
		if ensureIfMissing {
			if info, err := os.Stat(projectFlag); err == nil && info.IsDir() {
				p, _, err := a.EnsureProject(ctx, projectFlag)
				return p, err
			}
		}
		return a.ResolveProject(ctx, projectFlag)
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

func shortID(id string) string {
	if len(id) <= 14 {
		return id
	}
	return id[:14]
}

func truncateText(s string, maxLen int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	return s[:maxLen-3] + "..."
}
