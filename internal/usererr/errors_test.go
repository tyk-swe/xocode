package usererr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

func TestFormatOrchestratorSentinelsBySurface(t *testing.T) {
	t.Parallel()

	tuiSlashTokens := []string{"/stop", "/archive", "/project", "/checkpoints", "/models", "/mode", "/permissions", "/connect"}

	cases := []struct {
		name    string
		err     error
		wantTUI string
		wantCLI string
	}{
		{
			name:    "active run",
			err:     orchestrator.ErrActiveRunInProgress,
			wantTUI: "/stop",
			wantCLI: "xocode thread stop",
		},
		{
			name:    "thread archived",
			err:     orchestrator.ErrThreadArchived,
			wantTUI: "/archive",
			wantCLI: "xocode thread unarchive",
		},
		{
			name:    "project not found",
			err:     orchestrator.ErrProjectNotFound,
			wantTUI: "/project add",
			wantCLI: "xocode project add",
		},
		{
			name:    "checkpoint not found",
			err:     orchestrator.ErrCheckpointNotFound,
			wantTUI: "/checkpoints",
			wantCLI: "xocode checkpoint list",
		},
		{
			name:    "capability unsupported",
			err:     orchestrator.ErrCapabilityUnsupported,
			wantTUI: "/models",
			wantCLI: "xocode provider list",
		},
		{
			name:    "invalid mode",
			err:     orchestrator.ErrInvalidMode,
			wantTUI: "/mode",
			wantCLI: "xocode --help",
		},
		{
			name:    "policy error with detail",
			err:     &orchestrator.PolicyError{Err: orchestrator.ErrActiveRunInProgress, Detail: "orchestrator: wait for current turn"},
			wantTUI: "wait for current turn",
			wantCLI: "xocode thread stop",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotTUI := Format(TUI, tc.err)
			if !strings.Contains(gotTUI, tc.wantTUI) {
				t.Fatalf("Format(TUI, %v) = %q, want substring %q", tc.err, gotTUI, tc.wantTUI)
			}
			if strings.Contains(gotTUI, "orchestrator:") {
				t.Fatalf("Format(TUI, %v) = %q, must not contain internal prefix", tc.err, gotTUI)
			}

			gotCLI := Format(CLI, tc.err)
			if !strings.Contains(gotCLI, tc.wantCLI) {
				t.Fatalf("Format(CLI, %v) = %q, want substring %q", tc.err, gotCLI, tc.wantCLI)
			}
			if strings.Contains(gotCLI, "orchestrator:") {
				t.Fatalf("Format(CLI, %v) = %q, must not contain internal prefix", tc.err, gotCLI)
			}
			for _, slash := range tuiSlashTokens {
				if strings.Contains(gotCLI, slash) {
					t.Fatalf("Format(CLI, %v) = %q, must not leak TUI slash command %q", tc.err, gotCLI, slash)
				}
			}
		})
	}
}

func TestFormatTransportACPConfigAndInternalErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		surface Surface
		err     error
		want    string
		forbid  string
	}{
		{
			name:    "context canceled",
			surface: CLI,
			err:     context.Canceled,
			want:    "Request cancelled.",
		},
		{
			name:    "context deadline exceeded",
			surface: TUI,
			err:     context.DeadlineExceeded,
			want:    "Request timed out",
		},
		{
			name:    "server stopped CLI",
			surface: CLI,
			err:     errors.New("xocode server is not running"),
			want:    "xocode server status",
		},
		{
			name:    "server 503",
			surface: TUI,
			err:     errors.New("xocode server pr/action: 503 Service Unavailable"),
			want:    "temporarily unavailable",
			forbid:  "pr/action",
		},
		{
			name:    "acp missing runner",
			surface: TUI,
			err:     errors.New("acp registry: Demo runs through npx, which is not on PATH"),
			want:    "Install the required tool",
			forbid:  "acp registry:",
		},
		{
			name:    "acp unsupported platform CLI",
			surface: CLI,
			err:     errors.New("acp registry: demo has no distribution for linux-arm64"),
			want:    "xocode provider registry",
			forbid:  "/connect",
		},
		{
			name:    "acp checksum mismatch",
			surface: TUI,
			err:     errors.New("acp registry: install demo 1.0: the archive's SHA-256 is aaa, but the registry lists bbb"),
			want:    "checksum verification",
			forbid:  "acp registry:",
		},
		{
			name:    "config conflict",
			surface: CLI,
			err:     config.ErrConfigConflict,
			want:    "Configuration changed while saving",
		},
		{
			name:    "config parse error",
			surface: CLI,
			err:     errors.New("parse config /tmp/config.toml: unknown config keys: foo"),
			want:    "Invalid configuration file (unknown config keys: foo)",
			forbid:  "parse config",
		},
		{
			name:    "permission denied",
			surface: TUI,
			err:     fmt.Errorf("open /secret: %w", os.ErrPermission),
			want:    "Permission denied",
		},
		{
			name:    "doctor vacuum internal prefix",
			surface: CLI,
			err:     errors.New("doctor vacuum: disk full"),
			want:    "Could not compact the database (disk full)",
			forbid:  "doctor vacuum:",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Format(tc.surface, tc.err)
			if !strings.Contains(got, tc.want) {
				t.Fatalf("Format(%v, %v) = %q, want substring %q", tc.surface, tc.err, got, tc.want)
			}
			if tc.forbid != "" && strings.Contains(got, tc.forbid) {
				t.Fatalf("Format(%v, %v) = %q, must not contain %q", tc.surface, tc.err, got, tc.forbid)
			}
		})
	}
}

func TestDoctorPresentationHelpers(t *testing.T) {
	t.Parallel()

	issues := DoctorHealthIssues("corrupt", false, false, TailscaleServeHealth{})
	if len(issues) != 3 {
		t.Fatalf("expected 3 health issues, got %v", issues)
	}

	tsHealthy := DoctorHealthIssues("ok", true, true, TailscaleServeHealth{Enabled: true, Degraded: false})
	if len(tsHealthy) != 0 {
		t.Fatalf("expected no health issues for healthy Tailscale Serve, got %v", tsHealthy)
	}

	tsDegraded := DoctorHealthIssues("ok", true, true, TailscaleServeHealth{
		Enabled:   true,
		Degraded:  true,
		LastError: "Tailscale Serve: unable to connect to local tailscaled daemon. Start the tailscaled service and retry",
	})
	if len(tsDegraded) != 1 || !strings.Contains(tsDegraded[0], "Tailscale Serve degraded") || !strings.Contains(tsDegraded[0], "Start the tailscaled service") {
		t.Fatalf("unexpected degraded Tailscale Serve issues: %v", tsDegraded)
	}

	tuiQueue := FormatDoctorQueueHealth(TUI, map[string]int64{"failed": 2})
	if !strings.Contains(tuiQueue, "press f") || strings.Contains(tuiQueue, "xocode doctor") {
		t.Fatalf("unexpected TUI queue health: %q", tuiQueue)
	}

	cliQueue := FormatDoctorQueueHealth(CLI, map[string]int64{"failed": 2})
	if !strings.Contains(cliQueue, "xocode doctor --fix") {
		t.Fatalf("unexpected CLI queue health: %q", cliQueue)
	}

	prune := FormatDoctorLastPrune(time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC), 5, 3, 2048)
	for _, forbid := range []string{"outbox=", "toolItems="} {
		if strings.Contains(prune, forbid) {
			t.Fatalf("FormatDoctorLastPrune(%q) must not contain %q", prune, forbid)
		}
	}
	if !strings.Contains(prune, "5 queue items, 3 tool outputs, 2048 bytes saved") {
		t.Fatalf("unexpected FormatDoctorLastPrune: %q", prune)
	}

	if got := FormatDoctorProcessStart(1700000123456); got != "2023-11-14T22:15:23Z" {
		t.Fatalf("FormatDoctorProcessStart(1700000123456) = %q, want %q", got, "2023-11-14T22:15:23Z")
	}
	if got := FormatDoctorProcessStart(0); got != "unknown" {
		t.Fatalf("FormatDoctorProcessStart(0) = %q, want %q", got, "unknown")
	}
	if got := FormatDoctorProcessElapsed(0); got != "0s" {
		t.Fatalf("FormatDoctorProcessElapsed(0) = %q, want %q", got, "0s")
	}
	if got := FormatDoctorProcessElapsed(500); got != "<1s" {
		t.Fatalf("FormatDoctorProcessElapsed(500) = %q, want %q", got, "<1s")
	}
	if got := FormatDoctorProcessElapsed(95_000); got != "1m35s" {
		t.Fatalf("FormatDoctorProcessElapsed(95_000) = %q, want %q", got, "1m35s")
	}

	wt := FormatDoctorLastWorktreeCleanup(time.Date(2026, 4, 1, 12, 5, 0, 0, time.UTC), 3, 1, 2, 1)
	if !strings.Contains(wt, "2026-04-01T12:05:00Z") || !strings.Contains(wt, "3 evaluated, 1 enqueued, 2 orphan(s) cleaned, 1 skipped") {
		t.Fatalf("unexpected FormatDoctorLastWorktreeCleanup: %q", wt)
	}
}

func TestFormatSharedCheckoutBusyErrorInProcessAndRPC(t *testing.T) {
	t.Parallel()

	inProcess := &orchestrator.SharedCheckoutBusyError{
		CheckoutRoot: "/workspace/my-repo",
		Conflicts: []orchestrator.SharedCheckoutConflict{
			{
				CheckoutRoot: "/workspace/my-repo",
				ThreadID:     domain.ThreadID("thr_abc123"),
				ThreadTitle:  "Build API, v2",
			},
		},
	}
	rpcWrapped := fmt.Errorf("%w: checkout /workspace/my-repo is held by active thread(s) \"Build API, v2\" (thr_abc123)", orchestrator.ErrSharedCheckoutBusy)
	multiRPC := fmt.Errorf("%w: checkout /workspace/my-repo is held by active thread(s) \"Build API\" (thr_1), \"Fix tests\" (thr_2)", orchestrator.ErrSharedCheckoutBusy)

	for _, tc := range []struct {
		name      string
		err       error
		wantNames []string
	}{
		{name: "in-process typed error", err: inProcess, wantNames: []string{`"Build API, v2"`}},
		{name: "rpc wrapped single holder", err: rpcWrapped, wantNames: []string{`"Build API, v2"`}},
		{name: "rpc wrapped multi holder", err: multiRPC, wantNames: []string{`"Build API"`, `"Fix tests"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cliMsg := Format(CLI, tc.err)
			tuiMsg := Format(TUI, tc.err)

			for _, name := range tc.wantNames {
				if !strings.Contains(cliMsg, name) {
					t.Fatalf("Format(CLI) = %q, want thread title %s", cliMsg, name)
				}
				if !strings.Contains(tuiMsg, name) {
					t.Fatalf("Format(TUI) = %q, want thread title %s", tuiMsg, name)
				}
			}
			for _, forbid := range []string{"orchestrator:", "/workspace/my-repo", "thr_abc123", "thr_1", "thr_2"} {
				if strings.Contains(cliMsg, forbid) {
					t.Fatalf("Format(CLI) = %q, must not leak %q", cliMsg, forbid)
				}
				if strings.Contains(tuiMsg, forbid) {
					t.Fatalf("Format(TUI) = %q, must not leak %q", tuiMsg, forbid)
				}
			}
			if !strings.Contains(cliMsg, "xocode thread stop") || !strings.Contains(cliMsg, "isolated worktree") || strings.Contains(cliMsg, "/stop") {
				t.Fatalf("unexpected Format(CLI) recovery guidance: %q", cliMsg)
			}
			if !strings.Contains(tuiMsg, "/stop") || !strings.Contains(tuiMsg, "isolated worktree") || strings.Contains(tuiMsg, "xocode thread stop") {
				t.Fatalf("unexpected Format(TUI) recovery guidance: %q", tuiMsg)
			}
		})
	}
}

func TestFormatWorkspaceReachabilityAndRelocateTargetErrors(t *testing.T) {
	t.Parallel()

	rootErr := &orchestrator.WorkspaceMissingError{
		Path:      "/moved/repo",
		ProjectID: "prj_123",
		Kind:      orchestrator.WorkspaceTargetProjectRoot,
	}
	gotTUI := Format(TUI, rootErr)
	if !strings.Contains(gotTUI, "/moved/repo") || !strings.Contains(gotTUI, "prj_123") || !strings.Contains(gotTUI, "/project relocate") {
		t.Fatalf("Format(TUI, rootErr) = %q, want path, project ID, and /project relocate", gotTUI)
	}
	if strings.Contains(gotTUI, "orchestrator:") || strings.Contains(gotTUI, "<project>") {
		t.Fatalf("Format(TUI, rootErr) = %q, must not leak prefix or placeholder", gotTUI)
	}

	gotCLI := Format(CLI, rootErr)
	if !strings.Contains(gotCLI, "xocode project relocate prj_123 <new-path>") {
		t.Fatalf("Format(CLI, rootErr) = %q, want concrete CLI relocate hint", gotCLI)
	}
	if strings.Contains(gotCLI, "/project relocate") || strings.Contains(gotCLI, "orchestrator:") {
		t.Fatalf("Format(CLI, rootErr) = %q, must not leak TUI slash or internal prefix", gotCLI)
	}

	worktreeErr := &orchestrator.WorkspaceMissingError{
		Path:      "/moved/repo/.worktrees/wt1",
		ProjectID: "prj_123",
		Kind:      orchestrator.WorkspaceTargetWorktree,
	}
	for _, surface := range []Surface{TUI, CLI} {
		got := Format(surface, worktreeErr)
		if !strings.Contains(strings.ToLower(got), "worktree") || !strings.Contains(got, "/moved/repo/.worktrees/wt1") {
			t.Fatalf("Format(%v, worktreeErr) = %q, want worktree-specific error", surface, got)
		}
		if strings.Contains(got, "relocate") || strings.Contains(got, "orchestrator:") {
			t.Fatalf("Format(%v, worktreeErr) = %q, must not suggest project relocation or leak prefix", surface, got)
		}
	}

	targetMissing := &orchestrator.InvalidRelocateTargetError{Path: "/typo/path"}
	gotTarget := Format(TUI, targetMissing)
	if !strings.Contains(gotTarget, "/typo/path") || !strings.Contains(strings.ToLower(gotTarget), "does not exist") {
		t.Fatalf("Format(TUI, targetMissing) = %q, want missing destination guidance", gotTarget)
	}
	if strings.Contains(gotTarget, "xocode project relocate") || strings.Contains(gotTarget, "orchestrator:") {
		t.Fatalf("Format(TUI, targetMissing) = %q, must not give circular relocate hint", gotTarget)
	}

	targetFile := &orchestrator.InvalidRelocateTargetError{Path: "/some/file.txt", NotDir: true}
	gotFile := Format(CLI, targetFile)
	if !strings.Contains(gotFile, "not a directory") || strings.Contains(gotFile, "orchestrator:") {
		t.Fatalf("Format(CLI, targetFile) = %q, want not-a-directory message", gotFile)
	}
}
