package pi

import (
	"bytes"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	ExtensionFilename  = "pi-t3-mcp-extension.ts"
	EnvMCPURL          = "T3_MCP_URL"
	EnvMCPBearerToken  = "T3_MCP_BEARER_TOKEN"
	EnvRuntimeMode     = "T3_PI_RUNTIME_MODE"
	EnvExtensionPath   = "T3_PI_MCP_EXTENSION_PATH"
	EnvThreadID        = "T3CODE_THREAD_ID"
	ServiceTierCommand = "t3-service-tier"
)

var FileChangeTools = []string{"edit", "write"}

//go:embed pi-t3-mcp-extension.ts
var extensionSource string

func ExtensionSource() string {
	return extensionSource
}

var reservedLaunchArguments = map[string]struct{}{
	"--continue":    {},
	"-c":            {},
	"--export":      {},
	"--fork":        {},
	"--help":        {},
	"-h":            {},
	"--list-models": {},
	"--mode":        {},
	"--no-session":  {},
	"--print":       {},
	"-p":            {},
	"--resume":      {},
	"-r":            {},
	"--session":     {},
	"--session-id":  {},
	"--version":     {},
	"-v":            {},
}

var argumentsWithValues = map[string]struct{}{
	"--api-key":              {},
	"--append-system-prompt": {},
	"--exclude-tools":        {},
	"-xt":                    {},
	"--extension":            {},
	"-e":                     {},
	"--model":                {},
	"--models":               {},
	"--name":                 {},
	"-n":                     {},
	"--prompt-template":      {},
	"--provider":             {},
	"--session-dir":          {},
	"--skill":                {},
	"--system-prompt":        {},
	"--theme":                {},
	"--thinking":             {},
	"--tools":                {},
	"-t":                     {},
	"--tui-mode":             {},
	"--use-theme":            {},
}

var argumentsWithoutValues = map[string]struct{}{
	"--approve":             {},
	"-a":                    {},
	"--no-approve":          {},
	"-na":                   {},
	"--no-builtin-tools":    {},
	"-nbt":                  {},
	"--no-context-files":    {},
	"-nc":                   {},
	"--no-extensions":       {},
	"-ne":                   {},
	"--no-prompt-templates": {},
	"-np":                   {},
	"--no-skills":           {},
	"-ns":                   {},
	"--no-themes":           {},
	"--no-tools":            {},
	"-nt":                   {},
	"--offline":             {},
	"--verbose":             {},
}

func TokenizeCLIArgs(input string) []string {
	if input == "" {
		return nil
	}
	var tokens []string
	var current strings.Builder
	var quote byte
	quoted := false

	for i := 0; i < len(input); i++ {
		ch := input[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
				quoted = true
			} else if ch == '\\' && quote == '"' {
				if i+1 < len(input) {
					next := input[i+1]
					if next == '"' || next == '\\' || next == '$' || next == '`' {
						current.WriteByte(next)
						i++
						continue
					}
				}
				current.WriteByte(ch)
			} else {
				current.WriteByte(ch)
			}
			continue
		}

		if ch == '\'' || ch == '"' {
			quote = ch
			quoted = true
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f' || ch == '\v' {
			if current.Len() > 0 || quoted {
				tokens = append(tokens, current.String())
				current.Reset()
				quoted = false
			}
			continue
		}
		if ch == '\\' {
			if i+1 < len(input) {
				next := input[i+1]
				if next == ' ' || next == '\t' || next == '\n' || next == '\r' || next == '\f' || next == '\v' || next == '\'' || next == '"' {
					current.WriteByte(next)
					i++
					continue
				}
			}
			current.WriteByte(ch)
			continue
		}
		current.WriteByte(ch)
	}

	if current.Len() > 0 || quoted {
		tokens = append(tokens, current.String())
	}
	return tokens
}

func ResolveLaunchArgs(launchArgs string) ([]string, error) {
	return ValidateLaunchArgs(TokenizeCLIArgs(launchArgs))
}

func ValidateLaunchArgs(raw []string) ([]string, error) {
	args := normalizeBuiltInEqualsArguments(raw)
	hasProvider := false
	hasModel := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if reserved, ok := matchReservedArgument(arg); ok {
			return nil, fmt.Errorf("Pi launch argument '%s' is controlled by T3 Code and cannot be overridden.", reserved)
		}
		if arg == "--" {
			return nil, fmt.Errorf("Pi launch arguments cannot include positional prompts.")
		}
		if _, takesValue := argumentsWithValues[arg]; takesValue {
			if i+1 >= len(args) {
				return nil, fmt.Errorf("Pi launch argument '%s' requires a value.", arg)
			}
			if arg == "--provider" {
				hasProvider = true
			}
			if arg == "--model" {
				hasModel = true
			}
			i++
			continue
		}
		if _, noValue := argumentsWithoutValues[arg]; noValue || (strings.HasPrefix(arg, "--") && strings.Contains(arg, "=")) {
			continue
		}
		if strings.HasPrefix(arg, "--") {
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && !strings.HasPrefix(args[i+1], "@") {
				i++
			}
			continue
		}
		if strings.HasPrefix(arg, "-") {
			return nil, fmt.Errorf("Pi launch argument '%s' is not supported by T3 Code.", arg)
		}
		return nil, fmt.Errorf("Pi launch arguments cannot include positional prompt '%s'.", arg)
	}

	if hasProvider && !hasModel {
		return nil, fmt.Errorf("Pi launch argument '--provider' requires '--model'.")
	}
	return args, nil
}

func matchReservedArgument(arg string) (string, bool) {
	if _, ok := reservedLaunchArguments[arg]; ok {
		return arg, true
	}
	for reserved := range reservedLaunchArguments {
		if strings.HasPrefix(reserved, "--") && strings.HasPrefix(arg, reserved+"=") {
			return reserved, true
		}
	}
	return "", false
}

func normalizeBuiltInEqualsArguments(args []string) []string {
	out := make([]string, 0, len(args))
	for _, arg := range args {
		eq := strings.IndexByte(arg, '=')
		if eq > 0 {
			option := arg[:eq]
			if _, ok := argumentsWithValues[option]; ok {
				out = append(out, option, arg[eq+1:])
				continue
			}
		}
		out = append(out, arg)
	}
	return out
}

func MaterializeExtension(cacheDir string) (string, error) {
	if strings.TrimSpace(cacheDir) == "" {
		cacheDir = filepath.Join(os.TempDir(), "xocode-pi-extensions")
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", fmt.Errorf("create pi extension cache dir: %w", err)
	}
	dest := filepath.Join(cacheDir, ExtensionFilename)
	if existing, err := os.ReadFile(dest); err == nil && string(existing) == extensionSource {
		return dest, nil
	}
	stagingDir, err := os.MkdirTemp(cacheDir, "pi-ext-*")
	if err != nil {
		return "", fmt.Errorf("create pi extension staging dir: %w", err)
	}
	defer os.RemoveAll(stagingDir)

	staging := filepath.Join(stagingDir, ExtensionFilename)
	if err := os.WriteFile(staging, []byte(extensionSource), 0o600); err != nil {
		return "", fmt.Errorf("write pi extension staging file: %w", err)
	}
	var renameErr error
	for range 4 {
		renameErr = os.Rename(staging, dest)
		if renameErr == nil {
			return dest, nil
		}
	}
	return "", fmt.Errorf("install pi extension: %w", renameErr)
}

type LaunchBuildOptions struct {
	LaunchArgs        []string
	BaseEnv           []string
	Tools             *provider.ToolServer
	ExtensionPath     string
	SessionPath       string
	ThreadID          domain.ThreadID
	Ephemeral         bool
	ShortLived        bool
	DisableExtensions bool
	DisableTools      bool
	RuntimeMode       domain.RuntimeMode
}

func BuildRPCLaunch(opts LaunchBuildOptions) (args []string, env []string) {
	hasT3Extension := !opts.DisableExtensions && strings.TrimSpace(opts.ExtensionPath) != ""
	hasT3MCP := hasT3Extension && opts.Tools != nil && strings.TrimSpace(opts.Tools.URL) != ""

	filtered := opts.LaunchArgs
	if opts.DisableExtensions {
		filtered = withoutExplicitExtensions(filtered)
	}
	if opts.DisableTools {
		filtered = withoutToolSelectionArgs(filtered)
	}

	args = make([]string, 0, len(filtered)+10)
	args = append(args, "--mode", "rpc")
	switch {
	case opts.Ephemeral:
		args = append(args, "--no-session")
	case strings.TrimSpace(opts.SessionPath) != "":
		args = append(args, "--session", opts.SessionPath)
	}
	args = append(args, filtered...)
	if opts.ShortLived && !containsString(filtered, "--offline") {
		args = append(args, "--offline")
	}
	if opts.DisableExtensions {
		args = append(args, "--no-extensions")
	}
	if opts.DisableTools {
		args = append(args, "--no-tools")
	}
	if hasT3Extension && !hasExplicitExtension(args, opts.ExtensionPath) {
		args = append(args, "--extension", opts.ExtensionPath)
	}

	env = scrubEnv(opts.BaseEnv, EnvMCPURL, EnvMCPBearerToken, EnvExtensionPath, EnvRuntimeMode)
	if opts.ThreadID != "" {
		env = setEnvVar(env, EnvThreadID, string(opts.ThreadID))
	}
	if hasT3Extension {
		env = setEnvVar(env, EnvExtensionPath, opts.ExtensionPath)
		if opts.RuntimeMode != "" {
			mode := opts.RuntimeMode
			if mode == domain.RuntimeModeAuto {
				mode = domain.RuntimeModeApprovalRequired
			}
			env = setEnvVar(env, EnvRuntimeMode, string(mode))
		}
	}
	if hasT3MCP {
		env = setEnvVar(env, EnvMCPURL, opts.Tools.URL)
		token := strings.TrimPrefix(opts.Tools.Token, "Bearer ")
		env = setEnvVar(env, EnvMCPBearerToken, token)
	}
	return args, env
}

func normalizedPath(value string) string {
	return strings.TrimRight(strings.ReplaceAll(value, "\\", "/"), "/")
}

func hasExplicitExtension(args []string, extensionPath string) bool {
	wanted := normalizedPath(extensionPath)
	for i := 0; i < len(args); i++ {
		if args[i] != "--extension" && args[i] != "-e" {
			continue
		}
		if i+1 < len(args) && normalizedPath(args[i+1]) == wanted {
			return true
		}
		i++
	}
	return false
}

func withoutExplicitExtensions(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--extension" || arg == "-e" {
			i++
			continue
		}
		if strings.HasPrefix(arg, "--extension=") || strings.HasPrefix(arg, "-e=") {
			continue
		}
		out = append(out, arg)
	}
	return out
}

func withoutToolSelectionArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--tools" || arg == "-t" || arg == "--exclude-tools" || arg == "-xt" {
			i++
			continue
		}
		if arg == "--no-tools" || arg == "-nt" || arg == "--no-builtin-tools" || arg == "-nbt" ||
			strings.HasPrefix(arg, "--tools=") || strings.HasPrefix(arg, "-t=") ||
			strings.HasPrefix(arg, "--exclude-tools=") || strings.HasPrefix(arg, "-xt=") {
			continue
		}
		out = append(out, arg)
	}
	return out
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func scrubEnv(base []string, dropKeys ...string) []string {
	src := base
	if len(src) == 0 {
		src = os.Environ()
	}
	drop := make(map[string]struct{}, len(dropKeys))
	for _, key := range dropKeys {
		drop[strings.ToUpper(key)] = struct{}{}
	}
	out := make([]string, 0, len(src)+4)
	for _, entry := range src {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		if _, remove := drop[strings.ToUpper(entry[:eq])]; remove {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func setEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	upperKey := strings.ToUpper(key)
	for i, entry := range env {
		eq := strings.IndexByte(entry, '=')
		if eq > 0 && strings.ToUpper(entry[:eq]) == upperKey {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

func mergeEnv(base []string, overrides []string) []string {
	out := append([]string(nil), base...)
	if len(out) == 0 {
		out = os.Environ()
	}
	for _, entry := range overrides {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		out = setEnvVar(out, entry[:eq], entry[eq+1:])
	}
	return out
}

type CompactCommand struct {
	CustomInstructions string
}

func ParseCompactCommand(text string) (*CompactCommand, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "/compact" {
		return &CompactCommand{}, true
	}
	if !strings.HasPrefix(trimmed, "/compact") {
		return nil, false
	}
	rest := trimmed[len("/compact"):]
	if len(rest) == 0 {
		return &CompactCommand{}, true
	}
	if rest[0] != ' ' && rest[0] != '\t' && rest[0] != '\n' && rest[0] != '\r' {
		return nil, false
	}
	return &CompactCommand{CustomInstructions: strings.TrimSpace(rest)}, true
}

func ImageMIMETypeFromBytes(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}):
		return "image/png"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp"
	default:
		return ""
	}
}
