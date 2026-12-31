package provider

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

const probeDefaultTimeout = 5 * time.Second

func WithDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

func ContainsAny(s string, needles ...string) bool {
	return slices.ContainsFunc(needles, func(needle string) bool { return strings.Contains(s, needle) })
}

func IsBareCommand(command string) bool {
	return !strings.ContainsAny(command, "/"+string(filepath.Separator))
}

func ResolveExecutable(command string) (string, error) {
	name := strings.TrimSpace(command)
	if !filepath.IsAbs(name) && !IsBareCommand(name) {
		return "", fmt.Errorf("executable %q must be an absolute path or a command name on PATH", name)
	}
	return exec.LookPath(name)
}

func CanonicalizeCWD(cwd string) string {
	trimmed := strings.TrimSpace(cwd)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return trimmed
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return abs
	}
	return resolved
}

func MergeEnv(base []string, overrides map[string]string) []string {
	src := base
	if len(src) == 0 {
		src = os.Environ()
	}
	if len(overrides) == 0 {
		return src
	}
	out := make([]string, 0, len(src)+len(overrides))
	for _, entry := range src {
		if key, _, ok := strings.Cut(entry, "="); ok {
			if _, replaced := overrides[key]; replaced {
				continue
			}
		}
		out = append(out, entry)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func EnsureBaseEnv(env []string) []string {
	if len(env) == 0 {
		return nil
	}
	overrides := make(map[string]string, len(env))
	for _, entry := range env {
		if key, val, ok := strings.Cut(entry, "="); ok {
			overrides[key] = val
		}
	}
	return MergeEnv(os.Environ(), overrides)
}

func isExplicitGitHubTokenKey(key string) bool {
	switch key {
	case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN":
		return true
	default:
		return false
	}
}

func HasExplicitGitHubToken(env []string) bool {
	for _, entry := range env {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(val) == "" {
			continue
		}
		if isExplicitGitHubTokenKey(key) {
			return true
		}
	}
	return false
}

func HasExplicitGitHubTokenMap(env map[string]string) bool {
	for k, v := range env {
		if isExplicitGitHubTokenKey(k) && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func isGitHubRoutingEnvKey(key string) bool {
	return isExplicitGitHubTokenKey(key) || key == "GH_HOST"
}

func MergeSessionEnv(providerEnv []string, sessionEnv map[string]string) []string {
	if len(sessionEnv) == 0 {
		return EnsureBaseEnv(providerEnv)
	}
	skipGitHub := HasExplicitGitHubToken(providerEnv)
	filteredSession := make(map[string]string, len(sessionEnv))
	for k, v := range sessionEnv {
		if skipGitHub && isGitHubRoutingEnvKey(k) {
			continue
		}
		filteredSession[k] = v
	}
	if len(filteredSession) == 0 {
		return EnsureBaseEnv(providerEnv)
	}
	stripAmbientGitHub := !skipGitHub && HasExplicitGitHubTokenMap(filteredSession)
	base := os.Environ()
	merged := make(map[string]string, len(base)+len(filteredSession)+len(providerEnv))
	for _, entry := range base {
		key, val, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if stripAmbientGitHub && isGitHubRoutingEnvKey(key) {
			continue
		}
		merged[key] = val
	}
	for k, v := range filteredSession {
		merged[k] = v
	}
	for _, entry := range providerEnv {
		if key, val, ok := strings.Cut(entry, "="); ok {
			merged[key] = val
		}
	}
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

func MergeSessionEnvMap(providerEnv, sessionEnv map[string]string) map[string]string {
	skipGitHub := HasExplicitGitHubTokenMap(providerEnv)
	filteredSession := make(map[string]string, len(sessionEnv))
	for k, v := range sessionEnv {
		if skipGitHub && isGitHubRoutingEnvKey(k) {
			continue
		}
		filteredSession[k] = v
	}
	if len(providerEnv) == 0 && len(filteredSession) == 0 {
		return nil
	}
	stripAmbientGitHub := !skipGitHub && HasExplicitGitHubTokenMap(filteredSession)
	base := os.Environ()
	out := make(map[string]string, len(base)+len(filteredSession)+len(providerEnv))
	for _, entry := range base {
		key, val, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if stripAmbientGitHub && isGitHubRoutingEnvKey(key) {
			continue
		}
		out[key] = val
	}
	for k, v := range filteredSession {
		out[k] = v
	}
	for k, v := range providerEnv {
		out[k] = v
	}
	return out
}

type SecretRevealer func(ctx context.Context, value string) (string, error)

func ResolveEnvSlice(ctx context.Context, env []string, reveal SecretRevealer) ([]string, error) {
	if len(env) == 0 || reveal == nil {
		return env, nil
	}
	var resolved []string
	for i, entry := range env {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || !strings.HasPrefix(val, "op://") {
			continue
		}
		if resolved == nil {
			resolved = slices.Clone(env)
		}
		plain, err := reveal(ctx, val)
		if err != nil {
			return nil, fmt.Errorf("resolve provider env %s: %w", key, err)
		}
		resolved[i] = key + "=" + plain
	}
	if resolved == nil {
		return env, nil
	}
	return resolved, nil
}

func ResolveEnvMap(ctx context.Context, env map[string]string, reveal SecretRevealer) (map[string]string, error) {
	if len(env) == 0 || reveal == nil {
		return env, nil
	}
	var resolved map[string]string
	for k, val := range env {
		if !strings.HasPrefix(val, "op://") {
			continue
		}
		if resolved == nil {
			resolved = make(map[string]string, len(env))
			for origK, origV := range env {
				resolved[origK] = origV
			}
		}
		plain, err := reveal(ctx, val)
		if err != nil {
			return nil, fmt.Errorf("resolve provider env %s: %w", k, err)
		}
		resolved[k] = plain
	}
	if resolved == nil {
		return env, nil
	}
	return resolved, nil
}
func WithLocalNoProxy(env []string) []string {
	return WithLocalNoProxyExact(EnsureBaseEnv(env))
}

func WithLocalNoProxyExact(env []string) []string {
	base := env
	if len(base) == 0 {
		base = os.Environ()
	}
	hasProxy := false
	for _, entry := range base {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(val) == "" {
			continue
		}
		if strings.EqualFold(key, "HTTP_PROXY") || strings.EqualFold(key, "ALL_PROXY") {
			hasProxy = true
			break
		}
	}
	if !hasProxy {
		return base
	}
	overrides := map[string]string{
		"NO_PROXY": appendLoopbackNoProxy(envValue(base, "NO_PROXY")),
	}
	if existing, found := lookupEnvValue(base, "no_proxy"); found {
		overrides["no_proxy"] = appendLoopbackNoProxy(existing)
	}
	return MergeEnv(base, overrides)
}

func lookupEnvValue(env []string, key string) (string, bool) {
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

func envValue(env []string, key string) string {
	v, _ := lookupEnvValue(env, key)
	return v
}

func appendLoopbackNoProxy(current string) string {
	parts := make([]string, 0, 4)
	seen := make(map[string]struct{}, 4)
	for _, raw := range strings.Split(current, ",") {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		lower := strings.ToLower(item)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		parts = append(parts, item)
	}
	for _, host := range []string{"127.0.0.1", "localhost"} {
		if _, ok := seen[host]; !ok {
			parts = append(parts, host)
		}
	}
	return strings.Join(parts, ",")
}

func ReadBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var out []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(frag) > 0 {
			if len(out)+len(frag) > maxBytes {
				return nil, fmt.Errorf("incoming line exceeded %d bytes", maxBytes)
			}
			out = append(out, frag...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return out, err
	}
}

func ProbeCommandExact(ctx context.Context, binary string, args, env []string) (string, error) {
	bin := strings.TrimSpace(binary)
	probeCtx, cancel := WithDefaultTimeout(ctx, probeDefaultTimeout)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, bin, args...)
	if effectiveEnv := EnsureBaseEnv(env); len(effectiveEnv) > 0 {
		cmd.Env = effectiveEnv
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s failed: %w (%s)", bin, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func ProbeCommand(ctx context.Context, binary string, extraArgs, probeArgs, env []string) (string, error) {
	bin := strings.TrimSpace(binary)
	probeCtx, cancel := WithDefaultTimeout(ctx, probeDefaultTimeout)
	defer cancel()

	effectiveEnv := EnsureBaseEnv(env)
	run := func(args []string) (string, error) {
		cmd := exec.CommandContext(probeCtx, bin, args...)
		if len(effectiveEnv) > 0 {
			cmd.Env = effectiveEnv
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("%s %s failed: %w (%s)", bin, strings.Join(probeArgs, " "), err, strings.TrimSpace(string(out)))
		}
		return strings.TrimSpace(string(out)), nil
	}

	if len(extraArgs) == 0 {
		return run(probeArgs)
	}
	args := make([]string, 0, len(extraArgs)+len(probeArgs))
	args = append(args, extraArgs...)
	args = append(args, probeArgs...)
	out, err := run(args)
	if err == nil || isTestHarnessArgs(extraArgs) {
		return out, err
	}
	if fallback, fallbackErr := run(probeArgs); fallbackErr == nil {
		return fallback, nil
	}
	return "", err
}

func ProbeVersion(ctx context.Context, binary string, extraArgs []string, env []string) (string, error) {
	out, err := ProbeCommand(ctx, binary, extraArgs, []string{"--version"}, env)
	if err != nil {
		return "", err
	}
	if idx := strings.IndexByte(out, '\n'); idx >= 0 {
		out = strings.TrimSpace(out[:idx])
	}
	return out, nil
}

func isTestHarnessArgs(args []string) bool {
	for _, arg := range args {
		if strings.HasPrefix(arg, "-test.") {
			return true
		}
	}
	return false
}

type ProbeCLISpec struct {
	InstanceID   domain.ProviderInstanceID
	Driver       domain.ProviderDriverKind
	DisplayName  string
	CLIName      string
	Binary       string
	ExtraArgs    []string
	Env          []string
	DefaultModel string
	Models       []string
	Curated      []ModelInfo
	Capabilities domain.ProviderCapabilities
}

func ProbeCLI(ctx context.Context, spec ProbeCLISpec) ProbeResult {
	models := MergeModelCatalog(nil, spec.Curated, spec.Models)
	res := ProbeResult{
		InstanceID:   spec.InstanceID,
		Driver:       spec.Driver,
		DisplayName:  spec.DisplayName,
		DefaultModel: ResolveDefaultModel(models, spec.DefaultModel),
		Models:       models,
		Capabilities: spec.Capabilities,
	}

	execPath, err := ResolveExecutable(spec.Binary)
	if err != nil {
		res.Detail = fmt.Sprintf("%s CLI (%s) unavailable", spec.CLIName, spec.Binary)
		res.Error = err.Error()
		if policy, ok := CompatibilityPolicyFor(spec.Driver); ok {
			res.Remediation = fmt.Sprintf("Run `xocode provider install %s` to install %s CLI.", policy.InstanceID, spec.CLIName)
		}
		return res
	}
	res.ExecutablePath = execPath
	res.Installed = true

	version, err := ProbeVersion(ctx, execPath, spec.ExtraArgs, spec.Env)
	if err != nil {
		res.Detail = fmt.Sprintf("%s CLI found but version probe failed", spec.CLIName)
		res.Error = err.Error()
		return res
	}
	res.Version = version

	if compat, hasPolicy := EvaluateCompatibility(spec.Driver, version, execPath); hasPolicy {
		res.Compatibility = compat.Status
		res.PolicyDetail = compat.PolicyDetail
		res.Remediation = compat.Remediation
		res.PackageManagerHint = compat.PackageManagerHint
		if compat.Status.BlocksExecution() {
			res.Available = false
			res.Detail = compat.PolicyDetail
			res.Error = fmt.Sprintf("%s. %s", strings.TrimSuffix(compat.PolicyDetail, "."), compat.Remediation)
			return res
		}
		res.Available = true
		if compat.Status == CompatibilityGraceful {
			res.Detail = fmt.Sprintf("%s CLI %s ready (%s)", spec.CLIName, version, compat.PolicyDetail)
			return res
		}
		res.Detail = fmt.Sprintf("%s CLI %s ready", spec.CLIName, version)
		return res
	}

	res.Available = true
	res.Detail = fmt.Sprintf("%s CLI %s ready", spec.CLIName, version)
	return res
}

func AppContextTexts(notes []AppContextNote) []string {
	var blocks []string
	for _, note := range notes {
		if text := strings.TrimSpace(note.Text); text != "" {
			blocks = append(blocks, text)
		}
	}
	return blocks
}

func IsAcceptedDecision(d domain.ApprovalDecision) bool {
	return d == domain.ApprovalAccept || d == domain.ApprovalAcceptForSession || d == domain.ApprovalAcceptAlways
}

func AnswerStrings(v any) []string {
	switch val := v.(type) {
	case nil:
		return nil
	case string:
		return []string{val}
	case []string:
		return val
	case []any:
		out := make([]string, 0, len(val))
		for _, item := range val {
			out = append(out, fmt.Sprint(item))
		}
		return out
	default:
		return []string{fmt.Sprint(val)}
	}
}

func ValidateNativeThreadID(
	driver domain.ProviderDriverKind,
	pt domain.ProviderThread,
	msg string,
	refusedBeforePrompt bool,
) (string, error) {
	if pt.NativeThreadRef == nil || strings.TrimSpace(pt.NativeThreadRef.NativeID) == "" {
		return "", &AdapterError{
			Driver:              driver,
			Class:               domain.FailureClassValidationError,
			Message:             msg,
			RefusedBeforePrompt: refusedBeforePrompt,
		}
	}
	return strings.TrimSpace(pt.NativeThreadRef.NativeID), nil
}

func CapitalizeID(id string) string {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return ""
	}
	return strings.ToUpper(trimmed[:1]) + trimmed[1:]
}

func WaitClosed(done <-chan struct{}, d time.Duration) bool {
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	default:
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

type StderrRing struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func NewStderrRing(max int) *StderrRing {
	return &StderrRing{max: max}
}

func (r *StderrRing) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.max {
		r.buf = append([]byte(nil), r.buf[len(r.buf)-r.max:]...)
	}
	return len(p), nil
}

func (r *StderrRing) Drain(src io.Reader) {
	buf := make([]byte, 1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			_, _ = r.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func (r *StderrRing) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.TrimSpace(string(r.buf))
}
