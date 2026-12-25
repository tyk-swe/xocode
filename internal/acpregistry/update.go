package acpregistry

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type InstalledAgent struct {
	ID      string
	Version string
	Command string
	Args    []string
}

type UpdateStatus struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	InstalledVersion string `json:"installedVersion"`
	LatestVersion    string `json:"latestVersion"`
	UpdateAvailable  bool   `json:"updateAvailable"`
	Kind             Kind   `json:"kind,omitempty"`
}

func InferInstalledVersion(agentID, configuredVersion, command string, args []string, agentsDir string) string {
	if v := strings.TrimSpace(configuredVersion); v != "" {
		return v
	}
	if strings.TrimSpace(agentsDir) != "" && strings.TrimSpace(agentID) != "" && strings.TrimSpace(command) != "" {
		agentBase := filepath.Clean(filepath.Join(agentsDir, agentID))
		cleanCmd := filepath.Clean(command)
		if rel, err := filepath.Rel(agentBase, cleanCmd); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if seg, _, _ := strings.Cut(rel, string(filepath.Separator)); seg != "" && seg != "." {
				return seg
			}
		}
	}
	baseCmd := strings.ToLower(filepath.Base(strings.TrimSpace(command)))
	if baseCmd == "npx" || baseCmd == "uvx" {
		for _, arg := range args {
			trimmed := strings.TrimSpace(arg)
			if trimmed == "" || strings.HasPrefix(trimmed, "-") {
				continue
			}
			if ver := parsePackageVersion(trimmed); ver != "" {
				return ver
			}
			break
		}
	}
	return ""
}

func parsePackageVersion(spec string) string {
	if _, ver, ok := strings.Cut(spec, "=="); ok {
		return strings.TrimSpace(ver)
	}
	searchFrom := 0
	if strings.HasPrefix(spec, "@") {
		slash := strings.IndexByte(spec, '/')
		if slash < 0 {
			return ""
		}
		searchFrom = slash + 1
	}
	idx := strings.IndexByte(spec[searchFrom:], '@')
	if idx < 0 {
		return ""
	}
	return strings.TrimSpace(spec[searchFrom+idx+1:])
}

func IsNewerVersion(latest, installed string) bool {
	latest = strings.TrimSpace(latest)
	installed = strings.TrimSpace(installed)
	if latest == "" {
		return false
	}
	if installed == "" {
		return true
	}
	if latest == installed {
		return false
	}
	if cmpRes, ok := compareSemver(latest, installed); ok {
		return cmpRes > 0
	}
	return latest != installed
}

type parsedSemver struct {
	major int
	minor int
	patch int
	pre   string
}

func parseSemver(raw string) (parsedSemver, bool) {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return parsedSemver{}, false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return parsedSemver{}, false
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return parsedSemver{}, false
	}
	patch := 0
	if len(parts) == 3 {
		patch, err = strconv.Atoi(parts[2])
		if err != nil {
			return parsedSemver{}, false
		}
	}
	return parsedSemver{major: major, minor: minor, patch: patch, pre: pre}, true
}

func compareSemver(a, b string) (int, bool) {
	pa, okA := parseSemver(a)
	pb, okB := parseSemver(b)
	if !okA || !okB {
		return 0, false
	}
	if c := cmp.Compare(pa.major, pb.major); c != 0 {
		return c, true
	}
	if c := cmp.Compare(pa.minor, pb.minor); c != 0 {
		return c, true
	}
	if c := cmp.Compare(pa.patch, pb.patch); c != 0 {
		return c, true
	}
	switch {
	case pa.pre == "" && pb.pre != "":
		return 1, true
	case pa.pre != "" && pb.pre == "":
		return -1, true
	default:
		return cmp.Compare(pa.pre, pb.pre), true
	}
}

func CheckUpdates(idx Index, installed []InstalledAgent, platform Platform, agentsDir string) []UpdateStatus {
	statuses := make([]UpdateStatus, 0, len(installed))
	for _, item := range installed {
		agent, ok := idx.Agent(item.ID)
		if !ok {
			continue
		}
		kind, _ := agent.Kind(platform)
		cur := InferInstalledVersion(item.ID, item.Version, item.Command, item.Args, agentsDir)
		statuses = append(statuses, UpdateStatus{
			ID:               agent.ID,
			Name:             agent.Name,
			InstalledVersion: cur,
			LatestVersion:    agent.Version,
			UpdateAvailable:  IsNewerVersion(agent.Version, cur),
			Kind:             kind,
		})
	}
	slices.SortFunc(statuses, func(a, b UpdateStatus) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return statuses
}

func (c Client) Upgrade(ctx context.Context, agent Agent, platform Platform, agentsDir string) (Launch, error) {
	return c.Install(ctx, agent, platform, agentsDir)
}
