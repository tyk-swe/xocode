package antigravity

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	ExpectedAgentName = "Antigravity ACP Server"
	CLIManifestBase   = "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests"
)

var (
	OpenModelAccessRelease = [3]int{1, 5, 1}
	PromptSteeringRelease  = [3]int{1, 5, 0}

	cliBinaryNamePattern  = regexp.MustCompile(`(?i)^(?:agy|antigravity)(?:\.(?:exe|cmd|bat))?$`)
	versionPattern        = regexp.MustCompile(`^(?:v|agy_acp_server_)?(\d+)\.(\d+)\.(\d+)`)
	releaseVersionPattern = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	sha512Pattern         = regexp.MustCompile(`^[a-fA-F0-9]{128}$`)
	buildNumberPrefix     = regexp.MustCompile(`^\d+/`)
)

type ExecutableSource string

const (
	SourceOverride ExecutableSource = "override"
	SourceManaged  ExecutableSource = "managed"
	SourcePath     ExecutableSource = "path"
)

type ResolvedExecutable struct {
	ExecutablePath          string
	Source                  ExecutableSource
	Version                 string
	ManagedVersionDirectory string
}

type CLIReleaseAsset struct {
	Version        string
	URL            string
	SHA512         string
	ExecutableName string
	Format         string // "tar.gz" | "executable"
}

func ParseVersion(raw string) ([3]int, bool) {
	m := versionPattern.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return [3]int{}, false
	}
	major, err1 := strconv.Atoi(m[1])
	minor, err2 := strconv.Atoi(m[2])
	patch, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return [3]int{}, false
	}
	return [3]int{major, minor, patch}, true
}

func compareVersionTriples(left, right [3]int) int {
	for i := range 3 {
		if left[i] < right[i] {
			return -1
		}
		if left[i] > right[i] {
			return 1
		}
	}
	return 0
}

func ServesT3Code(version string) bool {
	parsed, ok := ParseVersion(version)
	if !ok {
		return true
	}
	return compareVersionTriples(parsed, OpenModelAccessRelease) >= 0
}

func SteersWithPrompt(initResp *acp.InitializeResponse) bool {
	if initResp == nil || initResp.AgentInfo == nil {
		return false
	}
	parsed, ok := ParseVersion(initResp.AgentInfo.Version)
	return ok && compareVersionTriples(parsed, PromptSteeringRelease) >= 0
}

func AppendsSystemPrompt(initResp *acp.InitializeResponse) bool {
	if initResp == nil || initResp.AgentCapabilities == nil || initResp.AgentCapabilities.Meta == nil {
		return false
	}
	ext, ok := initResp.AgentCapabilities.Meta["antigravity"].(map[string]any)
	if !ok {
		return false
	}
	sp, ok := ext["systemPrompt"].(map[string]any)
	if !ok {
		return false
	}
	flag, ok := sp["append"].(bool)
	return ok && flag
}

func SessionMeta(initResp *acp.InitializeResponse, systemPromptAppend string) map[string]any {
	if systemPromptAppend == "" || !AppendsSystemPrompt(initResp) {
		return nil
	}
	return map[string]any{
		"antigravity": map[string]any{
			"systemPrompt": map[string]any{
				"append": systemPromptAppend,
			},
		},
	}
}

func IsAntigravityCLI(candidates ...string) bool {
	for _, candidate := range candidates {
		base := lastPathSegment(candidate)
		if cliBinaryNamePattern.MatchString(base) {
			return true
		}
	}
	return false
}

func lastPathSegment(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	idx := strings.LastIndexAny(trimmed, `/\`)
	if idx < 0 {
		return trimmed
	}
	return trimmed[idx+1:]
}

func CheckVersionIncompatibility(version string, source ExecutableSource, executablePath string) *provider.AdapterError {
	if strings.TrimSpace(version) == "" {
		return nil
	}
	action := fmt.Sprintf("Update the Antigravity executable at %s", executablePath)
	if source == SourceManaged || strings.TrimSpace(executablePath) == "" {
		action = "Update it in Antigravity setup"
	}
	advisory := provider.ResolveCompatibility(domain.DriverAntigravity, version)
	if refused := provider.BrokenRuntimeError(domain.DriverAntigravity, "Antigravity", version, advisory, action); refused != nil {
		return refused
	}
	if !ServesT3Code(version) {
		return &provider.AdapterError{
			Driver: domain.DriverAntigravity,
			Code:   "incompatible_runtime_version",
			Class:  domain.FailureClassValidationError,
			Message: fmt.Sprintf(
				"Antigravity %s only serves allowlisted editors, not T3 Code. %s to %d.%d.%d or newer, then retry.",
				version,
				action,
				OpenModelAccessRelease[0],
				OpenModelAccessRelease[1],
				OpenModelAccessRelease[2],
			),
			RefusedBeforePrompt: true,
			Err:                 provider.ErrUnsupported,
		}
	}
	return nil
}

func ValidateInitializeResponse(resp *acp.InitializeResponse, source ExecutableSource, executablePath string) error {
	if resp == nil || resp.AgentInfo == nil || resp.AgentInfo.Name != ExpectedAgentName {
		return &provider.AdapterError{
			Driver:              domain.DriverAntigravity,
			Code:                "invalid_agent_identity",
			Class:               domain.FailureClassValidationError,
			Message:             "The Antigravity runtime did not identify as Antigravity ACP Server.",
			RefusedBeforePrompt: true,
			Err:                 provider.ErrProtocol,
		}
	}
	if resp.ProtocolVersion != acp.ProtocolVersionV1 && resp.ProtocolVersion != acp.ProtocolVersionV2 {
		return &provider.AdapterError{
			Driver:              domain.DriverAntigravity,
			Code:                "unsupported_protocol_version",
			Class:               domain.FailureClassValidationError,
			Message:             fmt.Sprintf("Antigravity advertised unsupported ACP protocol version %d.", resp.ProtocolVersion),
			RefusedBeforePrompt: true,
			Err:                 provider.ErrProtocol,
		}
	}
	caps := resp.AgentCapabilities
	if caps == nil || !caps.LoadSession || caps.SessionCapabilities == nil || caps.SessionCapabilities.Resume == nil {
		return &provider.AdapterError{
			Driver:              domain.DriverAntigravity,
			Code:                "missing_session_capabilities",
			Class:               domain.FailureClassValidationError,
			Message:             "The Antigravity runtime does not advertise required loadSession and session/resume capabilities.",
			RefusedBeforePrompt: true,
			Err:                 provider.ErrUnsupported,
		}
	}
	if hasExplicitFalseLogout(caps.Meta) || hasExplicitFalseLogout(resp.Meta) {
		return &provider.AdapterError{
			Driver:              domain.DriverAntigravity,
			Code:                "missing_auth_logout",
			Class:               domain.FailureClassValidationError,
			Message:             "The Antigravity runtime does not advertise auth.logout capability.",
			RefusedBeforePrompt: true,
			Err:                 provider.ErrUnsupported,
		}
	}
	hasOAuthPersonal := false
	for _, m := range resp.AuthMethods {
		if m.EffectiveID() == string(AuthMethodOAuthPersonal) {
			hasOAuthPersonal = true
			break
		}
	}
	if !hasOAuthPersonal {
		return &provider.AdapterError{
			Driver:              domain.DriverAntigravity,
			Code:                "missing_oauth_personal",
			Class:               domain.FailureClassValidationError,
			Message:             "The Antigravity runtime does not advertise oauth-personal authentication.",
			RefusedBeforePrompt: true,
			Err:                 provider.ErrUnsupported,
		}
	}
	if refused := CheckVersionIncompatibility(resp.AgentInfo.Version, source, executablePath); refused != nil {
		return refused
	}
	return nil
}

func hasExplicitFalseLogout(meta map[string]any) bool {
	if meta == nil {
		return false
	}
	authObj, ok := meta["auth"].(map[string]any)
	if !ok {
		return false
	}
	v, exists := authObj["logout"]
	if !exists {
		return false
	}
	b, isBool := v.(bool)
	return isBool && !b
}

type rawInitializeResult struct {
	ProtocolVersion   int                 `json:"protocolVersion"`
	AgentInfo         *acp.Implementation `json:"agentInfo"`
	Info              *acp.Implementation `json:"info"`
	AuthMethods       []acp.AuthMethod    `json:"authMethods"`
	AgentCapabilities *struct {
		LoadSession         bool                     `json:"loadSession"`
		SessionCapabilities *acp.SessionCapabilities `json:"sessionCapabilities"`
		Auth                *struct {
			Logout json.RawMessage `json:"logout"`
		} `json:"auth"`
	} `json:"agentCapabilities"`
	Capabilities *struct {
		Session *struct {
			Resume json.RawMessage `json:"resume"`
		} `json:"session"`
		Auth *struct {
			Logout json.RawMessage `json:"logout"`
		} `json:"auth"`
	} `json:"capabilities"`
}

func rawJSONTruthy(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != "false"
}

func ValidateRawInitialize(raw json.RawMessage, expectedVersion string) error {
	var parsed rawInitializeResult
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return fmt.Errorf("decode Antigravity initialize response: %w", err)
	}
	info := parsed.AgentInfo
	if info == nil {
		info = parsed.Info
	}
	if info == nil || info.Name != ExpectedAgentName {
		return errors.New("The downloaded runtime did not identify as the expected Google Antigravity release.")
	}
	if expectedVersion != "" && info.Version != expectedVersion {
		return errors.New("The downloaded runtime did not identify as the expected Google Antigravity release.")
	}
	if parsed.ProtocolVersion != acp.ProtocolVersionV1 && parsed.ProtocolVersion != acp.ProtocolVersionV2 {
		return errors.New("The downloaded runtime did not identify as the expected Google Antigravity release.")
	}

	hasLoad := false
	hasResume := false
	hasLogout := false
	if parsed.AgentCapabilities != nil {
		hasLoad = parsed.AgentCapabilities.LoadSession
		hasResume = parsed.AgentCapabilities.SessionCapabilities != nil && parsed.AgentCapabilities.SessionCapabilities.Resume != nil
		hasLogout = parsed.AgentCapabilities.Auth != nil && rawJSONTruthy(parsed.AgentCapabilities.Auth.Logout)
	} else if parsed.Capabilities != nil {
		hasLoad = parsed.Capabilities.Session != nil
		hasResume = parsed.Capabilities.Session != nil
		hasLogout = parsed.Capabilities.Auth != nil && rawJSONTruthy(parsed.Capabilities.Auth.Logout)
	}

	hasOAuthPersonal := false
	for _, m := range parsed.AuthMethods {
		if m.EffectiveID() == string(AuthMethodOAuthPersonal) {
			hasOAuthPersonal = true
			break
		}
	}

	if !hasLoad || !hasResume || !hasLogout || !hasOAuthPersonal {
		return errors.New("The downloaded runtime did not identify as the expected Google Antigravity release.")
	}
	if refused := CheckVersionIncompatibility(info.Version, SourceManaged, ""); refused != nil {
		return refused
	}
	return nil
}

func RawInitializeSupportsLogout(raw json.RawMessage) bool {
	var parsed rawInitializeResult
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return false
	}
	if parsed.AgentCapabilities != nil && parsed.AgentCapabilities.Auth != nil {
		return rawJSONTruthy(parsed.AgentCapabilities.Auth.Logout)
	}
	if parsed.Capabilities != nil && parsed.Capabilities.Auth != nil {
		return rawJSONTruthy(parsed.Capabilities.Auth.Logout)
	}
	return false
}

type activeReleaseRecord struct {
	ReleaseID      string `json:"releaseId"`
	Version        string `json:"version"`
	ExecutablePath string `json:"executablePath"`
}

type versionReleaseRecord struct {
	Version        string `json:"version"`
	ExecutablePath string `json:"executablePath"`
}

func ResolveExecutable(binaryPath, stateDir string, env map[string]string, platform, arch string) (ResolvedExecutable, error) {
	if platform == "" {
		platform = runtime.GOOS
	}
	if arch == "" {
		arch = runtime.GOARCH
	}
	if env == nil {
		env = currentProcessEnv()
	}
	homeDir, _ := os.UserHomeDir()
	userHome := ResolveUserHome(platform, env, homeDir)

	if override := expandHomePath(strings.TrimSpace(binaryPath), userHome); override != "" {
		for _, cand := range commandCandidates(override, env, platform) {
			if resolved, ok := verifyExternalCandidate(cand, SourceOverride, platform); ok {
				return resolved, nil
			}
		}
		return ResolvedExecutable{}, errors.New("The custom Antigravity executable is missing or not executable, or it is not the agy CLI.")
	}

	if stateDir != "" {
		if managed, found, err := resolveManagedExecutable(stateDir, platform, arch); found {
			return managed, err
		}
	}

	for _, name := range []string{"agy", "antigravity"} {
		for _, cand := range commandCandidates(name, env, platform) {
			if resolved, ok := verifyExternalCandidate(cand, SourcePath, platform); ok {
				return resolved, nil
			}
		}
	}

	if CLITarget(platform, arch, false) == "" {
		return ResolvedExecutable{}, fmt.Errorf("Google does not publish an Antigravity runtime for %s-%s. Use a supported environment or a custom executable.", platform, arch)
	}
	return ResolvedExecutable{}, errors.New("Antigravity ACP runtime is not installed. Install it in this environment's provider settings or set a custom ACP executable path. The Antigravity app, IDE, and CLI are separate installations.")
}

func resolveManagedExecutable(stateDir, platform, arch string) (ResolvedExecutable, bool, error) {
	nodePlatform := goToNodePlatform(platform)
	nodeArch := goToNodeArch(arch)
	managedDir := filepath.Join(stateDir, "tools", "antigravity-acp", fmt.Sprintf("%s-%s", nodePlatform, nodeArch))
	activePath := filepath.Join(managedDir, "active.json")
	data, err := os.ReadFile(activePath)
	if err != nil {
		return ResolvedExecutable{}, false, nil
	}

	var active activeReleaseRecord
	if err := json.Unmarshal(data, &active); err != nil || strings.TrimSpace(active.ReleaseID) == "" {
		return ResolvedExecutable{}, true, errors.New("The managed Antigravity installation is incomplete. Reinstall it or set a custom executable path.")
	}

	cliName := "antigravity"
	if platform == "windows" {
		cliName = "agy.exe"
	}
	versionDir := filepath.Join(managedDir, "versions", active.ReleaseID)
	execPath := active.ExecutablePath
	version := active.Version
	if metaBytes, err := os.ReadFile(filepath.Join(versionDir, "release.json")); err == nil {
		var rec versionReleaseRecord
		if json.Unmarshal(metaBytes, &rec) == nil {
			if rec.Version != "" {
				version = rec.Version
			}
			if rec.ExecutablePath != "" {
				execPath = rec.ExecutablePath
			}
		}
	}
	if execPath == "" {
		execPath = filepath.Join(versionDir, cliName)
	} else if !filepath.IsAbs(execPath) {
		execPath = filepath.Join(versionDir, execPath)
	}

	if !isRegularExecutable(execPath, platform) {
		return ResolvedExecutable{}, true, errors.New("The managed Antigravity executable is missing or not executable.")
	}
	return ResolvedExecutable{
		ExecutablePath:          execPath,
		Source:                  SourceManaged,
		Version:                 version,
		ManagedVersionDirectory: versionDir,
	}, true, nil
}

func verifyExternalCandidate(candidate string, source ExecutableSource, platform string) (ResolvedExecutable, bool) {
	if !isRegularExecutable(candidate, platform) {
		return ResolvedExecutable{}, false
	}
	realTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		realTarget = candidate
	}
	if !IsAntigravityCLI(candidate, realTarget) {
		return ResolvedExecutable{}, false
	}
	return ResolvedExecutable{
		ExecutablePath: candidate,
		Source:         source,
	}, true
}

func isRegularExecutable(path, platform string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if platform == "windows" {
		return true
	}
	return info.Mode()&0o111 != 0
}

func commandCandidates(command string, env map[string]string, platform string) []string {
	if strings.ContainsAny(command, `/\`) {
		if _, err := os.Stat(command); err == nil {
			return []string{command}
		}
		return nil
	}
	pathVal := lookupEnvValue(env, "PATH")
	if pathVal == "" {
		return nil
	}
	sep := ":"
	if platform == "windows" {
		sep = ";"
	}
	var out []string
	seen := make(map[string]struct{})
	for _, dir := range strings.Split(pathVal, sep) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, command)
		if _, dup := seen[cand]; dup {
			continue
		}
		seen[cand] = struct{}{}
		if _, err := os.Stat(cand); err == nil {
			out = append(out, cand)
		}
	}
	return out
}

func expandHomePath(raw, home string) string {
	if raw == "" || home == "" {
		return raw
	}
	if raw == "~" {
		return home
	}
	if strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		return filepath.Join(home, raw[2:])
	}
	return raw
}

func goToNodePlatform(platform string) string {
	if platform == "windows" {
		return "win32"
	}
	return platform
}

func goToNodeArch(arch string) string {
	if arch == "amd64" {
		return "x64"
	}
	return arch
}

func CLITarget(platform, arch string, musl bool) string {
	nodePlatform := goToNodePlatform(platform)
	nodeArch := goToNodeArch(arch)
	if nodePlatform != "darwin" && nodePlatform != "linux" && nodePlatform != "win32" {
		return ""
	}
	if nodeArch != "x64" && nodeArch != "arm64" {
		return ""
	}
	osName := nodePlatform
	if nodePlatform == "win32" {
		osName = "windows"
	}
	cpuName := nodeArch
	if nodeArch == "x64" {
		cpuName = "amd64"
	}
	suffix := ""
	if nodePlatform == "linux" && musl {
		suffix = "_musl"
	}
	return osName + "_" + cpuName + suffix
}

func ParseCLIRelease(raw []byte, platform, arch string, musl bool) (*CLIReleaseAsset, bool) {
	if CLITarget(platform, arch, musl) == "" {
		return nil, false
	}
	var manifest struct {
		Version string `json:"version"`
		URL     string `json:"url"`
		SHA512  string `json:"sha512"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, false
	}
	if !releaseVersionPattern.MatchString(manifest.Version) || !sha512Pattern.MatchString(manifest.SHA512) {
		return nil, false
	}
	nodePlatform := goToNodePlatform(platform)
	nodeArch := goToNodeArch(arch)
	osName := "linux"
	if nodePlatform == "darwin" {
		osName = "mac"
	} else if nodePlatform == "win32" {
		osName = "windows"
	}
	cpu := "arm64"
	if nodeArch == "x64" {
		cpu = "x64"
	}
	suffix := ""
	folderSuffix := ""
	if nodePlatform == "linux" && musl {
		suffix = "_musl"
		folderSuffix = "-musl"
	}
	ext := "tar.gz"
	format := "tar.gz"
	execName := "antigravity"
	if nodePlatform == "win32" {
		ext = "exe"
		format = "executable"
		execName = "agy.exe"
	}
	folderOS := nodePlatform
	if nodePlatform == "win32" {
		folderOS = "windows"
	}
	folderArch := "x64"
	if nodeArch == "arm64" {
		folderArch = "arm"
	}
	folder := folderOS + "-" + folderArch + folderSuffix
	prefix := "https://storage.googleapis.com/antigravity-public/antigravity-cli/" + manifest.Version + "-"
	if !strings.HasPrefix(manifest.URL, prefix) {
		return nil, false
	}
	rest := manifest.URL[len(prefix):]
	if !buildNumberPrefix.MatchString(rest) {
		return nil, false
	}
	expectedTail := fmt.Sprintf("%s/cli_%s_%s%s.%s", folder, osName, cpu, suffix, ext)
	if buildNumberPrefix.ReplaceAllString(rest, "") != expectedTail {
		return nil, false
	}
	return &CLIReleaseAsset{
		Version:        manifest.Version,
		URL:            manifest.URL,
		SHA512:         strings.ToLower(manifest.SHA512),
		ExecutableName: execName,
		Format:         format,
	}, true
}
