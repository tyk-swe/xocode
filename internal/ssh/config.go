package ssh

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/tyk-swe/xocode/internal/proc"
)

const (
	DefaultSSHBin       = "ssh"
	defaultConfigTimout = 10 * time.Second
)

type ResolvedConfig struct {
	Target             string
	HostName           string
	User               string
	Port               int
	IdentityFiles      []string
	ProxyJump          string
	ControlPath        string
	ControlMaster      string
	ControlMasterAlive bool
}

func ValidateTarget(target string) error {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return errors.New("ssh target is required")
	}
	if strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("invalid ssh target %q: must not start with '-'", target)
	}
	for _, r := range trimmed {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("invalid ssh target %q: must not contain whitespace or control characters", target)
		}
	}
	return nil
}

func ResolveConfig(ctx context.Context, sshBin, target string) (ResolvedConfig, error) {
	if err := ValidateTarget(target); err != nil {
		return ResolvedConfig{}, err
	}
	bin := cmp.Or(strings.TrimSpace(sshBin), DefaultSSHBin)
	runCtx, cancel := context.WithTimeout(ctx, defaultConfigTimout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin,
		"-G",
		"-o", "BatchMode=yes",
		"-o", "RequestTTY=no",
		"-o", "RemoteCommand=none",
		"--", target,
	)
	proc.KillGroupOnCancel(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return ResolvedConfig{}, ClassifyError(target, ResolvedConfig{Target: target}, stderr.String(), fmt.Errorf("resolve ssh config for %q: %w", target, err))
	}

	cfg := ParseSSHConfigOutput(target, stdout.String())
	if cfg.ControlPath != "" && !strings.EqualFold(cfg.ControlPath, "none") {
		cfg.ControlMasterAlive = CheckControlMaster(runCtx, bin, target)
	}
	return cfg, nil
}

func ParseSSHConfigOutput(target, output string) ResolvedConfig {
	cfg := ResolvedConfig{
		Target: target,
		Port:   22,
	}
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		key, val, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		val = strings.TrimSpace(val)
		switch key {
		case "hostname":
			cfg.HostName = val
		case "user":
			cfg.User = val
		case "port":
			if p, err := strconv.Atoi(val); err == nil && p > 0 && p <= 65535 {
				cfg.Port = p
			}
		case "identityfile":
			if val != "" && !strings.EqualFold(val, "none") {
				cfg.IdentityFiles = append(cfg.IdentityFiles, val)
			}
		case "proxyjump":
			if !strings.EqualFold(val, "none") {
				cfg.ProxyJump = val
			}
		case "controlpath":
			cfg.ControlPath = val
		case "controlmaster":
			cfg.ControlMaster = val
		}
	}
	return cfg
}

func CheckControlMaster(ctx context.Context, sshBin, target string) bool {
	bin := cmp.Or(strings.TrimSpace(sshBin), DefaultSSHBin)
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, bin,
		"-O", "check",
		"-o", "BatchMode=yes",
		"-o", "RequestTTY=no",
		"-o", "RemoteCommand=none",
		"--", target,
	)
	proc.KillGroupOnCancel(cmd)
	return cmd.Run() == nil
}

func BaseArgs(cfg ResolvedConfig, extraOpts ...string) []string {
	args := []string{
		"-T",
		"-o", "BatchMode=yes",
		"-o", "RequestTTY=no",
		"-o", "RemoteCommand=none",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
	}
	if cfg.ControlMasterAlive {
		args = append(args, "-o", "ControlMaster=no")
	} else {
		args = append(args, "-o", "ControlMaster=no", "-o", "ControlPath=none")
	}
	args = append(args, extraOpts...)
	return args
}

type ErrorKind string

const (
	ErrKindUnknown      ErrorKind = "unknown"
	ErrKindHostKey      ErrorKind = "host_key"
	ErrKindAuth         ErrorKind = "auth"
	ErrKindConnectivity ErrorKind = "connectivity"
)

type ClassifiedError struct {
	Kind    ErrorKind
	Target  string
	Message string
	Stderr  string
	Cause   error
}

func (e *ClassifiedError) Error() string { return e.Message }
func (e *ClassifiedError) Unwrap() error { return e.Cause }

func ClassifyError(target string, cfg ResolvedConfig, stderr string, cause error) error {
	cleanErr := strings.TrimSpace(stderr)
	lower := strings.ToLower(cleanErr)
	endpointHint := cmp.Or(cfg.HostName, target)
	if cfg.Port > 0 && cfg.Port != 22 {
		endpointHint = fmt.Sprintf("%s:%d", endpointHint, cfg.Port)
	}

	switch {
	case strings.Contains(lower, "remote host identification has changed") ||
		strings.Contains(lower, "offending") && strings.Contains(lower, "key"):
		return &ClassifiedError{
			Kind:   ErrKindHostKey,
			Target: target,
			Message: fmt.Sprintf(
				"ssh host key for %q (%s) changed; verify the host fingerprint and update ~/.ssh/known_hosts (e.g. `ssh-keygen -R %s` then `ssh %s`)",
				target, endpointHint, cmp.Or(cfg.HostName, target), target,
			),
			Stderr: cleanErr,
			Cause:  cause,
		}
	case strings.Contains(lower, "host key verification failed") ||
		strings.Contains(lower, "are you sure you want to continue connecting") ||
		strings.Contains(lower, "no matching host key type"):
		return &ClassifiedError{
			Kind:   ErrKindHostKey,
			Target: target,
			Message: fmt.Sprintf(
				"ssh host key for %q (%s) is not trusted; run `ssh %s` once interactively to verify and add it to ~/.ssh/known_hosts",
				target, endpointHint, target,
			),
			Stderr: cleanErr,
			Cause:  cause,
		}
	case strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "too many authentication failures") ||
		strings.Contains(lower, "no more authentication methods") ||
		strings.Contains(lower, "agent refused operation") ||
		strings.Contains(lower, "sign_and_send_pubkey"):
		return &ClassifiedError{
			Kind:   ErrKindAuth,
			Target: target,
			Message: fmt.Sprintf(
				"ssh authentication failed for %q (%s); unlock your SSH agent (`ssh-add`) or verify your SSH key and ~/.ssh/config entry",
				target, endpointHint,
			),
			Stderr: cleanErr,
			Cause:  cause,
		}
	case strings.Contains(lower, "could not resolve hostname") ||
		strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "connection timed out") ||
		strings.Contains(lower, "operation timed out") ||
		strings.Contains(lower, "no route to host") ||
		strings.Contains(lower, "network is unreachable"):
		detail := fmt.Sprintf("cannot reach ssh host %q (%s)", target, endpointHint)
		if cfg.ProxyJump != "" {
			detail += fmt.Sprintf(" via ProxyJump %s", cfg.ProxyJump)
		}
		if cleanErr != "" {
			detail += ": " + firstLine(cleanErr)
		}
		return &ClassifiedError{
			Kind:    ErrKindConnectivity,
			Target:  target,
			Message: detail,
			Stderr:  cleanErr,
			Cause:   cause,
		}
	default:
		msg := fmt.Sprintf("ssh command for %q failed", target)
		if cleanErr != "" {
			msg += ": " + firstLine(cleanErr)
		} else if cause != nil {
			msg += ": " + cause.Error()
		}
		return &ClassifiedError{
			Kind:    ErrKindUnknown,
			Target:  target,
			Message: msg,
			Stderr:  cleanErr,
			Cause:   cause,
		}
	}
}

func firstLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return strings.TrimSpace(s)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
