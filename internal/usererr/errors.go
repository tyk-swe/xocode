package usererr

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

type Surface int

const (
	TUI Surface = iota
	CLI
)

type sentinelMapping struct {
	sentinel error
	tui      string
	cli      string
}

var orchestratorErrorMessages = []sentinelMapping{
	{
		sentinel: orchestrator.ErrActiveRunInProgress,
		tui:      "A run is already in progress. Wait for it to finish or stop it with /stop.",
		cli:      "A run is already in progress. Wait for it to finish or stop it with `xocode thread stop`.",
	},
	{
		sentinel: orchestrator.ErrThreadArchived,
		tui:      "This thread is archived. Unarchive it with /archive to continue.",
		cli:      "This thread is archived. Unarchive it with `xocode thread unarchive` to continue.",
	},
	{
		sentinel: orchestrator.ErrThreadDeleted,
		tui:      "This thread was deleted. Switch to another thread or start a new one.",
		cli:      "This thread was deleted. Switch to another thread or start a new one with `xocode thread start`.",
	},
	{
		sentinel: orchestrator.ErrThreadNotFound,
		tui:      "Thread not found. Reload threads or switch to another thread.",
		cli:      "Thread not found. Run `xocode thread list` to see available threads.",
	},
	{
		sentinel: orchestrator.ErrProjectNotFound,
		tui:      "Project not found. Register a project directory with /project add.",
		cli:      "Project not found. Register a project directory with `xocode project add .`.",
	},
	{
		sentinel: orchestrator.ErrRunNotFound,
		tui:      "That run is no longer available. Reload the thread to see the latest state.",
		cli:      "That run is no longer available. Check `xocode thread show` for the latest state.",
	},
	{
		sentinel: orchestrator.ErrCheckpointNotFound,
		tui:      "Checkpoint not found. Open /checkpoints to pick an available checkpoint.",
		cli:      "Checkpoint not found. Run `xocode checkpoint list` to see available checkpoints.",
	},
	{
		sentinel: orchestrator.ErrRuntimeRequestNotFound,
		tui:      "That request was already handled or expired.",
		cli:      "That request was already handled or expired.",
	},
	{
		sentinel: orchestrator.ErrBackgroundTaskNotFound,
		tui:      "Background task not found. It may have already finished.",
		cli:      "Background task not found. It may have already finished.",
	},
	{
		sentinel: orchestrator.ErrCapabilityUnsupported,
		tui:      "The current provider does not support this action. Switch providers with /models.",
		cli:      "The current provider does not support this action. Check available providers with `xocode provider list`.",
	},
	{
		sentinel: orchestrator.ErrRollbackNotAllowed,
		tui:      "Cannot revert this thread right now. Stop any active run and check workspace status.",
		cli:      "Cannot revert this thread right now. Stop any active run and check workspace status.",
	},
	{
		sentinel: orchestrator.ErrInvalidMode,
		tui:      "That mode is not supported here. Check /mode or /permissions for valid options.",
		cli:      "That mode is not supported here. Run `xocode --help` to see valid mode options.",
	},
	{
		sentinel: orchestrator.ErrCommandRejected,
		tui:      "Action could not be applied right now.",
		cli:      "Action could not be applied right now.",
	},
	{
		sentinel: orchestrator.ErrEngineClosed,
		tui:      "The xocode server stopped. Restart xocode to reconnect.",
		cli:      "The xocode server stopped. Run `xocode server status` or retry to restart it.",
	},
	{
		sentinel: orchestrator.ErrPersistence,
		tui:      "Could not save state to disk. Check disk space and permissions, then retry.",
		cli:      "Could not save state to disk. Check disk space and permissions, then retry.",
	},
	{
		sentinel: orchestrator.ErrStalled,
		tui:      "The run stalled with no remaining progress. Stop the run or try again.",
		cli:      "The run stalled with no remaining progress. Stop the run or try again.",
	},
}

func Format(surface Surface, err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "Request cancelled."
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Request timed out. Check your connection and try again."
	}
	if errors.Is(err, config.ErrConfigConflict) {
		return "Configuration changed while saving. Retry the update."
	}

	var missingErr *orchestrator.WorkspaceMissingError
	if errors.As(err, &missingErr) {
		return formatWorkspaceMissingError(surface, missingErr)
	}
	if errors.Is(err, orchestrator.ErrWorkspaceMissing) {
		if detail := stripWorkspaceMissingPrefix(strings.TrimSpace(err.Error())); detail != "" {
			return detail
		}
		if surface == TUI {
			return "Workspace folder is missing or unreachable. Reconnect the drive or run /project relocate."
		}
		return "Workspace folder is missing or unreachable. Reconnect the drive or relocate the project with `xocode project relocate`."
	}
	var targetErr *orchestrator.InvalidRelocateTargetError
	if errors.As(err, &targetErr) {
		return formatInvalidRelocateTargetError(targetErr)
	}
	if errors.Is(err, orchestrator.ErrInvalidRelocateTarget) {
		if detail := stripInvalidRelocateTargetPrefix(strings.TrimSpace(err.Error())); detail != "" {
			return detail
		}
		return "Target directory does not exist or is not a directory. Provide an existing directory and try again."
	}
	if errors.Is(err, orchestrator.ErrProjectRelocateConflict) {
		if detail := stripInternalPrefixes(strings.TrimSpace(err.Error())); detail != "" {
			return detail
		}
		return "Project relocation conflicted with current workspace state. Run `xocode project show` and retry."
	}
	if msg, ok := formatSharedCheckoutBusyError(surface, err); ok {
		return msg
	}

	var policyErr *orchestrator.PolicyError
	if errors.As(err, &policyErr) {
		base := mapOrchestratorSentinel(surface, policyErr.Err)
		if detail := stripInternalPrefixes(strings.TrimSpace(policyErr.Detail)); detail != "" {
			return base + " " + detail
		}
		return base
	}

	for _, entry := range orchestratorErrorMessages {
		if errors.Is(err, entry.sentinel) {
			return entry.messageFor(surface)
		}
	}

	raw := strings.TrimSpace(err.Error())
	for _, entry := range orchestratorErrorMessages {
		if strings.Contains(raw, entry.sentinel.Error()) {
			return entry.messageFor(surface)
		}
	}

	if msg, ok := formatClientError(surface, raw); ok {
		return msg
	}
	if msg, ok := formatACPError(surface, raw); ok {
		return msg
	}
	if msg, ok := formatConfigOrFSError(surface, err, raw); ok {
		return msg
	}
	if msg, ok := formatDoctorInternalError(surface, raw); ok {
		return msg
	}

	return stripInternalPrefixes(raw)
}

func FormatWithContext(surface Surface, prefix string, err error) string {
	formatted := Format(surface, err)
	if prefix == "" || formatted == "" {
		return formatted
	}
	return prefix + ": " + formatted
}

func (m sentinelMapping) messageFor(surface Surface) string {
	if surface == CLI {
		return m.cli
	}
	return m.tui
}

func mapOrchestratorSentinel(surface Surface, err error) string {
	for _, entry := range orchestratorErrorMessages {
		if errors.Is(err, entry.sentinel) {
			return entry.messageFor(surface)
		}
	}
	if err == nil {
		return "Action could not be applied right now."
	}
	return stripInternalPrefixes(strings.TrimSpace(err.Error()))
}

func formatSharedCheckoutBusyError(surface Surface, err error) (string, bool) {
	var busyErr *orchestrator.SharedCheckoutBusyError
	if errors.As(err, &busyErr) {
		holders := make([]string, 0, len(busyErr.Conflicts))
		seen := make(map[string]struct{}, len(busyErr.Conflicts))
		for _, c := range busyErr.Conflicts {
			label := strings.TrimSpace(string(c.ThreadID))
			if title := strings.TrimSpace(c.ThreadTitle); title != "" {
				label = fmt.Sprintf("%q", title)
			}
			if label == "" {
				continue
			}
			if _, dup := seen[label]; dup {
				continue
			}
			seen[label] = struct{}{}
			holders = append(holders, label)
		}
		return buildSharedCheckoutBusyMessage(surface, holders), true
	}
	raw := strings.TrimSpace(err.Error())
	if errors.Is(err, orchestrator.ErrSharedCheckoutBusy) || strings.Contains(raw, orchestrator.ErrSharedCheckoutBusy.Error()) {
		holders := extractSharedCheckoutHolders(raw)
		return buildSharedCheckoutBusyMessage(surface, holders), true
	}
	return "", false
}

func buildSharedCheckoutBusyMessage(surface Surface, holders []string) string {
	action := "stop it with /stop"
	if surface == CLI {
		action = "stop it with `xocode thread stop`"
	}
	if len(holders) == 0 {
		stopAction := "stop the active thread with /stop"
		if surface == CLI {
			stopAction = "stop the active thread with `xocode thread stop`"
		}
		return fmt.Sprintf("This shared checkout is busy with an active run. Wait for it to finish, %s, or use an isolated worktree.", stopAction)
	}
	if len(holders) == 1 {
		return fmt.Sprintf("This shared checkout is busy because active thread %s is running. Wait for it to finish, %s, or use an isolated worktree.", holders[0], action)
	}
	stopPlural := "stop them with /stop"
	if surface == CLI {
		stopPlural = "stop them with `xocode thread stop`"
	}
	return fmt.Sprintf("This shared checkout is busy because active threads %s are running. Wait for them to finish, %s, or use an isolated worktree.", strings.Join(holders, ", "), stopPlural)
}

func extractSharedCheckoutHolders(raw string) []string {
	_, rest, ok := strings.Cut(raw, " is held by active thread(s) ")
	if !ok {
		return nil
	}
	rest = strings.TrimSpace(rest)
	var holders []string
	seen := make(map[string]struct{})
	add := func(label string) {
		if label == "" {
			return
		}
		if _, dup := seen[label]; dup {
			return
		}
		seen[label] = struct{}{}
		holders = append(holders, label)
	}
	for rest != "" {
		rest = strings.TrimLeft(rest, ", ")
		if rest == "" {
			break
		}
		if rest[0] == '"' {
			quoted, tail, ok := cutGoQuotedPrefix(rest)
			if ok {
				add(quoted)
				rest = strings.TrimSpace(tail)
				if strings.HasPrefix(rest, "(") {
					if end := strings.IndexByte(rest, ')'); end >= 0 {
						rest = strings.TrimSpace(rest[end+1:])
					}
				}
				continue
			}
		}
		token, tail, _ := strings.Cut(rest, ",")
		add(strings.TrimSpace(token))
		rest = strings.TrimSpace(tail)
	}
	return holders
}

func cutGoQuotedPrefix(s string) (string, string, bool) {
	if len(s) < 2 || s[0] != '"' {
		return "", s, false
	}
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			candidate := s[:i+1]
			if _, err := strconv.Unquote(candidate); err != nil {
				return "", s, false
			}
			return candidate, s[i+1:], true
		}
	}
	return "", s, false
}

func formatClientError(surface Surface, raw string) (string, bool) {
	switch {
	case strings.Contains(raw, "xocode server is not running"):
		if surface == CLI {
			return "The xocode server is not running. Run `xocode server status` or retry to start it.", true
		}
		return "The xocode server is not running. Restart xocode to reconnect.", true
	case strings.Contains(raw, "lost connection to xocode server"):
		if surface == CLI {
			return "Lost connection to the xocode server. Run `xocode server status` and try again.", true
		}
		return "Lost connection to the xocode server. Check that the server is running and try again.", true
	case strings.Contains(raw, "incompatible xocode server protocol"):
		if surface == CLI {
			return "The running xocode server uses a different version. Run `xocode server restart` with this version of xocode.", true
		}
		return "The running xocode server uses a different version. Restart the server with this version of xocode.", true
	case strings.Contains(raw, "remote server presented no TLS certificate"):
		return "The remote xocode server did not present a TLS certificate. Check the remote server configuration.", true
	case strings.Contains(raw, "remote TLS fingerprint mismatch"):
		return "The remote xocode server TLS certificate does not match the saved fingerprint. Re-pair or verify the environment configuration.", true
	case strings.Contains(raw, "waiting for server (see "):
		return "Timed out waiting for the xocode server to start. Check the server log and try again.", true
	case strings.Contains(raw, "server exited during startup (see "):
		return "The xocode server exited during startup. Check the server log for details.", true
	case strings.HasPrefix(raw, "xocode server "):
		_, status, ok := strings.Cut(raw, ": ")
		if !ok {
			return "The xocode server returned an error. Try again or check server status.", true
		}
		switch {
		case strings.HasPrefix(status, "401"), strings.HasPrefix(status, "403"):
			if surface == CLI {
				return "Authentication with the xocode server failed. Run `xocode server restart` and try again.", true
			}
			return "Authentication with the xocode server failed. Restart xocode to reconnect.", true
		case strings.HasPrefix(status, "404"):
			return "The requested resource was not found on the xocode server.", true
		case strings.HasPrefix(status, "502"), strings.HasPrefix(status, "503"), strings.HasPrefix(status, "504"):
			return "The xocode server is temporarily unavailable. Wait a moment and try again.", true
		case strings.HasPrefix(status, "5"):
			return "The xocode server encountered an internal error. Try again or inspect server logs.", true
		default:
			return "The xocode server rejected the request (" + status + ").", true
		}
	case strings.Contains(raw, "connection refused"):
		if surface == CLI {
			return "Could not connect to the xocode server. Check `xocode server status` and try again.", true
		}
		return "Could not connect to the xocode server. Check that the server is running and try again.", true
	default:
		return "", false
	}
}

func formatACPError(surface Surface, raw string) (string, bool) {
	cleaned, hadPrefix := strings.CutPrefix(raw, "acp registry: ")
	if !hadPrefix {
		return "", false
	}
	lower := strings.ToLower(cleaned)
	switch {
	case strings.Contains(lower, "has no distribution for"):
		if surface == CLI {
			return cleaned + ". Run `xocode provider registry` for other agents or `xocode provider add-acp` to add a custom agent.", true
		}
		return cleaned + ". Pick another agent in /connect or configure a custom ACP provider.", true
	case strings.Contains(lower, "which is not on path"):
		return cleaned + ". Install the required tool, add it to PATH, and try again.", true
	case strings.Contains(lower, "sha-256"):
		return "Downloaded agent archive failed checksum verification. Try installing again later.", true
	case strings.Contains(lower, "context deadline exceeded"), strings.Contains(lower, "i/o timeout"):
		return "Timed out contacting the ACP agent registry. Check your internet connection and try again.", true
	case strings.Contains(lower, "no such host"), strings.Contains(lower, "dial tcp"), strings.Contains(lower, "download "):
		return "Could not download from the ACP agent registry. Check your internet connection and try again.", true
	default:
		return cleaned, true
	}
}

func formatConfigOrFSError(surface Surface, err error, raw string) (string, bool) {
	if strings.HasPrefix(raw, "parse config ") {
		if _, detail, ok := strings.Cut(raw, ": "); ok {
			if surface == CLI {
				return "Invalid configuration file (" + detail + "). Run `xocode config show` or check config.toml.", true
			}
			return "Invalid configuration file (" + detail + "). Check your config.toml and try again.", true
		}
		return "Could not parse the configuration file. Check your config.toml syntax.", true
	}
	if strings.HasPrefix(raw, "read config ") {
		return "Could not read the configuration file. Check that config.toml exists and is readable.", true
	}
	if errors.Is(err, os.ErrPermission) || errors.Is(err, fs.ErrPermission) || strings.Contains(strings.ToLower(raw), "permission denied") {
		return "Permission denied. Check file or directory permissions and try again.", true
	}
	return "", false
}

func formatDoctorInternalError(surface Surface, raw string) (string, bool) {
	if detail, ok := strings.CutPrefix(raw, "doctor vacuum: "); ok {
		if detail == "" {
			return "Could not compact the database. Check disk space and file permissions, then retry.", true
		}
		if surface == CLI {
			return "Could not compact the database (" + detail + "). Check disk space and permissions, then retry `xocode doctor --fix`.", true
		}
		return "Could not compact the database (" + detail + "). Check disk space and permissions, then press f to retry.", true
	}
	return "", false
}

func formatWorkspaceMissingError(surface Surface, missingErr *orchestrator.WorkspaceMissingError) string {
	path := strings.TrimSpace(missingErr.Path)
	if missingErr.Kind == orchestrator.WorkspaceTargetWorktree {
		if path != "" {
			return fmt.Sprintf("Thread worktree %q is missing or unreachable. Restore the worktree or start a new thread.", path)
		}
		return "Thread worktree is missing or unreachable. Restore the worktree or start a new thread."
	}
	var guidance string
	switch {
	case surface == TUI && missingErr.ProjectID != "":
		guidance = fmt.Sprintf("Reconnect the drive, run /project relocate, or run `xocode project relocate %s <new-path>`.", missingErr.ProjectID)
	case surface == TUI:
		guidance = "Reconnect the drive or run /project relocate."
	case missingErr.ProjectID != "":
		guidance = fmt.Sprintf("Reconnect the drive or run `xocode project relocate %s <new-path>`.", missingErr.ProjectID)
	default:
		guidance = "Reconnect the drive or relocate the project with `xocode project relocate`."
	}
	if path != "" {
		return fmt.Sprintf("Workspace folder %q is missing or unreachable. %s", path, guidance)
	}
	return "Workspace folder is missing or unreachable. " + guidance
}

func formatInvalidRelocateTargetError(targetErr *orchestrator.InvalidRelocateTargetError) string {
	path := strings.TrimSpace(targetErr.Path)
	if targetErr.NotDir {
		return fmt.Sprintf("Target path %q is not a directory. Provide an existing directory and try again.", path)
	}
	if path != "" {
		return fmt.Sprintf("Target directory %q does not exist or is unreachable. Check the path and provide an existing directory.", path)
	}
	return "Target directory does not exist. Provide an existing directory and try again."
}

func stripWorkspaceMissingPrefix(s string) string {
	cleaned := strings.TrimPrefix(s, orchestrator.ErrWorkspaceMissing.Error()+": ")
	cleaned = strings.TrimPrefix(cleaned, orchestrator.ErrWorkspaceMissing.Error())
	return stripInternalPrefixes(cleaned)
}

func stripInvalidRelocateTargetPrefix(s string) string {
	cleaned := strings.TrimPrefix(s, orchestrator.ErrInvalidRelocateTarget.Error()+": ")
	cleaned = strings.TrimPrefix(cleaned, orchestrator.ErrInvalidRelocateTarget.Error())
	return stripInternalPrefixes(cleaned)
}

func stripInternalPrefixes(s string) string {
	for _, prefix := range []string{
		"orchestrator: ",
		"doctor vacuum: ",
		"acp registry: ",
	} {
		s = strings.TrimPrefix(s, prefix)
	}
	return strings.TrimSpace(s)
}
