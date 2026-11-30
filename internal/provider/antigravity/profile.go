package antigravity

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	AuthStdoutPrefix      = "Open the following link to authenticate the ACP server: "
	AuthBrowserMarker     = "__T3_ANTIGRAVITY_AUTH_URL__"
	SignInRequiredMessage = "Sign in to Antigravity in Settings before you continue."
	AppDataDirName        = "antigravity-acp"

	browserPreflightURL     = "https://example.invalid/t3-antigravity-browser-preflight"
	browserPreflightTimeout = 30 * time.Second
	defaultSSHConnection    = "127.0.0.1 0 127.0.0.1 0"
)

var removedEnvironmentKeys = map[string]struct{}{
	"GEMINI_API_KEY":                 {},
	"GOOGLE_API_KEY":                 {},
	"GOOGLE_APPLICATION_CREDENTIALS": {},
	"GOOGLE_CLOUD_PROJECT":           {},
	"GOOGLE_CLOUD_LOCATION":          {},
	"GOOGLE_CLOUD_QUOTA_PROJECT":     {},
	"GOOGLE_GENAI_USE_VERTEXAI":      {},
	"GCLOUD_PROJECT":                 {},
	"CLOUDSDK_CORE_PROJECT":          {},
	"AGY_ACP_CCPA_PROJECT":           {},
	"AGY_ACP_ENABLE_OAUTH":           {},
	"GEMINI_HOME":                    {},
	"AGY_ACP_FORCE_FILE_STORAGE":     {},
	"AGY_CLI_DISABLE_AUTO_UPDATE":    {},
	"BROWSER":                        {},
	"PYTHONUNBUFFERED":               {},
	"ELECTRON_RUN_AS_NODE":           {},
	"CHROME_CRASHPAD_PIPE_NAME":      {},
}

type InstanceDirectories struct {
	Profile     string
	RuntimeTemp string
}

type Profile struct {
	Platform       string
	GeminiHome     string
	ACPDirectory   string
	TokenPath      string
	BrowserCommand string
	CABundlePath   string
}

type ProfileInput struct {
	ProfileDirectory     string
	BaseEnv              map[string]string
	Platform             string
	Auth                 AuthConfig
	UserHome             string
	BrowserHelperCommand string
	SkipBrowserPreflight bool
}

type profileSettingsFile struct {
	Auth profileSettingsAuth `json:"auth"`
	GCP  *profileSettingsGCP `json:"gcp,omitempty"`
}

type profileSettingsAuth struct {
	Type string `json:"type"`
}

type profileSettingsGCP struct {
	Project  string `json:"project,omitempty"`
	Location string `json:"location,omitempty"`
}

var linuxCABundleCandidates = []string{
	"/etc/ssl/certs/ca-bundle.crt",
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/ssl/cert.pem",
}

func ResolveInstanceDirectories(stateDir string, instanceID domain.ProviderInstanceID) InstanceDirectories {
	sum := sha256.Sum256([]byte(string(instanceID)))
	key := hex.EncodeToString(sum[:])
	return InstanceDirectories{
		Profile:     filepath.Join(stateDir, "providers", "antigravity", key),
		RuntimeTemp: filepath.Join(stateDir, "antigravity-tmp", key[:12]),
	}
}

func ResolveUserHome(platform string, env map[string]string, fallbackHome string) string {
	if platform == "windows" {
		if v := env["USERPROFILE"]; v != "" {
			return v
		}
		if drive, path := env["HOMEDRIVE"], env["HOMEPATH"]; drive != "" && path != "" {
			return drive + path
		}
		return fallbackHome
	}
	if v := env["HOME"]; v != "" {
		return v
	}
	return fallbackHome
}

func UserSkillDirectories(geminiHome string) [2]string {
	return [2]string{
		filepath.Join(geminiHome, "config", "skills"),
		filepath.Join(geminiHome, "antigravity-cli", "skills"),
	}
}

func ProfileSettingsJSON(auth AuthConfig) ([]byte, error) {
	auth = normalizeAuthConfig(auth)
	payload := profileSettingsFile{
		Auth: profileSettingsAuth{Type: string(auth.AuthMethod)},
	}
	if auth.GCPProject != "" || auth.GCPLocation != "" {
		payload.GCP = &profileSettingsGCP{
			Project:  auth.GCPProject,
			Location: auth.GCPLocation,
		}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func BuildEnvironment(profile Profile, baseEnv map[string]string, auth AuthConfig) map[string]string {
	auth = normalizeAuthConfig(auth)
	env := make(map[string]string, len(baseEnv)+10)
	for k, v := range baseEnv {
		if _, removed := removedEnvironmentKeys[strings.ToUpper(k)]; !removed {
			env[k] = v
		}
	}

	switch auth.AuthMethod {
	case AuthMethodGeminiAPIKey:
		if auth.APIKey != "" {
			env["GEMINI_API_KEY"] = auth.APIKey
		}
	case AuthMethodAgentPlatform:
		if auth.APIKey != "" {
			env["GOOGLE_API_KEY"] = auth.APIKey
		}
	}

	if profile.CABundlePath != "" && !hasEnvKey(baseEnv, "SSL_CERT_FILE") && !hasEnvKey(baseEnv, "SSL_CERT_DIR") {
		env["SSL_CERT_FILE"] = profile.CABundlePath
	}

	if auth.AuthMethod == AuthMethodOAuthPersonal {
		sshConn := lookupEnvValue(baseEnv, "SSH_CONNECTION")
		if sshConn == "" {
			sshConn = defaultSSHConnection
		}
		env["SSH_CONNECTION"] = sshConn
	}

	env["GEMINI_HOME"] = profile.GeminiHome
	env["AGY_ACP_FORCE_FILE_STORAGE"] = "1"
	env["AGY_CLI_DISABLE_AUTO_UPDATE"] = "true"
	env["BROWSER"] = profile.BrowserCommand
	env["PYTHONUNBUFFERED"] = "1"
	env["ELECTRON_RUN_AS_NODE"] = "1"
	return env
}

func BuildSpawnSpec(executablePath string, profile Profile, cwd string, baseEnv map[string]string, auth AuthConfig) acp.ProcessSpec {
	extendEnv := false
	return acp.ProcessSpec{
		Command: executablePath,
		Args: []string{
			"acp",
			"--gemini-dir",
			profile.GeminiHome,
			"--app-data-dir",
			AppDataDirName,
		},
		Cwd:       cwd,
		Env:       BuildEnvironment(profile, baseEnv, auth),
		ExtendEnv: &extendEnv,
	}
}

func PrepareProfile(ctx context.Context, input ProfileInput) (Profile, error) {
	platform := input.Platform
	if platform == "" {
		platform = runtime.GOOS
	}
	baseEnv := input.BaseEnv
	if baseEnv == nil {
		baseEnv = currentProcessEnv()
	}
	auth := normalizeAuthConfig(input.Auth)
	userHome := input.UserHome
	if userHome == "" {
		fallback, _ := os.UserHomeDir()
		userHome = ResolveUserHome(platform, baseEnv, fallback)
	}

	geminiHome, err := filepath.Abs(input.ProfileDirectory)
	if err != nil {
		return Profile{}, fmt.Errorf("resolve Antigravity profile directory: %w", err)
	}
	acpDir := filepath.Join(geminiHome, AppDataDirName)

	for _, dir := range []string{geminiHome, acpDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return Profile{}, fmt.Errorf("The Antigravity profile directory could not be created: %w", err)
		}
		if platform != "windows" {
			if err := os.Chmod(dir, 0o700); err != nil {
				return Profile{}, fmt.Errorf("The Antigravity profile directory permissions could not be set: %w", err)
			}
		}
	}

	browserCommand, helperPath, err := prepareBrowserHelper(geminiHome, platform, input.BrowserHelperCommand)
	if err != nil {
		return Profile{}, err
	}

	caBundlePath := ""
	if platform == "linux" {
		caBundlePath = detectLinuxCABundle(baseEnv)
	}

	profile := Profile{
		Platform:       platform,
		GeminiHome:     geminiHome,
		ACPDirectory:   acpDir,
		TokenPath:      filepath.Join(acpDir, "acp_token.json"),
		BrowserCommand: browserCommand,
		CABundlePath:   caBundlePath,
	}

	if !input.SkipBrowserPreflight && helperPath != "" {
		env := BuildEnvironment(profile, baseEnv, auth)
		if err := verifyBrowserHelper(ctx, helperPath, env); err != nil {
			return Profile{}, err
		}
	}

	settingsBytes, err := ProfileSettingsJSON(auth)
	if err != nil {
		return Profile{}, fmt.Errorf("encode Antigravity profile settings: %w", err)
	}
	if err := writeFileAtomically(filepath.Join(acpDir, "settings.json"), settingsBytes, 0o600); err != nil {
		return Profile{}, fmt.Errorf("The Antigravity profile settings could not be written: %w", err)
	}

	if userHome != "" {
		linkUserConfig(geminiHome, userHome, platform)
	}

	return profile, nil
}

func prepareBrowserHelper(geminiHome, platform, override string) (string, string, error) {
	if strings.TrimSpace(override) != "" {
		if err := validateBrowserCommand(override, platform); err != nil {
			return "", "", err
		}
		return override, "", nil
	}

	helperPath := filepath.Join(geminiHome, "t3-browser-helper.sh")
	script := "#!/bin/sh\n" +
		"url=\"$1\"\n" +
		"escaped=$(printf '%s' \"$url\" | sed 's/\\\\/\\\\\\\\/g; s/\"/\\\\\"/g')\n" +
		"printf '" + AuthBrowserMarker + "\"%s\"\\n' \"$escaped\" >&2\n" +
		"exit 0\n"
	if err := writeFileAtomically(helperPath, []byte(script), 0o700); err != nil {
		return "", "", fmt.Errorf("Antigravity browser suppression helper could not be written: %w", err)
	}

	execPath := helperPath
	if platform == "windows" {
		execPath = strings.ReplaceAll(execPath, "\\", "/")
	}
	if strings.ContainsAny(execPath, "\r\n\x00") || strings.Contains(execPath, "%s") {
		return "", "", errors.New("The T3 runtime path cannot be used to suppress Antigravity browser launches.")
	}
	cmd := quoteBrowserArgument(execPath) + " " + quoteBrowserArgument("%s")
	if err := validateBrowserCommand(cmd, platform); err != nil {
		return "", "", err
	}
	return cmd, helperPath, nil
}

func validateBrowserCommand(cmd, platform string) error {
	sep := ":"
	if platform == "windows" {
		sep = ";"
	}
	if strings.Contains(cmd, sep) || strings.ContainsAny(cmd, "\r\n\x00") {
		return errors.New("The T3 runtime path cannot be used to suppress Antigravity browser launches.")
	}
	return nil
}

func quoteBrowserArgument(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

func verifyBrowserHelper(ctx context.Context, helperPath string, env map[string]string) error {
	preflightCtx, cancel := context.WithTimeout(ctx, browserPreflightTimeout)
	defer cancel()

	cmd := exec.CommandContext(preflightCtx, helperPath, browserPreflightURL)
	cmd.Env = mapToEnvSlice(env)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(preflightCtx.Err(), context.DeadlineExceeded) {
			return errors.New("Antigravity browser suppression verification timed out.")
		}
		return errors.New("Antigravity browser suppression could not be verified.")
	}
	expected := fmt.Sprintf("%s%q\n", AuthBrowserMarker, browserPreflightURL)
	if stdout.Len() != 0 || stderr.String() != expected {
		return errors.New("Antigravity browser suppression could not be verified.")
	}
	return nil
}

func detectLinuxCABundle(baseEnv map[string]string) string {
	candidates := make([]string, 0, 1+len(linuxCABundleCandidates))
	if nixCert := baseEnv["NIX_SSL_CERT_FILE"]; nixCert != "" {
		candidates = append(candidates, nixCert)
	}
	candidates = append(candidates, linuxCABundleCandidates...)
	for _, candidate := range candidates {
		if !filepath.IsAbs(candidate) {
			continue
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func linkUserConfig(profileDir, userHome, platform string) {
	userGemini := filepath.Join(userHome, ".gemini")
	links := UserSkillDirectories(profileDir)
	targets := UserSkillDirectories(userGemini)

	type linkEntry struct {
		link   string
		target string
	}
	entries := []linkEntry{
		{link: links[0], target: targets[0]},
		{link: links[1], target: targets[1]},
	}
	if platform != "windows" {
		configFiles := [][]string{
			{"AGENTS.md"},
			{"GEMINI.md"},
			{"config", "skills.json"},
		}
		for _, segs := range configFiles {
			entries = append(entries, linkEntry{
				link:   filepath.Join(append([]string{profileDir}, segs...)...),
				target: filepath.Join(append([]string{userGemini}, segs...)...),
			})
		}
	}

	for _, entry := range entries {
		syncSymlink(entry.link, entry.target)
	}
}

func syncSymlink(link, target string) {
	if _, err := os.Stat(target); err != nil {
		if _, lerr := os.Readlink(link); lerr == nil {
			_ = os.Remove(link)
		}
		return
	}

	if existing, err := os.Readlink(link); err == nil {
		resolved := existing
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Clean(filepath.Join(filepath.Dir(link), existing))
		}
		if resolved == target {
			return
		}
		if err := os.Remove(link); err != nil {
			return
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		// os.Remove refuses non-empty directories, keeping user content safe while clearing empty placeholders.
		if err := os.Remove(link); err != nil {
			return
		}
	}

	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		return
	}
	_ = os.Symlink(target, link)
}

func currentProcessEnv() map[string]string {
	entries := os.Environ()
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}

func mergeEnvMaps(base, overlay map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

func mapToEnvSlice(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

func hasEnvKey(env map[string]string, name string) bool {
	for k := range env {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

func lookupEnvValue(env map[string]string, name string) string {
	if v, ok := env[name]; ok {
		return v
	}
	for k, v := range env {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

func writeFileAtomically(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
