package acpregistry

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tyk-swe/xocode/internal/provider/acp"
)

const (
	DefaultRegistryURL       = "https://cdn.agentclientprotocol.com/registry/v1/latest/registry.json"
	RegistryCDNHostname      = "cdn.agentclientprotocol.com"
	T3MCPServerName          = "t3-code"
	DefaultClientName        = "t3-code"
	DefaultClientTitle       = "T3 Code"
	DefaultClientVersion     = "0.0.0"
	ProbeClientName          = "t3-code-provider-test"
	AuthClientName           = "t3-code-provider-auth"
	SessionManagerClientName = "t3-code-session-manager"

	MaxAgents              = 512
	MaxSearchQueryLength   = 120
	DefaultSearchLimit     = 20
	MaxRegistryBytes       = 1024 * 1024
	MaxArchiveBytes        = 1024 * 1024 * 1024
	MaxPackageManifestSize = 1024 * 1024
	MaxCommandErrorTail    = 1000

	RegistrySearchMaxAge    = 5 * time.Minute
	RegistryRequestTimeout  = 30 * time.Second
	ArchiveRequestTimeout   = 20 * time.Minute
	PackageInstallTimeout   = 20 * time.Minute
	PackageQueryTimeout     = 30 * time.Second
	InstallLockStaleTimeout = 5 * time.Minute
)

type SourceKind string

const (
	SourceRegistry SourceKind = "registry"
	SourceLocal    SourceKind = "local"
)

type DistributionKind string

const (
	DistributionBinary DistributionKind = "binary"
	DistributionNpx    DistributionKind = "npx"
	DistributionUvx    DistributionKind = "uvx"
	DistributionLocal  DistributionKind = "local"
)

type DistributionPreference string

const (
	DistributionPrefAuto   DistributionPreference = "auto"
	DistributionPrefBinary DistributionPreference = "binary"
	DistributionPrefNpx    DistributionPreference = "npx"
	DistributionPrefUvx    DistributionPreference = "uvx"
)

type PlatformTarget string

const (
	PlatformDarwinArm64    PlatformTarget = "darwin-aarch64"
	PlatformDarwinX64      PlatformTarget = "darwin-x86_64"
	PlatformLinuxArm64     PlatformTarget = "linux-aarch64"
	PlatformLinuxX64       PlatformTarget = "linux-x86_64"
	PlatformLinuxArm64Musl PlatformTarget = "linux-aarch64-musl"
	PlatformLinuxX64Musl   PlatformTarget = "linux-x86_64-musl"
	PlatformWindowsArm64   PlatformTarget = "windows-aarch64"
	PlatformWindowsX64     PlatformTarget = "windows-x86_64"
)

type ErrorReason string

const (
	ErrReasonAgentNotConfigured       ErrorReason = "agent_not_configured"
	ErrReasonAgentNotFound            ErrorReason = "agent_not_found"
	ErrReasonArchiveInvalid           ErrorReason = "archive_invalid"
	ErrReasonAuthenticationFailed     ErrorReason = "authentication_failed"
	ErrReasonChecksumMismatch         ErrorReason = "checksum_mismatch"
	ErrReasonDownloadFailed           ErrorReason = "download_failed"
	ErrReasonInstallFailed            ErrorReason = "install_failed"
	ErrReasonInstanceNotFound         ErrorReason = "instance_not_found"
	ErrReasonLogoutUnsupported        ErrorReason = "logout_unsupported"
	ErrReasonLogoutFailed             ErrorReason = "logout_failed"
	ErrReasonProbeFailed              ErrorReason = "probe_failed"
	ErrReasonProjectNotFound          ErrorReason = "project_not_found"
	ErrReasonRegistryUnavailable      ErrorReason = "registry_unavailable"
	ErrReasonRunnerUnavailable        ErrorReason = "runner_unavailable"
	ErrReasonSessionImportFailed      ErrorReason = "session_import_failed"
	ErrReasonSessionDeleteUnsupported ErrorReason = "session_delete_unsupported"
	ErrReasonSessionDeleteFailed      ErrorReason = "session_delete_failed"
	ErrReasonSessionListUnsupported   ErrorReason = "session_list_unsupported"
	ErrReasonSessionResumeUnsupported ErrorReason = "session_resume_unsupported"
	ErrReasonProvidersUnsupported     ErrorReason = "providers_unsupported"
	ErrReasonProvidersListFailed      ErrorReason = "providers_list_failed"
	ErrReasonProviderConfigFailed     ErrorReason = "provider_configuration_failed"
	ErrReasonUnsupportedDistribution  ErrorReason = "unsupported_distribution"
	ErrReasonUnsupportedPlatform      ErrorReason = "unsupported_platform"
)

type RegistryError struct {
	Reason      ErrorReason
	Message     string
	AuthMethods []ProbeAuthMethod
	AuthAction  *URLAuthAction
	Cause       error
}

func (e *RegistryError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return string(e.Reason)
}

func (e *RegistryError) Unwrap() error { return e.Cause }

type Settings struct {
	Source       SourceKind             `json:"source"`
	Enabled      bool                   `json:"enabled"`
	AgentID      string                 `json:"agentId"`
	CommandPath  string                 `json:"commandPath"`
	CommandArgs  []string               `json:"commandArgs,omitempty"`
	AuthMethodID string                 `json:"authMethodId,omitempty"`
	Distribution DistributionPreference `json:"distribution"`
	CustomModels []string               `json:"customModels,omitempty"`
}

func NormalizeSettings(s Settings) Settings {
	out := s
	out.AgentID = strings.TrimSpace(out.AgentID)
	out.CommandPath = strings.TrimSpace(out.CommandPath)
	out.AuthMethodID = strings.TrimSpace(out.AuthMethodID)
	if out.Source == "" {
		if out.AgentID == "" && out.CommandPath != "" {
			out.Source = SourceLocal
		} else {
			out.Source = SourceRegistry
		}
	}
	if out.Distribution == "" {
		out.Distribution = DistributionPrefAuto
	}
	out.CommandArgs = append([]string(nil), out.CommandArgs...)
	out.CustomModels = append([]string(nil), out.CustomModels...)
	return out
}

type BinaryTarget struct {
	Archive string            `json:"archive"`
	Cmd     string            `json:"cmd"`
	SHA256  string            `json:"sha256,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

type PackageDistribution struct {
	Package string            `json:"package"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

type AgentDistribution struct {
	Binary map[string]BinaryTarget `json:"binary,omitempty"`
	Npx    *PackageDistribution    `json:"npx,omitempty"`
	Uvx    *PackageDistribution    `json:"uvx,omitempty"`
}

type RegistryAgent struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Version      string            `json:"version"`
	Description  string            `json:"description"`
	Authors      []string          `json:"authors,omitempty"`
	License      string            `json:"license,omitempty"`
	Website      string            `json:"website,omitempty"`
	Repository   string            `json:"repository,omitempty"`
	Icon         string            `json:"icon,omitempty"`
	Distribution AgentDistribution `json:"distribution"`
}

type RegistryIndex struct {
	Version string          `json:"version"`
	Agents  []RegistryAgent `json:"agents"`
}

type SearchAgent struct {
	ID           string           `json:"id"`
	Name         string           `json:"name"`
	Version      string           `json:"version"`
	Description  string           `json:"description"`
	Authors      []string         `json:"authors"`
	License      string           `json:"license,omitempty"`
	Website      string           `json:"website,omitempty"`
	Repository   string           `json:"repository,omitempty"`
	Icon         string           `json:"icon,omitempty"`
	Distribution DistributionKind `json:"distribution"`
	Integrity    string           `json:"integrity"`
}

type SearchResult struct {
	Agents []SearchAgent `json:"agents"`
}

type PrepareResult struct {
	AgentID      string           `json:"agentId"`
	Version      string           `json:"version"`
	Distribution DistributionKind `json:"distribution"`
	Prepared     bool             `json:"prepared"`
}

type ResolvedDistribution struct {
	Kind         DistributionKind
	Args         []string
	Env          map[string]string
	BinaryTarget *BinaryTarget
	PackageName  string
}

type ResolvedAgent struct {
	Agent          *RegistryAgent
	Distribution   DistributionKind
	Spawn          acp.ProcessSpec
	RuntimeTempDir string
}

type InspectionStatus string

const (
	InspectionUnconfigured  InspectionStatus = "unconfigured"
	InspectionNotFound      InspectionStatus = "not_found"
	InspectionUnsupported   InspectionStatus = "unsupported"
	InspectionMissingRunner InspectionStatus = "missing_runner"
	InspectionUnprepared    InspectionStatus = "unprepared"
	InspectionReady         InspectionStatus = "ready"
)

type Inspection struct {
	Status           InspectionStatus
	AgentID          string
	Version          string
	Distribution     DistributionKind
	Runner           string
	LaunchIdentity   string
	DocumentationURL string
}

type packageInstallReceipt struct {
	AgentID        string           `json:"agentId"`
	AgentVersion   string           `json:"agentVersion"`
	Distribution   DistributionKind `json:"distribution"`
	PackageSpec    string           `json:"packageSpec"`
	ManagerPath    string           `json:"managerPath"`
	BinDirectory   string           `json:"binDirectory"`
	ExecutablePath string           `json:"executablePath"`
	PackageRoot    string           `json:"packageRoot,omitempty"`
	PackageVersion string           `json:"packageVersion,omitempty"`
}

var (
	agentIDPattern        = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	versionPattern        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
	sha256Pattern         = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
	packageCmdPattern     = regexp.MustCompile(`(?i)^[a-z0-9][a-z0-9._-]*$`)
	exactNpxPackageRegexp = regexp.MustCompile(`(?i)^(?:@[^/@\s]+/[^@\s]+|[a-z0-9][a-z0-9._-]*)@v?[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
	exactUvxPackageRegexp = regexp.MustCompile(`(?i)^[a-z0-9][a-z0-9._-]*(?:@|==)v?[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
	winDrivePattern       = regexp.MustCompile(`^[a-zA-Z]:`)
	winBatchPattern       = regexp.MustCompile(`(?i)\.(?:cmd|bat)$`)
	normalizePkgNameRe    = regexp.MustCompile(`[._-]+`)
	uvToolListLineRe      = regexp.MustCompile(`^(\S+) v(\S+)(?:\s|$)`)
)

func ValidAgentID(id string) bool {
	return len(id) > 0 && len(id) <= 128 && agentIDPattern.MatchString(id)
}

func ValidVersion(v string) bool {
	trimmed := strings.TrimSpace(v)
	return trimmed == v && len(v) > 0 && len(v) <= 128 && versionPattern.MatchString(v)
}

func ValidNpxPackage(spec string) bool {
	return len(spec) > 0 && len(spec) <= 256 && exactNpxPackageRegexp.MatchString(spec)
}

func ValidUvxPackage(spec string) bool {
	return len(spec) > 0 && len(spec) <= 256 && exactUvxPackageRegexp.MatchString(spec)
}

func ValidHTTPSURL(raw string, allowLoopbackHTTP bool) bool {
	if len(raw) == 0 || len(raw) > 2048 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if allowLoopbackHTTP && u.Scheme == "http" {
		host := strings.ToLower(u.Hostname())
		return host == "127.0.0.1" || host == "localhost" || host == "::1"
	}
	return false
}

func OfficialIconURLForAgentID(agentID string) string {
	if !ValidAgentID(agentID) {
		return ""
	}
	return fmt.Sprintf("https://%s/registry/v1/latest/%s.svg", RegistryCDNHostname, agentID)
}

func ResolveOfficialIconURL(icon string) string {
	if strings.TrimSpace(icon) == "" {
		return ""
	}
	u, err := url.Parse(icon)
	if err != nil {
		return ""
	}
	if u.Scheme != "https" || u.Hostname() != RegistryCDNHostname || u.Port() != "" || u.User != nil {
		return ""
	}
	return u.String()
}

func ResolvePlatformTarget(goos, goarch, linuxLibc string) PlatformTarget {
	var osPart string
	switch goos {
	case "darwin":
		osPart = "darwin"
	case "linux":
		osPart = "linux"
	case "windows", "win32":
		osPart = "windows"
	default:
		return ""
	}
	var archPart string
	switch goarch {
	case "arm64", "aarch64":
		archPart = "aarch64"
	case "amd64", "x64", "x86_64":
		archPart = "x86_64"
	default:
		return ""
	}
	libc := ""
	if osPart == "linux" && strings.EqualFold(linuxLibc, "musl") {
		libc = "-musl"
	}
	return PlatformTarget(osPart + "-" + archPart + libc)
}

func PlatformTargetCandidates(target PlatformTarget) []PlatformTarget {
	if target == "" {
		return nil
	}
	if target == PlatformWindowsArm64 {
		return []PlatformTarget{PlatformWindowsArm64, PlatformWindowsX64}
	}
	return []PlatformTarget{target}
}

func ResolveDistribution(
	agent RegistryAgent,
	preference DistributionPreference,
	platformTarget PlatformTarget,
	commandOverride bool,
) *ResolvedDistribution {
	var binary *BinaryTarget
	for _, candidate := range PlatformTargetCandidates(platformTarget) {
		keys := []string{string(candidate)}
		if commandOverride && strings.HasSuffix(string(candidate), "-musl") {
			keys = append(keys, strings.TrimSuffix(string(candidate), "-musl"))
		}
		for _, k := range keys {
			if target, ok := agent.Distribution.Binary[k]; ok {
				cp := target
				binary = &cp
				break
			}
		}
		if binary != nil {
			break
		}
	}

	order := []DistributionKind{DistributionBinary, DistributionNpx, DistributionUvx}
	if preference != "" && preference != DistributionPrefAuto {
		order = []DistributionKind{DistributionKind(preference)}
	}

	for _, kind := range order {
		switch kind {
		case DistributionBinary:
			if binary != nil {
				return &ResolvedDistribution{
					Kind:         DistributionBinary,
					Args:         append([]string(nil), binary.Args...),
					Env:          cloneStringMap(binary.Env),
					BinaryTarget: binary,
				}
			}
		case DistributionNpx:
			if agent.Distribution.Npx != nil {
				return &ResolvedDistribution{
					Kind:        DistributionNpx,
					Args:        append([]string(nil), agent.Distribution.Npx.Args...),
					Env:         cloneStringMap(agent.Distribution.Npx.Env),
					PackageName: agent.Distribution.Npx.Package,
				}
			}
		case DistributionUvx:
			if agent.Distribution.Uvx != nil {
				return &ResolvedDistribution{
					Kind:        DistributionUvx,
					Args:        append([]string(nil), agent.Distribution.Uvx.Args...),
					Env:         cloneStringMap(agent.Distribution.Uvx.Env),
					PackageName: agent.Distribution.Uvx.Package,
				}
			}
		}
	}
	return nil
}

func NormalizeRegistryCommandPath(command string) ([]string, bool) {
	normalized := strings.ReplaceAll(strings.TrimSpace(command), "\\", "/")
	normalized = strings.TrimPrefix(normalized, "./")
	if normalized == "" || strings.HasPrefix(normalized, "/") || winDrivePattern.MatchString(normalized) {
		return nil, false
	}
	rawSegments := strings.Split(normalized, "/")
	segments := make([]string, 0, len(rawSegments))
	for _, seg := range rawSegments {
		if seg == "" {
			continue
		}
		if seg == "." || seg == ".." {
			return nil, false
		}
		segments = append(segments, seg)
	}
	if len(segments) == 0 {
		return nil, false
	}
	return segments, true
}

func ValidateArchiveEntries(entries []string) bool {
	for _, entry := range entries {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" || trimmed == "./" || trimmed == "." {
			continue
		}
		if _, ok := NormalizeRegistryCommandPath(trimmed); !ok {
			return false
		}
	}
	return true
}

func validateAgent(raw RegistryAgent, allowHTTP bool) (RegistryAgent, bool) {
	if !ValidAgentID(raw.ID) || strings.TrimSpace(raw.Name) == "" || len(raw.Name) > 160 || !ValidVersion(raw.Version) || len(raw.Description) > 1024 {
		return RegistryAgent{}, false
	}
	if len(raw.Authors) > 16 || len(raw.License) > 128 {
		return RegistryAgent{}, false
	}
	if raw.Website != "" && !ValidHTTPSURL(raw.Website, allowHTTP) {
		return RegistryAgent{}, false
	}
	if raw.Repository != "" && !ValidHTTPSURL(raw.Repository, allowHTTP) {
		return RegistryAgent{}, false
	}
	if raw.Icon != "" && !ValidHTTPSURL(raw.Icon, allowHTTP) {
		return RegistryAgent{}, false
	}

	out := RegistryAgent{
		ID:          raw.ID,
		Name:        strings.TrimSpace(raw.Name),
		Version:     raw.Version,
		Description: raw.Description,
		Authors:     append([]string(nil), raw.Authors...),
		License:     raw.License,
		Website:     raw.Website,
		Repository:  raw.Repository,
		Icon:        raw.Icon,
	}

	if len(raw.Distribution.Binary) > 0 {
		bins := make(map[string]BinaryTarget, len(raw.Distribution.Binary))
		for k, target := range raw.Distribution.Binary {
			if !ValidHTTPSURL(target.Archive, allowHTTP) || len(target.Cmd) == 0 || len(target.Cmd) > 1024 || len(target.Args) > 64 {
				return RegistryAgent{}, false
			}
			if target.SHA256 != "" && !sha256Pattern.MatchString(target.SHA256) {
				return RegistryAgent{}, false
			}
			bins[k] = BinaryTarget{
				Archive: target.Archive,
				Cmd:     target.Cmd,
				SHA256:  strings.ToLower(target.SHA256),
				Args:    append([]string(nil), target.Args...),
				Env:     cloneStringMap(target.Env),
			}
		}
		out.Distribution.Binary = bins
	}
	if raw.Distribution.Npx != nil {
		if !ValidNpxPackage(raw.Distribution.Npx.Package) || len(raw.Distribution.Npx.Args) > 64 {
			return RegistryAgent{}, false
		}
		out.Distribution.Npx = &PackageDistribution{
			Package: raw.Distribution.Npx.Package,
			Args:    append([]string(nil), raw.Distribution.Npx.Args...),
			Env:     cloneStringMap(raw.Distribution.Npx.Env),
		}
	}
	if raw.Distribution.Uvx != nil {
		if !ValidUvxPackage(raw.Distribution.Uvx.Package) || len(raw.Distribution.Uvx.Args) > 64 {
			return RegistryAgent{}, false
		}
		out.Distribution.Uvx = &PackageDistribution{
			Package: raw.Distribution.Uvx.Package,
			Args:    append([]string(nil), raw.Distribution.Uvx.Args...),
			Env:     cloneStringMap(raw.Distribution.Uvx.Env),
		}
	}
	return out, true
}

func decodeRegistryBytes(data []byte, allowHTTP bool) (RegistryIndex, error) {
	var envelope struct {
		Version string            `json:"version"`
		Agents  []json.RawMessage `json:"agents"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return RegistryIndex{}, &RegistryError{
			Reason:  ErrReasonRegistryUnavailable,
			Message: "ACP Registry returned invalid JSON.",
			Cause:   err,
		}
	}
	if !ValidVersion(envelope.Version) || len(envelope.Agents) > MaxAgents {
		return RegistryIndex{}, &RegistryError{
			Reason:  ErrReasonRegistryUnavailable,
			Message: "ACP Registry returned an invalid index.",
		}
	}
	agents := make([]RegistryAgent, 0, len(envelope.Agents))
	for _, rawAgent := range envelope.Agents {
		var candidate RegistryAgent
		if err := json.Unmarshal(rawAgent, &candidate); err != nil {
			continue
		}
		if valid, ok := validateAgent(candidate, allowHTTP); ok {
			agents = append(agents, valid)
		}
	}
	return RegistryIndex{Version: envelope.Version, Agents: agents}, nil
}

type CatalogOptions struct {
	StateDir          string
	RegistryURL       string
	AllowLoopbackHTTP bool
	HTTPClient        *http.Client
	Platform          string
	Arch              string
	LinuxLibc         string
	Now               func() time.Time
	LookPath          func(command string, env map[string]string) (string, error)
}

type Catalog struct {
	stateDir          string
	registryDir       string
	registryCachePath string
	toolsDir          string
	receiptsDir       string
	runtimeTempDir    string
	registryURL       string
	allowLoopbackHTTP bool
	httpClient        *http.Client
	platform          string
	arch              string
	platformTarget    PlatformTarget
	now               func() time.Time
	lookPath          func(command string, env map[string]string) (string, error)

	mu            sync.Mutex
	cachedIndex   *RegistryIndex
	fetchedAt     time.Time
	failedAt      time.Time
	lastError     error
	installLocks  map[string]*sync.Mutex
	installLockMu sync.Mutex
}

func NewCatalog(opts CatalogOptions) *Catalog {
	stateDir := strings.TrimSpace(opts.StateDir)
	if stateDir == "" {
		stateDir = filepath.Join(os.TempDir(), "xocode")
	}
	regURL := strings.TrimSpace(opts.RegistryURL)
	if regURL == "" {
		regURL = DefaultRegistryURL
	}
	allowHTTP := opts.AllowLoopbackHTTP
	if !allowHTTP && regURL != DefaultRegistryURL {
		if u, err := url.Parse(regURL); err == nil && u.Scheme == "http" {
			host := strings.ToLower(u.Hostname())
			if host == "127.0.0.1" || host == "localhost" || host == "::1" {
				allowHTTP = true
			}
		}
	}
	plat := opts.Platform
	if plat == "" {
		plat = runtime.GOOS
	}
	arch := opts.Arch
	if arch == "" {
		arch = runtime.GOARCH
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: RegistryRequestTimeout}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	lookPathFn := opts.LookPath
	if lookPathFn == nil {
		lookPathFn = resolveExecutableInEnv
	}

	regDir := filepath.Join(stateDir, "providers", "acp-registry")
	return &Catalog{
		stateDir:          stateDir,
		registryDir:       regDir,
		registryCachePath: filepath.Join(regDir, "registry.json"),
		toolsDir:          filepath.Join(regDir, "tools"),
		receiptsDir:       filepath.Join(regDir, "package-installs"),
		runtimeTempDir:    filepath.Join(regDir, "runtime-tmp"),
		registryURL:       regURL,
		allowLoopbackHTTP: allowHTTP,
		httpClient:        httpClient,
		platform:          plat,
		arch:              arch,
		platformTarget:    ResolvePlatformTarget(plat, arch, opts.LinuxLibc),
		now:               nowFn,
		lookPath:          lookPathFn,
		installLocks:      make(map[string]*sync.Mutex),
	}
}

func (c *Catalog) RegistryDir() string       { return c.registryDir }
func (c *Catalog) RegistryCachePath() string { return c.registryCachePath }
func (c *Catalog) PlatformTarget() PlatformTarget {
	return c.platformTarget
}

func (c *Catalog) agentLock(agentID string) *sync.Mutex {
	c.installLockMu.Lock()
	defer c.installLockMu.Unlock()
	m, ok := c.installLocks[agentID]
	if !ok {
		m = &sync.Mutex{}
		c.installLocks[agentID] = m
	}
	return m
}

func (c *Catalog) InvalidateIndex() {
	c.mu.Lock()
	c.fetchedAt = time.Time{}
	c.failedAt = time.Time{}
	c.lastError = nil
	c.mu.Unlock()
}

func (c *Catalog) readDiskCache() (RegistryIndex, bool) {
	data, err := os.ReadFile(c.registryCachePath)
	if err != nil {
		return RegistryIndex{}, false
	}
	idx, err := decodeRegistryBytes(data, c.allowLoopbackHTTP)
	if err != nil {
		return RegistryIndex{}, false
	}
	return idx, true
}

func (c *Catalog) fetchRegistryRemote(ctx context.Context) (RegistryIndex, error) {
	if !ValidHTTPSURL(c.registryURL, c.allowLoopbackHTTP) {
		return RegistryIndex{}, &RegistryError{
			Reason:  ErrReasonRegistryUnavailable,
			Message: "ACP Registry index URL must use HTTPS.",
		}
	}
	reqCtx, cancel := context.WithTimeout(ctx, RegistryRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.registryURL, nil)
	if err != nil {
		return RegistryIndex{}, &RegistryError{
			Reason:  ErrReasonRegistryUnavailable,
			Message: fmt.Sprintf("Could not fetch ACP Registry index from %s.", c.registryURL),
			Cause:   err,
		}
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return RegistryIndex{}, &RegistryError{
			Reason:  ErrReasonRegistryUnavailable,
			Message: fmt.Sprintf("Could not fetch ACP Registry index from %s.", c.registryURL),
			Cause:   err,
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return RegistryIndex{}, &RegistryError{
			Reason:  ErrReasonRegistryUnavailable,
			Message: fmt.Sprintf("ACP Registry returned HTTP %d from %s.", resp.StatusCode, c.registryURL),
		}
	}

	limited := io.LimitReader(resp.Body, MaxRegistryBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return RegistryIndex{}, &RegistryError{
			Reason:  ErrReasonRegistryUnavailable,
			Message: "Could not read ACP Registry response body.",
			Cause:   err,
		}
	}
	if len(data) > MaxRegistryBytes {
		return RegistryIndex{}, &RegistryError{
			Reason:  ErrReasonRegistryUnavailable,
			Message: fmt.Sprintf("ACP Registry index exceeds %d bytes.", MaxRegistryBytes),
		}
	}

	idx, err := decodeRegistryBytes(data, c.allowLoopbackHTTP)
	if err != nil {
		return RegistryIndex{}, err
	}
	_ = writeFileAtomically(c.registryCachePath, data, 0o644)
	return idx, nil
}

func (c *Catalog) RefreshIndex(ctx context.Context) (RegistryIndex, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	idx, err := c.fetchRegistryRemote(ctx)
	if err == nil {
		cp := idx
		c.cachedIndex = &cp
		c.fetchedAt = c.now()
		c.failedAt = time.Time{}
		c.lastError = nil
		return idx, nil
	}

	c.failedAt = c.now()
	c.lastError = err
	if c.cachedIndex != nil {
		return *c.cachedIndex, nil
	}
	if diskIdx, ok := c.readDiskCache(); ok {
		cp := diskIdx
		c.cachedIndex = &cp
		return diskIdx, nil
	}
	return RegistryIndex{}, err
}

func (c *Catalog) LoadIndex(ctx context.Context) (RegistryIndex, error) {
	c.mu.Lock()
	if c.cachedIndex != nil {
		idx := *c.cachedIndex
		c.mu.Unlock()
		return idx, nil
	}
	c.mu.Unlock()

	if diskIdx, ok := c.readDiskCache(); ok {
		c.mu.Lock()
		if c.cachedIndex == nil {
			cp := diskIdx
			c.cachedIndex = &cp
		}
		idx := *c.cachedIndex
		c.mu.Unlock()
		return idx, nil
	}
	return c.RefreshIndex(ctx)
}

func (c *Catalog) RecentIndex(ctx context.Context, maxAge time.Duration) (RegistryIndex, error) {
	if maxAge <= 0 {
		maxAge = RegistrySearchMaxAge
	}
	c.mu.Lock()
	now := c.now()
	if c.cachedIndex != nil && !c.fetchedAt.IsZero() && !now.Before(c.fetchedAt) && now.Sub(c.fetchedAt) < maxAge {
		idx := *c.cachedIndex
		c.mu.Unlock()
		return idx, nil
	}
	c.mu.Unlock()
	return c.RefreshIndex(ctx)
}

func (c *Catalog) Search(ctx context.Context, query string, limit int, env map[string]string) (SearchResult, error) {
	idx, err := c.RecentIndex(ctx, RegistrySearchMaxAge)
	if err != nil {
		return SearchResult{}, err
	}
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > MaxAgents {
		limit = MaxAgents
	}
	effectiveEnv := effectiveEnvironment(env)
	managerAvail := make(map[string]bool)

	type scored struct {
		agent RegistryAgent
		dist  ResolvedDistribution
		rank  int
	}
	var matches []scored
	for _, agent := range idx.Agents {
		dist := ResolveDistribution(agent, DistributionPrefAuto, c.platformTarget, false)
		if dist == nil {
			continue
		}
		rank, ok := searchRank(agent, query)
		if !ok {
			continue
		}
		if mgr := packageManagerFor(dist.Kind); mgr != "" {
			avail, checked := managerAvail[mgr]
			if !checked {
				_, lookErr := c.lookPath(mgr, effectiveEnv)
				avail = lookErr == nil
				managerAvail[mgr] = avail
			}
			if !avail {
				continue
			}
		}
		matches = append(matches, scored{agent: agent, dist: *dist, rank: rank})
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].rank != matches[j].rank {
			return matches[i].rank < matches[j].rank
		}
		li, lj := strings.ToLower(matches[i].agent.Name), strings.ToLower(matches[j].agent.Name)
		if li != lj {
			return li < lj
		}
		return matches[i].agent.ID < matches[j].agent.ID
	})

	if len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]SearchAgent, 0, len(matches))
	for _, m := range matches {
		integrity := "registry"
		if m.dist.Kind == DistributionBinary && m.dist.BinaryTarget != nil && m.dist.BinaryTarget.SHA256 != "" {
			integrity = "sha256"
		}
		authors := append([]string(nil), m.agent.Authors...)
		if authors == nil {
			authors = []string{}
		}
		out = append(out, SearchAgent{
			ID:           m.agent.ID,
			Name:         m.agent.Name,
			Version:      m.agent.Version,
			Description:  m.agent.Description,
			Authors:      authors,
			License:      m.agent.License,
			Website:      m.agent.Website,
			Repository:   m.agent.Repository,
			Icon:         m.agent.Icon,
			Distribution: m.dist.Kind,
			Integrity:    integrity,
		})
	}
	return SearchResult{Agents: out}, nil
}

func searchRank(agent RegistryAgent, query string) (int, bool) {
	normalized := strings.ToLower(strings.TrimSpace(query))
	if normalized == "" {
		return 100, true
	}
	id := strings.ToLower(agent.ID)
	name := strings.ToLower(agent.Name)
	authors := strings.ToLower(strings.Join(agent.Authors, " "))
	desc := strings.ToLower(agent.Description)
	terms := strings.Fields(normalized)

	if id == normalized || name == normalized {
		return 0, true
	}
	if strings.HasPrefix(id, normalized) || strings.HasPrefix(name, normalized) {
		return 10, true
	}
	identityTokens := splitAlphaNumTokens(id + " " + name)
	if allTermsMatch(terms, func(term string) bool {
		for _, tok := range identityTokens {
			if strings.HasPrefix(tok, term) {
				return true
			}
		}
		return false
	}) {
		return 20, true
	}
	if allTermsMatch(terms, func(term string) bool {
		return strings.Contains(id, term) || strings.Contains(name, term)
	}) {
		return 30, true
	}
	if allTermsMatch(terms, func(term string) bool {
		return strings.Contains(authors, term)
	}) {
		return 40, true
	}
	haystack := id + " " + name + " " + authors + " " + desc
	if allTermsMatch(terms, func(term string) bool {
		return strings.Contains(haystack, term)
	}) {
		return 50, true
	}
	return 0, false
}

func splitAlphaNumTokens(s string) []string {
	var tokens []string
	var cur strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			cur.WriteRune(r)
		} else if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func allTermsMatch(terms []string, fn func(string) bool) bool {
	for _, term := range terms {
		if !fn(term) {
			return false
		}
	}
	return true
}

func (c *Catalog) Inspect(ctx context.Context, settings Settings, env map[string]string) (Inspection, error) {
	norm := NormalizeSettings(settings)
	effectiveEnv := effectiveEnvironment(env)

	if norm.Source == SourceLocal {
		if norm.CommandPath == "" {
			return Inspection{Status: InspectionUnconfigured}, nil
		}
		resolved, err := c.lookPath(norm.CommandPath, effectiveEnv)
		if err != nil {
			return Inspection{
				Status:       InspectionMissingRunner,
				Distribution: DistributionLocal,
			}, nil
		}
		if err := c.validateLocalExecutable(resolved); err != nil {
			return Inspection{}, err
		}
		return Inspection{
			Status:       InspectionReady,
			AgentID:      norm.CommandPath,
			Distribution: DistributionLocal,
		}, nil
	}

	if norm.AgentID == "" {
		return Inspection{Status: InspectionUnconfigured}, nil
	}
	idx, err := c.LoadIndex(ctx)
	if err != nil {
		return Inspection{}, err
	}
	agent, ok := findAgentInIndex(idx, norm.AgentID)
	if !ok {
		return Inspection{Status: InspectionNotFound, AgentID: norm.AgentID}, nil
	}
	docURL := agent.Website
	if docURL == "" {
		docURL = agent.Repository
	}
	dist := ResolveDistribution(agent, norm.Distribution, c.platformTarget, norm.CommandPath != "")
	if dist == nil {
		return Inspection{Status: InspectionUnsupported, AgentID: agent.ID, Version: agent.Version}, nil
	}
	verForIdentity := agent.Version
	if norm.CommandPath != "" {
		verForIdentity = ""
	}
	launchID := registryLaunchIdentity(verForIdentity, *dist, norm.CommandPath)

	if norm.CommandPath != "" {
		if _, err := c.lookPath(norm.CommandPath, effectiveEnv); err != nil {
			return Inspection{
				Status:       InspectionMissingRunner,
				AgentID:      agent.ID,
				Version:      agent.Version,
				Distribution: dist.Kind,
				Runner:       norm.CommandPath,
			}, nil
		}
		return Inspection{
			Status:           InspectionReady,
			AgentID:          agent.ID,
			Distribution:     dist.Kind,
			LaunchIdentity:   launchID,
			DocumentationURL: docURL,
		}, nil
	}

	if dist.Kind == DistributionBinary {
		installRoot, execPath, ok := c.binaryInstallPaths(agent, *dist.BinaryTarget)
		if !ok {
			return Inspection{Status: InspectionUnsupported, AgentID: agent.ID, Version: agent.Version}, nil
		}
		if _, statErr := os.Stat(execPath); statErr != nil {
			if !c.hasAnyInstalledBinaryVersion(agent.ID) {
				return Inspection{
					Status:       InspectionUnprepared,
					AgentID:      agent.ID,
					Version:      agent.Version,
					Distribution: DistributionBinary,
				}, nil
			}
		} else {
			if _, err := c.assertExecutableInRoot(installRoot, execPath, false); err != nil {
				return Inspection{}, err
			}
		}
		return Inspection{
			Status:           InspectionReady,
			AgentID:          agent.ID,
			Version:          agent.Version,
			Distribution:     DistributionBinary,
			LaunchIdentity:   launchID,
			DocumentationURL: docURL,
		}, nil
	}

	mgr := packageManagerFor(dist.Kind)
	if _, err := c.lookPath(mgr, effectiveEnv); err != nil {
		return Inspection{
			Status:       InspectionMissingRunner,
			AgentID:      agent.ID,
			Version:      agent.Version,
			Distribution: dist.Kind,
			Runner:       mgr,
		}, nil
	}
	return Inspection{
		Status:           InspectionReady,
		AgentID:          agent.ID,
		Version:          agent.Version,
		Distribution:     dist.Kind,
		LaunchIdentity:   launchID,
		DocumentationURL: docURL,
	}, nil
}

func (c *Catalog) Prepare(ctx context.Context, agentID string, env map[string]string) (PrepareResult, error) {
	idx, err := c.RefreshIndex(ctx)
	if err != nil {
		return PrepareResult{}, err
	}
	agent, ok := findAgentInIndex(idx, strings.TrimSpace(agentID))
	if !ok {
		return PrepareResult{}, &RegistryError{
			Reason:  ErrReasonAgentNotFound,
			Message: fmt.Sprintf("ACP Registry does not contain agent '%s'.", strings.TrimSpace(agentID)),
		}
	}
	dist := ResolveDistribution(agent, DistributionPrefAuto, c.platformTarget, false)
	if dist == nil {
		reason := ErrReasonUnsupportedDistribution
		if c.platformTarget == "" {
			reason = ErrReasonUnsupportedPlatform
		}
		return PrepareResult{}, &RegistryError{
			Reason:  reason,
			Message: fmt.Sprintf("ACP Registry agent %s has no compatible distribution for %s-%s.", agent.ID, c.platform, c.arch),
		}
	}

	lock := c.agentLock(agent.ID)
	lock.Lock()
	defer lock.Unlock()

	if dist.Kind == DistributionBinary {
		if _, err := c.installBinary(ctx, agent, *dist.BinaryTarget); err != nil {
			return PrepareResult{}, err
		}
	} else {
		if _, err := c.ensureGlobalPackage(ctx, agent, dist.Kind, dist.PackageName, effectiveEnvironment(env)); err != nil {
			return PrepareResult{}, err
		}
	}
	return PrepareResult{
		AgentID:      agent.ID,
		Version:      agent.Version,
		Distribution: dist.Kind,
		Prepared:     true,
	}, nil
}

func (c *Catalog) Resolve(ctx context.Context, settings Settings, cwd string, env map[string]string) (ResolvedAgent, error) {
	norm := NormalizeSettings(settings)
	effectiveEnv := effectiveEnvironment(env)

	if norm.Source == SourceLocal {
		if norm.CommandPath == "" {
			return ResolvedAgent{}, &RegistryError{
				Reason:  ErrReasonAgentNotConfigured,
				Message: "Local ACP provider requires an executable.",
			}
		}
		command, err := c.lookPath(norm.CommandPath, effectiveEnv)
		if err != nil {
			return ResolvedAgent{}, &RegistryError{
				Reason:  ErrReasonRunnerUnavailable,
				Message: "Local ACP executable is not available on this environment's PATH.",
				Cause:   err,
			}
		}
		if err := c.validateLocalExecutable(command); err != nil {
			return ResolvedAgent{}, err
		}
		absCmd, err := filepath.Abs(command)
		if err == nil {
			command = absCmd
		}
		extendFalse := false
		return ResolvedAgent{
			Distribution: DistributionLocal,
			Spawn: acp.ProcessSpec{
				Command:   command,
				Args:      append([]string(nil), norm.CommandArgs...),
				Cwd:       cwd,
				Env:       effectiveEnv,
				ExtendEnv: &extendFalse,
			},
		}, nil
	}

	if norm.AgentID == "" {
		return ResolvedAgent{}, &RegistryError{
			Reason:  ErrReasonAgentNotConfigured,
			Message: "ACP Registry provider requires a registry agent ID.",
		}
	}
	idx, err := c.LoadIndex(ctx)
	if err != nil {
		return ResolvedAgent{}, err
	}
	resolved, err := c.resolveWithIndex(ctx, norm, cwd, effectiveEnv, idx)
	if err != nil {
		var regErr *RegistryError
		if errors.As(err, &regErr) && regErr.Reason == ErrReasonDownloadFailed {
			latest, refreshErr := c.RefreshIndex(ctx)
			if refreshErr == nil {
				if !sameAgentIdentity(idx, latest, norm, c.platformTarget) {
					return c.resolveWithIndex(ctx, norm, cwd, effectiveEnv, latest)
				}
			}
		}
		return ResolvedAgent{}, err
	}
	return resolved, nil
}

func (c *Catalog) resolveWithIndex(
	ctx context.Context,
	norm Settings,
	cwd string,
	effectiveEnv map[string]string,
	idx RegistryIndex,
) (ResolvedAgent, error) {
	agent, ok := findAgentInIndex(idx, norm.AgentID)
	if !ok {
		return ResolvedAgent{}, &RegistryError{
			Reason:  ErrReasonAgentNotFound,
			Message: fmt.Sprintf("ACP Registry does not contain agent '%s'.", norm.AgentID),
		}
	}
	dist := ResolveDistribution(agent, norm.Distribution, c.platformTarget, norm.CommandPath != "")
	if dist == nil {
		reason := ErrReasonUnsupportedDistribution
		if c.platformTarget == "" {
			reason = ErrReasonUnsupportedPlatform
		}
		return ResolvedAgent{}, &RegistryError{
			Reason:  reason,
			Message: fmt.Sprintf("ACP Registry agent %s has no compatible distribution for %s-%s.", agent.ID, c.platform, c.arch),
		}
	}

	var command string
	var commandBinDir string
	args := append([]string(nil), dist.Args...)

	if norm.CommandPath != "" {
		resolvedOverride, err := c.lookPath(norm.CommandPath, effectiveEnv)
		if err != nil {
			return ResolvedAgent{}, &RegistryError{
				Reason:  ErrReasonRunnerUnavailable,
				Message: fmt.Sprintf("ACP Registry agent %s requires '%s', but it is not available on this provider instance's PATH.", agent.ID, norm.CommandPath),
				Cause:   err,
			}
		}
		command = resolvedOverride
	} else if dist.Kind == DistributionNpx || dist.Kind == DistributionUvx {
		lock := c.agentLock(agent.ID)
		lock.Lock()
		receipt, err := c.ensureGlobalPackage(ctx, agent, dist.Kind, dist.PackageName, effectiveEnv)
		lock.Unlock()
		if err != nil {
			return ResolvedAgent{}, err
		}
		command = receipt.ExecutablePath
		commandBinDir = receipt.BinDirectory
	} else {
		lock := c.agentLock(agent.ID)
		lock.Lock()
		execPath, err := c.installBinary(ctx, agent, *dist.BinaryTarget)
		lock.Unlock()
		if err != nil {
			return ResolvedAgent{}, err
		}
		command = execPath
	}

	spawnEnv := mergeStringMaps(effectiveEnv, dist.Env)
	if commandBinDir != "" {
		spawnEnv = withPreferredPath(spawnEnv, commandBinDir, c.platform)
	}

	runtimeTmp := ""
	if IsUnpackingAgent(agent.ID) {
		tmpDir, err := c.acquireRuntimeTempDir()
		if err != nil {
			return ResolvedAgent{}, err
		}
		runtimeTmp = tmpDir
		spawnEnv = applyRuntimeTempEnv(spawnEnv, tmpDir, c.platform)
	}

	agentCopy := agent
	extendFalse := false
	return ResolvedAgent{
		Agent:        &agentCopy,
		Distribution: dist.Kind,
		Spawn: acp.ProcessSpec{
			Command:   command,
			Args:      args,
			Cwd:       cwd,
			Env:       spawnEnv,
			ExtendEnv: &extendFalse,
		},
		RuntimeTempDir: runtimeTmp,
	}, nil
}

func (c *Catalog) acquireRuntimeTempDir() (string, error) {
	if err := os.MkdirAll(c.runtimeTempDir, 0o755); err != nil {
		return "", &RegistryError{
			Reason:  ErrReasonInstallFailed,
			Message: "Could not create a temp directory for the ACP agent.",
			Cause:   err,
		}
	}
	dir, err := os.MkdirTemp(c.runtimeTempDir, "run-")
	if err != nil {
		return "", &RegistryError{
			Reason:  ErrReasonInstallFailed,
			Message: "Could not create a temp directory for the ACP agent.",
			Cause:   err,
		}
	}
	return dir, nil
}

func applyRuntimeTempEnv(env map[string]string, dir string, plat string) map[string]string {
	out := make(map[string]string, len(env)+2)
	if plat != "windows" && plat != "win32" {
		for k, v := range env {
			out[k] = v
		}
		out["TMPDIR"] = dir
		return out
	}
	for k, v := range env {
		lower := strings.ToLower(k)
		if lower == "temp" || lower == "tmp" {
			continue
		}
		out[k] = v
	}
	out["TEMP"] = dir
	out["TMP"] = dir
	return out
}

func (c *Catalog) validateLocalExecutable(command string) error {
	if (c.platform == "windows" || c.platform == "win32") && winBatchPattern.MatchString(command) {
		return &RegistryError{
			Reason:  ErrReasonRunnerUnavailable,
			Message: "Local ACP commands launch without a shell. For a Windows batch wrapper, configure the underlying executable (for example node.exe) and pass the script path as an argument.",
		}
	}
	return nil
}

func (c *Catalog) agentInstallRoot(agent RegistryAgent) string {
	return filepath.Join(c.toolsDir, agent.ID, url.PathEscape(agent.Version))
}

func (c *Catalog) packageInstallRoot(agent RegistryAgent, dist DistributionKind) string {
	subdir := "python"
	if dist == DistributionNpx {
		subdir = "npm"
	}
	return filepath.Join(c.agentInstallRoot(agent), subdir)
}

func (c *Catalog) packageBinDirectory(agent RegistryAgent, dist DistributionKind) string {
	root := c.packageInstallRoot(agent, dist)
	if dist == DistributionNpx && (c.platform == "windows" || c.platform == "win32") {
		return root
	}
	return filepath.Join(root, "bin")
}

func (c *Catalog) binaryInstallPaths(agent RegistryAgent, target BinaryTarget) (string, string, bool) {
	segments, ok := NormalizeRegistryCommandPath(target.Cmd)
	if !ok {
		return "", "", false
	}
	matched := c.platformTarget
	for _, cand := range PlatformTargetCandidates(c.platformTarget) {
		if entry, exists := agent.Distribution.Binary[string(cand)]; exists && entry.Archive == target.Archive && entry.Cmd == target.Cmd {
			matched = cand
			break
		}
	}
	if matched == "" {
		return "", "", false
	}
	installRoot := filepath.Join(c.agentInstallRoot(agent), string(matched))
	execPath := filepath.Join(append([]string{installRoot}, segments...)...)
	return installRoot, execPath, true
}

func (c *Catalog) hasAnyInstalledBinaryVersion(agentID string) bool {
	agentRoot := filepath.Join(c.toolsDir, agentID)
	entries, err := os.ReadDir(agentRoot)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		for _, cand := range PlatformTargetCandidates(c.platformTarget) {
			if _, err := os.Stat(filepath.Join(agentRoot, entry.Name(), string(cand))); err == nil {
				return true
			}
		}
	}
	return false
}

func (c *Catalog) assertExecutableInRoot(root, executablePath string, makeExecutable bool) (string, error) {
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", &RegistryError{Reason: ErrReasonArchiveInvalid, Message: "Could not resolve ACP Registry install root.", Cause: err}
	}
	execReal, err := filepath.EvalSymlinks(executablePath)
	if err != nil {
		return "", &RegistryError{Reason: ErrReasonArchiveInvalid, Message: "Could not resolve ACP Registry executable.", Cause: err}
	}
	rel, err := filepath.Rel(rootReal, execReal)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", &RegistryError{
			Reason:  ErrReasonArchiveInvalid,
			Message: "ACP Registry archive command resolves outside its installation directory.",
		}
	}
	if makeExecutable && c.platform != "windows" && c.platform != "win32" {
		if err := os.Chmod(execReal, 0o755); err != nil {
			return "", &RegistryError{Reason: ErrReasonInstallFailed, Message: "Could not mark ACP Registry executable.", Cause: err}
		}
	}
	info, err := os.Stat(execReal)
	if err != nil || !info.Mode().IsRegular() {
		return "", &RegistryError{
			Reason:  ErrReasonArchiveInvalid,
			Message: "ACP Registry archive command is not a regular executable file.",
			Cause:   err,
		}
	}
	if c.platform != "windows" && c.platform != "win32" && info.Mode()&0o111 == 0 {
		return "", &RegistryError{
			Reason:  ErrReasonArchiveInvalid,
			Message: "ACP Registry archive command is not a regular executable file.",
		}
	}
	return execReal, nil
}

func (c *Catalog) installBinary(ctx context.Context, agent RegistryAgent, target BinaryTarget) (string, error) {
	if c.platformTarget == "" {
		return "", &RegistryError{
			Reason:  ErrReasonUnsupportedPlatform,
			Message: fmt.Sprintf("ACP Registry does not support platform %s-%s.", c.platform, c.arch),
		}
	}
	installRoot, execPath, ok := c.binaryInstallPaths(agent, target)
	if !ok {
		return "", &RegistryError{
			Reason:  ErrReasonArchiveInvalid,
			Message: fmt.Sprintf("ACP Registry agent %s declares an unsafe command path '%s'.", agent.ID, target.Cmd),
		}
	}
	if _, err := os.Stat(execPath); err == nil {
		return c.assertExecutableInRoot(installRoot, execPath, false)
	}

	parent := filepath.Dir(installRoot)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", &RegistryError{
			Reason:  ErrReasonInstallFailed,
			Message: fmt.Sprintf("Could not create ACP Registry cache for %s.", agent.ID),
			Cause:   err,
		}
	}

	tmpRoot, err := os.MkdirTemp(parent, "."+agent.ID+"-install-")
	if err != nil {
		return "", &RegistryError{
			Reason:  ErrReasonInstallFailed,
			Message: fmt.Sprintf("Could not create staging directory for %s.", agent.ID),
			Cause:   err,
		}
	}
	defer os.RemoveAll(tmpRoot)

	extractRoot := filepath.Join(tmpRoot, "extracted")
	if err := os.MkdirAll(extractRoot, 0o755); err != nil {
		return "", &RegistryError{Reason: ErrReasonInstallFailed, Message: "Could not create extraction directory.", Cause: err}
	}

	kind := detectArchiveKind(target.Archive)
	archivePath := filepath.Join(tmpRoot, archiveFileName(kind))
	if err := c.downloadAndVerifyArchive(ctx, agent, target, archivePath); err != nil {
		return "", err
	}

	segments, _ := NormalizeRegistryCommandPath(target.Cmd)
	switch kind {
	case "raw":
		destPath := filepath.Join(append([]string{extractRoot}, segments...)...)
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return "", &RegistryError{Reason: ErrReasonInstallFailed, Message: "Could not create raw binary directory.", Cause: err}
		}
		if err := os.Rename(archivePath, destPath); err != nil {
			return "", &RegistryError{Reason: ErrReasonInstallFailed, Message: "Could not move raw binary.", Cause: err}
		}
	case "tar_gz":
		if err := extractTarArchive(archivePath, extractRoot, "gzip"); err != nil {
			return "", err
		}
	case "tar_bz2":
		if err := extractTarArchive(archivePath, extractRoot, "bzip2"); err != nil {
			return "", err
		}
	case "zip":
		if err := extractZipArchive(archivePath, extractRoot); err != nil {
			return "", err
		}
	}

	stagedExec := filepath.Join(append([]string{extractRoot}, segments...)...)
	if _, err := os.Stat(stagedExec); err != nil {
		return "", &RegistryError{
			Reason:  ErrReasonArchiveInvalid,
			Message: fmt.Sprintf("ACP Registry archive for %s did not contain '%s'.", agent.ID, target.Cmd),
			Cause:   err,
		}
	}
	if _, err := c.assertExecutableInRoot(extractRoot, stagedExec, true); err != nil {
		return "", err
	}

	_ = os.RemoveAll(installRoot)
	if err := os.Rename(extractRoot, installRoot); err != nil {
		return "", &RegistryError{
			Reason:  ErrReasonInstallFailed,
			Message: fmt.Sprintf("Could not install ACP Registry agent %s.", agent.ID),
			Cause:   err,
		}
	}
	return c.assertExecutableInRoot(installRoot, execPath, false)
}

func (c *Catalog) downloadAndVerifyArchive(ctx context.Context, agent RegistryAgent, target BinaryTarget, destPath string) error {
	reqCtx, cancel := context.WithTimeout(ctx, ArchiveRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target.Archive, nil)
	if err != nil {
		return &RegistryError{
			Reason:  ErrReasonDownloadFailed,
			Message: fmt.Sprintf("Could not download ACP Registry agent %s %s.", agent.ID, agent.Version),
			Cause:   err,
		}
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return &RegistryError{
			Reason:  ErrReasonDownloadFailed,
			Message: fmt.Sprintf("Could not download ACP Registry agent %s %s.", agent.ID, agent.Version),
			Cause:   err,
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &RegistryError{
			Reason:  ErrReasonDownloadFailed,
			Message: fmt.Sprintf("Could not download ACP Registry agent %s %s (HTTP %d).", agent.ID, agent.Version, resp.StatusCode),
		}
	}

	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return &RegistryError{Reason: ErrReasonDownloadFailed, Message: "Could not open archive destination.", Cause: err}
	}
	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, MaxArchiveBytes+1)
	written, copyErr := io.Copy(io.MultiWriter(f, hasher), limited)
	closeErr := f.Close()
	if copyErr != nil {
		return &RegistryError{
			Reason:  ErrReasonDownloadFailed,
			Message: fmt.Sprintf("Could not save ACP Registry agent %s %s.", agent.ID, agent.Version),
			Cause:   copyErr,
		}
	}
	if closeErr != nil {
		return &RegistryError{Reason: ErrReasonDownloadFailed, Message: "Could not close downloaded archive.", Cause: closeErr}
	}
	if written > MaxArchiveBytes {
		return &RegistryError{
			Reason:  ErrReasonArchiveInvalid,
			Message: fmt.Sprintf("ACP Registry agent %s archive exceeds %d bytes.", agent.ID, MaxArchiveBytes),
		}
	}
	if target.SHA256 != "" {
		actual := hex.EncodeToString(hasher.Sum(nil))
		if !strings.EqualFold(actual, target.SHA256) {
			return &RegistryError{
				Reason:  ErrReasonChecksumMismatch,
				Message: fmt.Sprintf("ACP Registry agent %s download did not match its declared SHA-256.", agent.ID),
			}
		}
	}
	return nil
}

func detectArchiveKind(rawURL string) string {
	u, err := url.Parse(rawURL)
	p := strings.ToLower(rawURL)
	if err == nil {
		p = strings.ToLower(u.Path)
	}
	if strings.HasSuffix(p, ".tar.gz") || strings.HasSuffix(p, ".tgz") {
		return "tar_gz"
	}
	if strings.HasSuffix(p, ".tar.bz2") || strings.HasSuffix(p, ".tbz2") {
		return "tar_bz2"
	}
	if strings.HasSuffix(p, ".zip") {
		return "zip"
	}
	return "raw"
}

func archiveFileName(kind string) string {
	switch kind {
	case "tar_gz":
		return "agent.tar.gz"
	case "tar_bz2":
		return "agent.tar.bz2"
	case "zip":
		return "agent.zip"
	default:
		return "agent.bin"
	}
}

func extractTarArchive(archivePath, destDir, compression string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return &RegistryError{Reason: ErrReasonArchiveInvalid, Message: "Could not open tar archive.", Cause: err}
	}
	defer f.Close()

	var reader io.Reader = f
	if compression == "gzip" {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return &RegistryError{Reason: ErrReasonArchiveInvalid, Message: "Invalid gzip archive.", Cause: err}
		}
		defer gz.Close()
		reader = gz
	} else if compression == "bzip2" {
		reader = bzip2.NewReader(f)
	}

	tr := tar.NewReader(reader)
	var totalBytes int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return &RegistryError{Reason: ErrReasonArchiveInvalid, Message: "Corrupt tar archive.", Cause: err}
		}
		if hdr.Name == "." || hdr.Name == "./" {
			continue
		}
		segments, ok := NormalizeRegistryCommandPath(hdr.Name)
		if !ok {
			return &RegistryError{Reason: ErrReasonArchiveInvalid, Message: "ACP Registry archive contains an unsafe path."}
		}
		targetPath := filepath.Join(append([]string{destDir}, segments...)...)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return &RegistryError{Reason: ErrReasonInstallFailed, Message: "Could not extract archive directory.", Cause: err}
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
				return &RegistryError{Reason: ErrReasonInstallFailed, Message: "Could not create archive parent directory.", Cause: err}
			}
			mode := os.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return &RegistryError{Reason: ErrReasonInstallFailed, Message: "Could not create extracted file.", Cause: err}
			}
			n, copyErr := io.Copy(out, io.LimitReader(tr, MaxArchiveBytes-totalBytes+1))
			closeErr := out.Close()
			totalBytes += n
			if copyErr != nil || closeErr != nil || totalBytes > MaxArchiveBytes {
				return &RegistryError{Reason: ErrReasonArchiveInvalid, Message: "Failed to extract file from tar archive.", Cause: copyErr}
			}
		case tar.TypeSymlink:
			linkTarget := hdr.Linkname
			if filepath.IsAbs(linkTarget) {
				return &RegistryError{Reason: ErrReasonArchiveInvalid, Message: "ACP Registry archive contains an unsafe symlink."}
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(targetPath), linkTarget))
			rel, err := filepath.Rel(destDir, resolved)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				return &RegistryError{Reason: ErrReasonArchiveInvalid, Message: "ACP Registry archive contains a symlink escaping install root."}
			}
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
				return &RegistryError{Reason: ErrReasonInstallFailed, Message: "Could not create symlink parent directory.", Cause: err}
			}
			_ = os.Remove(targetPath)
			if err := os.Symlink(linkTarget, targetPath); err != nil {
				return &RegistryError{Reason: ErrReasonInstallFailed, Message: "Could not create extracted symlink.", Cause: err}
			}
		}
	}
	return nil
}

func extractZipArchive(archivePath, destDir string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return &RegistryError{Reason: ErrReasonArchiveInvalid, Message: "Invalid zip archive.", Cause: err}
	}
	defer zr.Close()

	var totalBytes int64
	for _, f := range zr.File {
		if f.Name == "." || f.Name == "./" {
			continue
		}
		segments, ok := NormalizeRegistryCommandPath(f.Name)
		if !ok {
			return &RegistryError{Reason: ErrReasonArchiveInvalid, Message: "ACP Registry archive contains an unsafe path."}
		}
		targetPath := filepath.Join(append([]string{destDir}, segments...)...)
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return &RegistryError{Reason: ErrReasonInstallFailed, Message: "Could not extract zip directory.", Cause: err}
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return &RegistryError{Reason: ErrReasonInstallFailed, Message: "Could not create zip parent directory.", Cause: err}
		}
		rc, err := f.Open()
		if err != nil {
			return &RegistryError{Reason: ErrReasonArchiveInvalid, Message: "Could not open zip entry.", Cause: err}
		}
		mode := f.Mode().Perm()
		if mode == 0 {
			mode = 0o644
		}
		out, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			_ = rc.Close()
			return &RegistryError{Reason: ErrReasonInstallFailed, Message: "Could not write extracted zip file.", Cause: err}
		}
		n, copyErr := io.Copy(out, io.LimitReader(rc, MaxArchiveBytes-totalBytes+1))
		closeErr := out.Close()
		_ = rc.Close()
		totalBytes += n
		if copyErr != nil || closeErr != nil || totalBytes > MaxArchiveBytes {
			return &RegistryError{Reason: ErrReasonArchiveInvalid, Message: "Failed to extract file from zip archive.", Cause: copyErr}
		}
	}
	return nil
}

type exactPackageSpec struct {
	Name    string
	Version string
}

func parseNpxPackageSpec(spec string) exactPackageSpec {
	idx := strings.LastIndex(spec, "@")
	if idx <= 0 {
		return exactPackageSpec{Name: spec}
	}
	ver := spec[idx+1:]
	if len(ver) > 0 && (ver[0] == 'v' || ver[0] == 'V') {
		ver = ver[1:]
	}
	return exactPackageSpec{Name: spec[:idx], Version: ver}
}

func parseUvxPackageSpec(spec string) exactPackageSpec {
	idx := strings.LastIndex(spec, "==")
	sepLen := 2
	if idx < 0 {
		idx = strings.LastIndex(spec, "@")
		sepLen = 1
	}
	if idx <= 0 {
		return exactPackageSpec{Name: spec}
	}
	ver := spec[idx+sepLen:]
	if len(ver) > 0 && (ver[0] == 'v' || ver[0] == 'V') {
		ver = ver[1:]
	}
	return exactPackageSpec{Name: spec[:idx], Version: ver}
}

func packageManagerFor(dist DistributionKind) string {
	switch dist {
	case DistributionNpx:
		return "npm"
	case DistributionUvx:
		return "uv"
	default:
		return ""
	}
}

func packageCommandCandidates(agent RegistryAgent, packageName string) []string {
	parts := strings.Split(packageName, "/")
	unscoped := parts[len(parts)-1]
	raw := []string{agent.ID, unscoped, strings.TrimSuffix(unscoped, "-acp")}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, cand := range raw {
		if !packageCmdPattern.MatchString(cand) {
			continue
		}
		if _, dup := seen[cand]; dup {
			continue
		}
		seen[cand] = struct{}{}
		out = append(out, cand)
	}
	return out
}

func (c *Catalog) packageReceiptPath(agentID string, dist DistributionKind, managerPath string) string {
	sum := sha256.Sum256([]byte(string(dist) + "\x00" + managerPath))
	digest := hex.EncodeToString(sum[:])[:16]
	return filepath.Join(c.receiptsDir, fmt.Sprintf("%s-%s.json", agentID, digest))
}

func (c *Catalog) readPackageReceipt(agent RegistryAgent, dist DistributionKind, packageSpec, managerPath string) (packageInstallReceipt, bool) {
	data, err := os.ReadFile(c.packageReceiptPath(agent.ID, dist, managerPath))
	if err != nil {
		return packageInstallReceipt{}, false
	}
	var receipt packageInstallReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return packageInstallReceipt{}, false
	}
	if receipt.AgentID != agent.ID ||
		receipt.AgentVersion != agent.Version ||
		receipt.Distribution != dist ||
		receipt.PackageSpec != packageSpec ||
		receipt.ManagerPath != managerPath ||
		receipt.BinDirectory != c.packageBinDirectory(agent, dist) ||
		filepath.Dir(receipt.ExecutablePath) != receipt.BinDirectory {
		return packageInstallReceipt{}, false
	}
	if _, err := os.Stat(receipt.ExecutablePath); err != nil {
		return packageInstallReceipt{}, false
	}
	if dist == DistributionNpx {
		id := parseNpxPackageSpec(packageSpec)
		if receipt.PackageRoot == "" || receipt.PackageVersion != id.Version {
			return packageInstallReceipt{}, false
		}
		manifest, ok := readNpmPackageManifest(filepath.Join(receipt.PackageRoot, "package.json"))
		if !ok || manifest.Name != id.Name || manifest.Version != id.Version {
			return packageInstallReceipt{}, false
		}
	}
	return receipt, true
}

func (c *Catalog) writePackageReceipt(receipt packageInstallReceipt) error {
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileAtomically(c.packageReceiptPath(receipt.AgentID, receipt.Distribution, receipt.ManagerPath), data, 0o644)
}

type npmManifest struct {
	Name    string
	Version string
	BinStr  string
	BinMap  map[string]string
}

func readNpmPackageManifest(path string) (npmManifest, bool) {
	info, err := os.Stat(path)
	if err != nil || info.Size() > MaxPackageManifestSize {
		return npmManifest{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return npmManifest{}, false
	}
	var raw struct {
		Name    string          `json:"name"`
		Version string          `json:"version"`
		Bin     json.RawMessage `json:"bin"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.Name == "" || raw.Version == "" || len(raw.Bin) == 0 {
		return npmManifest{}, false
	}
	out := npmManifest{Name: raw.Name, Version: raw.Version}
	var s string
	if err := json.Unmarshal(raw.Bin, &s); err == nil && s != "" {
		out.BinStr = s
		return out, true
	}
	var m map[string]string
	if err := json.Unmarshal(raw.Bin, &m); err == nil && len(m) > 0 {
		out.BinMap = m
		return out, true
	}
	return npmManifest{}, false
}

func selectNpmCommandName(agent RegistryAgent, packageName string, manifest npmManifest) string {
	parts := strings.Split(packageName, "/")
	base := parts[len(parts)-1]
	if manifest.BinStr != "" {
		return base
	}
	keys := make([]string, 0, len(manifest.BinMap))
	for k := range manifest.BinMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 1 {
		return keys[0]
	}
	if _, ok := manifest.BinMap[base]; ok {
		return base
	}
	if _, ok := manifest.BinMap[agent.ID]; ok {
		return agent.ID
	}
	targets := make(map[string]struct{}, len(manifest.BinMap))
	for _, v := range manifest.BinMap {
		targets[v] = struct{}{}
	}
	if len(targets) == 1 && len(keys) > 0 {
		return keys[0]
	}
	return ""
}

func (c *Catalog) ensureGlobalPackage(
	ctx context.Context,
	agent RegistryAgent,
	dist DistributionKind,
	packageSpec string,
	env map[string]string,
) (packageInstallReceipt, error) {
	mgr := packageManagerFor(dist)
	managerPath, err := c.lookPath(mgr, env)
	if err != nil {
		return packageInstallReceipt{}, &RegistryError{
			Reason:  ErrReasonRunnerUnavailable,
			Message: fmt.Sprintf("ACP Registry agent %s requires '%s', but it is not available on this environment's PATH.", agent.ID, mgr),
			Cause:   err,
		}
	}
	if receipt, ok := c.readPackageReceipt(agent, dist, packageSpec, managerPath); ok && dist == DistributionNpx {
		return receipt, nil
	}

	pkgRoot := c.packageInstallRoot(agent, dist)
	if err := os.MkdirAll(pkgRoot, 0o755); err != nil {
		return packageInstallReceipt{}, &RegistryError{
			Reason:  ErrReasonInstallFailed,
			Message: fmt.Sprintf("Could not create the managed install directory for %s.", agent.ID),
			Cause:   err,
		}
	}

	pkgEnv := cloneStringMap(env)
	if dist == DistributionNpx {
		if c.platform == "windows" || c.platform == "win32" {
			for k := range pkgEnv {
				if strings.EqualFold(k, "npm_config_prefix") {
					delete(pkgEnv, k)
				}
			}
		}
		pkgEnv["npm_config_prefix"] = pkgRoot
	} else {
		pkgEnv["UV_TOOL_DIR"] = pkgRoot
		pkgEnv["UV_TOOL_BIN_DIR"] = c.packageBinDirectory(agent, dist)
	}

	discover := func() (packageInstallReceipt, bool, error) {
		if dist == DistributionNpx {
			return c.discoverNpmGlobalPackage(ctx, agent, packageSpec, managerPath, pkgRoot, pkgEnv)
		}
		return c.discoverUvGlobalPackage(ctx, agent, packageSpec, managerPath, pkgEnv)
	}

	if existing, ok, err := discover(); err != nil {
		return packageInstallReceipt{}, err
	} else if ok {
		_ = c.writePackageReceipt(existing)
		return existing, nil
	}

	installEnv := withPreferredPath(pkgEnv, filepath.Dir(managerPath), c.platform)
	if dist == DistributionNpx {
		if _, err := runInstallCommand(ctx, managerPath, []string{"install", "--global", packageSpec, "--prefix", pkgRoot}, installEnv, PackageInstallTimeout); err != nil {
			return packageInstallReceipt{}, err
		}
	} else {
		if _, err := runInstallCommand(ctx, managerPath, []string{"tool", "install", "--force", packageSpec}, installEnv, PackageInstallTimeout); err != nil {
			return packageInstallReceipt{}, err
		}
	}

	installed, ok, err := discover()
	if err != nil {
		return packageInstallReceipt{}, err
	}
	if !ok {
		return packageInstallReceipt{}, &RegistryError{
			Reason:  ErrReasonInstallFailed,
			Message: fmt.Sprintf("ACP Registry installed %s, but could not resolve its global command.", packageSpec),
		}
	}
	if err := c.writePackageReceipt(installed); err != nil {
		return packageInstallReceipt{}, &RegistryError{
			Reason:  ErrReasonInstallFailed,
			Message: "Could not record the globally installed ACP Registry command.",
			Cause:   err,
		}
	}
	return installed, nil
}

func (c *Catalog) discoverNpmGlobalPackage(
	ctx context.Context,
	agent RegistryAgent,
	packageSpec, managerPath, managedPrefix string,
	env map[string]string,
) (packageInstallReceipt, bool, error) {
	id := parseNpxPackageSpec(packageSpec)
	rootOut, err := runInstallCommand(ctx, managerPath, []string{"root", "--global", "--prefix", managedPrefix}, env, PackageQueryTimeout)
	if err != nil {
		return packageInstallReceipt{}, false, err
	}
	globalRoot, err := parseSingleAbsPath(managerPath, rootOut)
	if err != nil {
		return packageInstallReceipt{}, false, err
	}
	prefixOut, err := runInstallCommand(ctx, managerPath, []string{"prefix", "--global", "--prefix", managedPrefix}, env, PackageQueryTimeout)
	if err != nil {
		return packageInstallReceipt{}, false, err
	}
	globalPrefix, err := parseSingleAbsPath(managerPath, prefixOut)
	if err != nil {
		return packageInstallReceipt{}, false, err
	}
	if !samePath(globalPrefix, managedPrefix, c.platform) {
		return packageInstallReceipt{}, false, &RegistryError{
			Reason:  ErrReasonInstallFailed,
			Message: fmt.Sprintf("'%s' reported global prefix %s instead of T3's managed prefix %s. It may be a shim that ignores --prefix; put a real npm first on PATH.", managerPath, globalPrefix, managedPrefix),
		}
	}

	pkgRoot := filepath.Join(append([]string{globalRoot}, strings.Split(id.Name, "/")...)...)
	manifest, ok := readNpmPackageManifest(filepath.Join(pkgRoot, "package.json"))
	if !ok || manifest.Name != id.Name || manifest.Version != id.Version {
		return packageInstallReceipt{}, false, nil
	}
	cmdName := selectNpmCommandName(agent, id.Name, manifest)
	if cmdName == "" {
		return packageInstallReceipt{}, false, nil
	}
	binDir := filepath.Join(globalPrefix, "bin")
	if c.platform == "windows" || c.platform == "win32" {
		binDir = globalPrefix
	}
	execPath, err := c.lookPath(filepath.Join(binDir, cmdName), env)
	if err != nil {
		return packageInstallReceipt{}, false, nil
	}
	return packageInstallReceipt{
		AgentID:        agent.ID,
		AgentVersion:   agent.Version,
		Distribution:   DistributionNpx,
		PackageSpec:    packageSpec,
		ManagerPath:    managerPath,
		BinDirectory:   binDir,
		ExecutablePath: execPath,
		PackageRoot:    pkgRoot,
		PackageVersion: manifest.Version,
	}, true, nil
}

func (c *Catalog) discoverUvGlobalPackage(
	ctx context.Context,
	agent RegistryAgent,
	packageSpec, managerPath string,
	env map[string]string,
) (packageInstallReceipt, bool, error) {
	id := parseUvxPackageSpec(packageSpec)
	toolsOut, err := runInstallCommand(ctx, managerPath, []string{"tool", "list"}, env, PackageQueryTimeout)
	if err != nil {
		return packageInstallReceipt{}, false, err
	}
	normPkg := normalizePkgNameRe.ReplaceAllString(strings.ToLower(id.Name), "-")
	found := false
	for _, line := range strings.Split(toolsOut, "\n") {
		m := uvToolListLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if len(m) >= 3 && normalizePkgNameRe.ReplaceAllString(strings.ToLower(m[1]), "-") == normPkg && m[2] == id.Version {
			found = true
			break
		}
	}
	if !found {
		return packageInstallReceipt{}, false, nil
	}
	binOut, err := runInstallCommand(ctx, managerPath, []string{"tool", "dir", "--bin"}, env, PackageQueryTimeout)
	if err != nil {
		return packageInstallReceipt{}, false, err
	}
	binDir, err := parseSingleAbsPath(managerPath, binOut)
	if err != nil {
		return packageInstallReceipt{}, false, err
	}
	binEnv := cloneStringMap(env)
	binEnv["PATH"] = binDir
	for _, cand := range packageCommandCandidates(agent, id.Name) {
		if execPath, err := c.lookPath(cand, binEnv); err == nil {
			return packageInstallReceipt{
				AgentID:        agent.ID,
				AgentVersion:   agent.Version,
				Distribution:   DistributionUvx,
				PackageSpec:    packageSpec,
				ManagerPath:    managerPath,
				BinDirectory:   binDir,
				ExecutablePath: execPath,
				PackageVersion: id.Version,
			}, true, nil
		}
	}
	return packageInstallReceipt{}, false, nil
}

func parseSingleAbsPath(managerPath, output string) (string, error) {
	var lines []string
	for _, raw := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) != 1 || !filepath.IsAbs(lines[0]) {
		return "", &RegistryError{
			Reason:  ErrReasonInstallFailed,
			Message: fmt.Sprintf("ACP Registry package manager '%s' returned an invalid global path.", managerPath),
		}
	}
	return lines[0], nil
}

func runInstallCommand(ctx context.Context, command string, args []string, env map[string]string, timeout time.Duration) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, command, args...)
	cmd.Env = envMapToSlice(env)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		tail := strings.TrimSpace(stderr.String())
		if len(tail) > MaxCommandErrorTail {
			tail = tail[len(tail)-MaxCommandErrorTail:]
		}
		return "", &RegistryError{
			Reason:  ErrReasonInstallFailed,
			Message: fmt.Sprintf("ACP Registry install command '%s' failed: %s", command, tail),
			Cause:   err,
		}
	}
	return stdout.String(), nil
}

func registryLaunchIdentity(version string, dist ResolvedDistribution, commandOverride string) string {
	type envPair struct {
		K string `json:"k"`
		V string `json:"v"`
	}
	keys := make([]string, 0, len(dist.Env))
	for k := range dist.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	envPairs := make([]envPair, 0, len(keys))
	for _, k := range keys {
		envPairs = append(envPairs, envPair{K: k, V: dist.Env[k]})
	}
	payload := map[string]any{
		"version": version,
		"kind":    dist.Kind,
		"args":    dist.Args,
		"env":     envPairs,
	}
	if commandOverride != "" {
		payload["commandOverride"] = commandOverride
	}
	if dist.PackageName != "" {
		payload["packageName"] = dist.PackageName
	}
	if dist.BinaryTarget != nil {
		payload["archive"] = dist.BinaryTarget.Archive
		payload["cmd"] = dist.BinaryTarget.Cmd
		payload["sha256"] = dist.BinaryTarget.SHA256
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

func sameAgentIdentity(a, b RegistryIndex, norm Settings, target PlatformTarget) bool {
	idFor := func(idx RegistryIndex) string {
		agent, ok := findAgentInIndex(idx, norm.AgentID)
		if !ok {
			return ""
		}
		dist := ResolveDistribution(agent, norm.Distribution, target, false)
		if dist == nil {
			return ""
		}
		return registryLaunchIdentity(agent.Version, *dist, "")
	}
	return idFor(a) == idFor(b)
}

func findAgentInIndex(idx RegistryIndex, agentID string) (RegistryAgent, bool) {
	for _, a := range idx.Agents {
		if a.ID == agentID {
			return a, true
		}
	}
	return RegistryAgent{}, false
}

func samePath(left, right, plat string) bool {
	norm := func(p string) string {
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = filepath.Clean(p)
		}
		if plat == "windows" || plat == "win32" {
			return strings.ToLower(abs)
		}
		return abs
	}
	if norm(left) == norm(right) {
		return true
	}
	lr, err1 := filepath.EvalSymlinks(left)
	rr, err2 := filepath.EvalSymlinks(right)
	return err1 == nil && err2 == nil && norm(lr) == norm(rr)
}

func resolveExecutableInEnv(command string, env map[string]string) (string, error) {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return "", errors.New("empty command")
	}
	if strings.ContainsRune(trimmed, filepath.Separator) || strings.ContainsRune(trimmed, '/') {
		info, err := os.Stat(trimmed)
		if err != nil {
			return "", err
		}
		if info.IsDir() {
			return "", fmt.Errorf("%q is a directory", trimmed)
		}
		if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
			return "", fmt.Errorf("%q is not executable", trimmed)
		}
		return filepath.Abs(trimmed)
	}
	pathVal := readPathEnv(env)
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, trimmed)
		info, err := os.Stat(cand)
		if err != nil || info.IsDir() {
			continue
		}
		if runtime.GOOS == "windows" || info.Mode()&0o111 != 0 {
			return filepath.Abs(cand)
		}
	}
	return exec.LookPath(trimmed)
}

func readPathEnv(env map[string]string) string {
	if v, ok := env["PATH"]; ok {
		return v
	}
	for k, v := range env {
		if strings.EqualFold(k, "path") {
			return v
		}
	}
	return os.Getenv("PATH")
}

func withPreferredPath(env map[string]string, dir string, plat string) map[string]string {
	out := cloneStringMap(env)
	existing := readPathEnv(out)
	sep := string(os.PathListSeparator)
	if plat == "windows" || plat == "win32" {
		sep = ";"
	}
	if existing == "" {
		out["PATH"] = dir
	} else {
		out["PATH"] = dir + sep + existing
	}
	return out
}

func currentProcessEnv() map[string]string {
	raw := os.Environ()
	out := make(map[string]string, len(raw))
	for _, entry := range raw {
		if idx := strings.IndexByte(entry, '='); idx > 0 {
			out[entry[:idx]] = entry[idx+1:]
		}
	}
	return out
}

func effectiveEnvironment(override map[string]string) map[string]string {
	if len(override) == 0 {
		return currentProcessEnv()
	}
	return mergeStringMaps(currentProcessEnv(), override)
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func mergeStringMaps(base, overlay map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

func envMapToSlice(env map[string]string) []string {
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

func writeFileAtomically(filePath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmpPath := fmt.Sprintf("%s.%d-%s.tmp", filePath, os.Getpid(), uuid.NewString())
	if err := os.WriteFile(tmpPath, data, perm); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, filePath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func sha256HexString(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
