package service

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

const (
	SystemdUnitName    = "xocode.service"
	LaunchdLabel       = "dev.xocode.server"
	WindowsTaskName    = "xocode-server"
	DefaultOOMScoreAdj = -500
)

type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

type Options struct {
	Platform           string
	HomeDir            string
	BinaryPath         string
	ServiceDir         string
	Host               string
	Port               int
	TailscaleServe     bool
	TailscaleServePort int
	Protected          bool
	OOMScoreAdj        int
	SkipSystemCtl      bool
	Run                Runner
}

type Spec struct {
	Platform           string
	HomeDir            string
	BinaryPath         string
	EnvFile            string
	LogPath            string
	Host               string
	Port               int
	TailscaleServe     bool
	TailscaleServePort int
	Protected          bool
	OOMScoreAdj        int
	EnvVars            map[string]string
}

type Info struct {
	Platform     string `json:"platform"`
	Installed    bool   `json:"installed"`
	Running      bool   `json:"running"`
	Protected    bool   `json:"protected"`
	UnitPath     string `json:"unitPath"`
	EnvFile      string `json:"envFile"`
	EnvFileFound bool   `json:"envFileFound"`
	PublicURL    string `json:"publicUrl,omitempty"`
	Detail       string `json:"detail,omitempty"`
}

func defaultRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func (o Options) effectivePlatform() string {
	return cmp.Or(strings.TrimSpace(o.Platform), runtime.GOOS)
}

func (o Options) runner() Runner {
	if o.Run != nil {
		return o.Run
	}
	return defaultRunner
}

func (o Options) unitPath() (string, error) {
	plat := o.effectivePlatform()
	if strings.TrimSpace(o.ServiceDir) != "" {
		switch plat {
		case "linux":
			return filepath.Join(o.ServiceDir, SystemdUnitName), nil
		case "darwin":
			return filepath.Join(o.ServiceDir, LaunchdLabel+".plist"), nil
		case "windows":
			return filepath.Join(o.ServiceDir, WindowsTaskName+".xml"), nil
		default:
			return "", fmt.Errorf("unsupported service platform %q", plat)
		}
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch plat {
	case "linux":
		cfgHome := cmp.Or(strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")), filepath.Join(userHome, ".config"))
		return filepath.Join(cfgHome, "systemd", "user", SystemdUnitName), nil
	case "darwin":
		return filepath.Join(userHome, "Library", "LaunchAgents", LaunchdLabel+".plist"), nil
	case "windows":
		return filepath.Join(o.HomeDir, "run", WindowsTaskName+".xml"), nil
	default:
		return "", fmt.Errorf("unsupported service platform %q", plat)
	}
}

func buildSpec(o Options) (Spec, error) {
	home, err := filepath.Abs(o.HomeDir)
	if err != nil {
		return Spec{}, err
	}
	bin := strings.TrimSpace(o.BinaryPath)
	if bin == "" {
		bin, err = os.Executable()
		if err != nil {
			return Spec{}, err
		}
	}
	envVars, _, err := LoadEnv(home)
	if err != nil {
		return Spec{}, err
	}
	oom := o.OOMScoreAdj
	if o.Protected && oom == 0 {
		oom = DefaultOOMScoreAdj
	}
	return Spec{
		Platform:           o.effectivePlatform(),
		HomeDir:            home,
		BinaryPath:         bin,
		EnvFile:            EnvPath(home),
		LogPath:            filepath.Join(home, "run", "server.log"),
		Host:               strings.TrimSpace(o.Host),
		Port:               o.Port,
		TailscaleServe:     o.TailscaleServe,
		TailscaleServePort: o.TailscaleServePort,
		Protected:          o.Protected,
		OOMScoreAdj:        oom,
		EnvVars:            envVars,
	}, nil
}

func serveArgs(spec Spec) []string {
	args := []string{"--home", spec.HomeDir, "serve"}
	if spec.Host != "" {
		args = append(args, "--host", spec.Host)
	}
	if spec.Port > 0 {
		args = append(args, "--port", strconv.Itoa(spec.Port))
	}
	if spec.TailscaleServe {
		args = append(args, "--tailscale-serve")
	}
	if spec.TailscaleServePort > 0 {
		args = append(args, "--tailscale-serve-port", strconv.Itoa(spec.TailscaleServePort))
	}
	return args
}

func RenderSystemdUnit(spec Spec) string {
	args := append([]string{spec.BinaryPath}, serveArgs(spec)...)
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = systemdQuote(a)
	}
	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=xocode background coding-agent server\n")
	b.WriteString("After=network-online.target\n\n")
	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	fmt.Fprintf(&b, "EnvironmentFile=-%s\n", spec.EnvFile)
	fmt.Fprintf(&b, "ExecStart=%s\n", strings.Join(quoted, " "))
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=3\n")
	if spec.Protected {
		oom := spec.OOMScoreAdj
		if oom == 0 {
			oom = DefaultOOMScoreAdj
		}
		fmt.Fprintf(&b, "OOMScoreAdjust=%d\n", oom)
	}
	b.WriteString("\n[Install]\n")
	b.WriteString("WantedBy=default.target\n")
	return b.String()
}

func RenderLaunchdPlist(spec Spec) string {
	args := append([]string{spec.BinaryPath}, serveArgs(spec)...)
	env := maps.Clone(spec.EnvVars)
	if env == nil {
		env = map[string]string{}
	}
	env["XOCODE_HOME"] = spec.HomeDir

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n<dict>\n")
	fmt.Fprintf(&b, "  <key>Label</key>\n  <string>%s</string>\n", xmlEscape(LaunchdLabel))
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	for _, a := range args {
		fmt.Fprintf(&b, "    <string>%s</string>\n", xmlEscape(a))
	}
	b.WriteString("  </array>\n")
	b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	b.WriteString("  <key>KeepAlive</key>\n  <true/>\n")
	fmt.Fprintf(&b, "  <key>StandardOutPath</key>\n  <string>%s</string>\n", xmlEscape(spec.LogPath))
	fmt.Fprintf(&b, "  <key>StandardErrorPath</key>\n  <string>%s</string>\n", xmlEscape(spec.LogPath))
	if spec.Protected {
		b.WriteString("  <key>ProcessType</key>\n  <string>Interactive</string>\n")
		b.WriteString("  <key>LowPriorityIO</key>\n  <false/>\n")
	}
	b.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n")
	for _, k := range slices.Sorted(maps.Keys(env)) {
		fmt.Fprintf(&b, "    <key>%s</key>\n    <string>%s</string>\n", xmlEscape(k), xmlEscape(env[k]))
	}
	b.WriteString("  </dict>\n")
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func RenderWindowsTaskXML(spec Spec) string {
	args := serveArgs(spec)
	quotedArgs := make([]string, len(args))
	for i, a := range args {
		if strings.ContainsAny(a, " \t\"") {
			quotedArgs[i] = strconv.Quote(a)
		} else {
			quotedArgs[i] = a
		}
	}
	priority := 7
	if spec.Protected {
		priority = 4
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">` + "\n")
	b.WriteString("  <RegistrationInfo>\n")
	b.WriteString("    <Description>xocode background coding-agent server</Description>\n")
	b.WriteString("  </RegistrationInfo>\n")
	b.WriteString("  <Triggers>\n    <LogonTrigger>\n      <Enabled>true</Enabled>\n    </LogonTrigger>\n  </Triggers>\n")
	b.WriteString("  <Settings>\n")
	b.WriteString("    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>\n")
	b.WriteString("    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>\n")
	b.WriteString("    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>\n")
	b.WriteString("    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>\n")
	fmt.Fprintf(&b, "    <Priority>%d</Priority>\n", priority)
	b.WriteString("    <RestartOnFailure>\n      <Interval>PT1M</Interval>\n      <Count>3</Count>\n    </RestartOnFailure>\n")
	b.WriteString("  </Settings>\n")
	b.WriteString("  <Actions Context=\"Author\">\n    <Exec>\n")
	fmt.Fprintf(&b, "      <Command>%s</Command>\n", xmlEscape(spec.BinaryPath))
	fmt.Fprintf(&b, "      <Arguments>%s</Arguments>\n", xmlEscape(strings.Join(quotedArgs, " ")))
	b.WriteString("    </Exec>\n  </Actions>\n")
	b.WriteString("</Task>\n")
	return b.String()
}

func RenderDefinition(spec Spec) (string, error) {
	switch spec.Platform {
	case "linux":
		return RenderSystemdUnit(spec), nil
	case "darwin":
		return RenderLaunchdPlist(spec), nil
	case "windows":
		return RenderWindowsTaskXML(spec), nil
	default:
		return "", fmt.Errorf("unsupported service platform %q", spec.Platform)
	}
}

func Install(ctx context.Context, o Options) (Info, error) {
	defaults := map[string]string{}
	if path := os.Getenv("PATH"); path != "" {
		defaults["PATH"] = path
	}
	envPath, _, err := EnsureEnvFile(o.HomeDir, defaults)
	if err != nil {
		return Info{}, err
	}
	spec, err := buildSpec(o)
	if err != nil {
		return Info{}, err
	}
	content, err := RenderDefinition(spec)
	if err != nil {
		return Info{}, err
	}
	unitPath, err := o.unitPath()
	if err != nil {
		return Info{}, err
	}
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o700); err != nil {
		return Info{}, err
	}
	if err := os.WriteFile(unitPath, []byte(content), 0o600); err != nil {
		return Info{}, err
	}

	info := Info{
		Platform:     spec.Platform,
		Installed:    true,
		Protected:    spec.Protected,
		UnitPath:     unitPath,
		EnvFile:      envPath,
		EnvFileFound: true,
	}
	if o.SkipSystemCtl {
		info.Detail = "unit written (service manager activation skipped)"
		return info, nil
	}
	run := o.runner()
	switch spec.Platform {
	case "linux":
		if _, err := run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			info.Detail = "unit written; systemctl daemon-reload unavailable: " + strings.TrimSpace(err.Error())
			return info, nil
		}
		if out, err := run(ctx, "systemctl", "--user", "enable", "--now", SystemdUnitName); err != nil {
			info.Detail = "unit written; systemctl enable failed: " + strings.TrimSpace(string(out))
			return info, nil
		}
		info.Running = true
		info.Detail = "systemd user service enabled and started"
	case "darwin":
		if out, err := run(ctx, "launchctl", "load", "-w", unitPath); err != nil {
			info.Detail = "plist written; launchctl load failed: " + strings.TrimSpace(string(out))
			return info, nil
		}
		info.Running = true
		info.Detail = "launchd agent loaded"
	case "windows":
		if out, err := run(ctx, "schtasks", "/Create", "/TN", WindowsTaskName, "/XML", unitPath, "/F"); err != nil {
			info.Detail = "task XML written; schtasks create failed: " + strings.TrimSpace(string(out))
			return info, nil
		}
		info.Running = true
		info.Detail = "Windows scheduled task registered"
	}
	return info, nil
}

func Status(ctx context.Context, o Options) (Info, error) {
	plat := o.effectivePlatform()
	unitPath, err := o.unitPath()
	if err != nil {
		return Info{}, err
	}
	envPath := EnvPath(o.HomeDir)
	_, envErr := os.Stat(envPath)
	info := Info{
		Platform:     plat,
		UnitPath:     unitPath,
		EnvFile:      envPath,
		EnvFileFound: envErr == nil,
	}
	raw, err := os.ReadFile(unitPath)
	if errors.Is(err, os.ErrNotExist) {
		info.Detail = "service is not installed"
		return info, nil
	}
	if err != nil {
		return info, err
	}
	info.Installed = true
	text := string(raw)
	info.Protected = strings.Contains(text, "OOMScoreAdjust=") ||
		strings.Contains(text, "<string>Interactive</string>") ||
		strings.Contains(text, "<Priority>4</Priority>")

	if o.SkipSystemCtl {
		info.Detail = "installed"
		return info, nil
	}
	run := o.runner()
	switch plat {
	case "linux":
		out, err := run(ctx, "systemctl", "--user", "is-active", SystemdUnitName)
		state := strings.TrimSpace(string(out))
		info.Running = err == nil && state == "active"
		info.Detail = cmp.Or(state, "inactive")
	case "darwin":
		out, err := run(ctx, "launchctl", "list", LaunchdLabel)
		info.Running = err == nil
		info.Detail = cmp.Or(strings.TrimSpace(string(out)), "loaded")
		if err != nil {
			info.Detail = "not loaded"
		}
	case "windows":
		out, err := run(ctx, "schtasks", "/Query", "/TN", WindowsTaskName)
		info.Running = err == nil && strings.Contains(string(out), "Running")
		if err != nil {
			info.Detail = "not registered"
		} else {
			info.Detail = "registered"
		}
	}
	return info, nil
}

func Restart(ctx context.Context, o Options) (Info, error) {
	info, err := Status(ctx, o)
	if err != nil {
		return info, err
	}
	if !info.Installed {
		return info, fmt.Errorf("service is not installed (run `xocode service install` first)")
	}
	if o.SkipSystemCtl {
		info.Detail = "restart skipped"
		return info, nil
	}
	run := o.runner()
	switch info.Platform {
	case "linux":
		if out, err := run(ctx, "systemctl", "--user", "restart", SystemdUnitName); err != nil {
			return info, fmt.Errorf("systemctl restart: %s (%w)", strings.TrimSpace(string(out)), err)
		}
		info.Running = true
		info.Detail = "restarted"
	case "darwin":
		_, _ = run(ctx, "launchctl", "unload", info.UnitPath)
		if out, err := run(ctx, "launchctl", "load", "-w", info.UnitPath); err != nil {
			return info, fmt.Errorf("launchctl reload: %s (%w)", strings.TrimSpace(string(out)), err)
		}
		info.Running = true
		info.Detail = "restarted"
	case "windows":
		_, _ = run(ctx, "schtasks", "/End", "/TN", WindowsTaskName)
		if out, err := run(ctx, "schtasks", "/Run", "/TN", WindowsTaskName); err != nil {
			return info, fmt.Errorf("schtasks run: %s (%w)", strings.TrimSpace(string(out)), err)
		}
		info.Running = true
		info.Detail = "restarted"
	}
	return info, nil
}

func Uninstall(ctx context.Context, o Options) (Info, error) {
	info, err := Status(ctx, o)
	if err != nil {
		return info, err
	}
	if !o.SkipSystemCtl && info.Installed {
		run := o.runner()
		switch info.Platform {
		case "linux":
			_, _ = run(ctx, "systemctl", "--user", "disable", "--now", SystemdUnitName)
		case "darwin":
			_, _ = run(ctx, "launchctl", "unload", "-w", info.UnitPath)
		case "windows":
			_, _ = run(ctx, "schtasks", "/Delete", "/TN", WindowsTaskName, "/F")
		}
	}
	if err := os.Remove(info.UnitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return info, err
	}
	if !o.SkipSystemCtl && info.Platform == "linux" {
		_, _ = o.runner()(ctx, "systemctl", "--user", "daemon-reload")
	}
	info.Installed = false
	info.Running = false
	info.Protected = false
	info.Detail = "service uninstalled"
	return info, nil
}

func Protect(ctx context.Context, o Options) (Info, error) {
	o.Protected = true
	if o.OOMScoreAdj == 0 {
		o.OOMScoreAdj = DefaultOOMScoreAdj
	}
	info, err := Install(ctx, o)
	if err != nil {
		return info, err
	}
	info.Protected = true
	if info.Detail == "" {
		info.Detail = "OOM protection enabled"
	}
	return info, nil
}

func systemdQuote(arg string) string {
	if !strings.ContainsAny(arg, " \t\n\"'\\") {
		return arg
	}
	return strconv.Quote(arg)
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}
