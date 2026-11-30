package muse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	StrictProviderID          = "meta"
	minSupportedMajor         = 1
	minSupportedMinor         = 4
	minSupportedPatch         = 2
	versionProbeTimeout       = 10 * time.Second
	catalogStartupTimeout     = 8 * time.Second
	catalogRequestExtraBudget = 4 * time.Second
	fallbackDefaultEffort     = "high"
)

var (
	reasoningEffortLabels = map[string]string{
		"none":    "None",
		"minimal": "Minimal",
		"low":     "Low",
		"medium":  "Medium",
		"high":    "High",
		"xhigh":   "Extra High",
		"max":     "Max",
		"ultra":   "Ultra",
	}
	fallbackEfforts      = []string{"low", "medium", "high", "xhigh", "max"}
	museVersionPattern   = regexp.MustCompile(`\b(\d+)\.(\d+)\.(\d+)-R\d+(?:\.\d+)?\b`)
	genericSemverPattern = regexp.MustCompile(`\b(\d+)\.(\d+)\.(\d+)(?:-[0-9A-Za-z.-]+)?\b`)
)

type ModelCatalogEntry struct {
	ModelID                 string                 `json:"modelId"`
	DisplayLabel            string                 `json:"displayLabel"`
	ProviderID              string                 `json:"providerId"`
	IsDefault               bool                   `json:"isDefault"`
	Variants                json.RawMessage        `json:"variants,omitempty"`
	DefaultReasoningEffort  string                 `json:"defaultReasoningEffort,omitempty"`
	ReasoningEffortVariants []ReasoningEffortEntry `json:"reasoningEffortVariants,omitempty"`
}

type ReasoningEffortEntry struct {
	Tier        string `json:"tier"`
	Description string `json:"description,omitempty"`
}

type ModelListResponse struct {
	ProviderID string              `json:"providerId"`
	Models     []ModelCatalogEntry `json:"models"`
}

func ParseVersion(output string) (string, bool) {
	if match := museVersionPattern.FindString(output); match != "" {
		return match, true
	}
	if match := genericSemverPattern.FindString(output); match != "" {
		return match, true
	}
	return "", false
}

func IsVersionSupported(version string) bool {
	match := genericSemverPattern.FindStringSubmatch(version)
	if len(match) < 4 {
		return false
	}
	major, err1 := strconv.Atoi(match[1])
	minor, err2 := strconv.Atoi(match[2])
	patch, err3 := strconv.Atoi(match[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	if major != minSupportedMajor {
		return major > minSupportedMajor
	}
	if minor != minSupportedMinor {
		return minor > minSupportedMinor
	}
	return patch >= minSupportedPatch
}

func ModelOptions(entry *ModelCatalogEntry) []provider.ModelOptionDescriptor {
	var rawEfforts []string
	reported := false
	if entry != nil && len(entry.Variants) > 0 {
		var str string
		if err := json.Unmarshal(entry.Variants, &str); err == nil && str == "unknown" {
			reported = false
		} else {
			var arr []string
			if err := json.Unmarshal(entry.Variants, &arr); err == nil {
				reported = true
				rawEfforts = arr
			}
		}
	}
	if !reported {
		rawEfforts = fallbackEfforts
	}
	efforts := make([]string, 0, len(rawEfforts))
	for _, tier := range rawEfforts {
		if _, ok := reasoningEffortLabels[tier]; ok {
			efforts = append(efforts, tier)
		}
	}
	if len(efforts) == 0 {
		return nil
	}
	preferredDefault := fallbackDefaultEffort
	if reported && entry != nil {
		preferredDefault = entry.DefaultReasoningEffort
	}
	defaultVal := efforts[0]
	for _, tier := range efforts {
		if tier == preferredDefault {
			defaultVal = tier
			break
		}
	}
	descByTier := make(map[string]string)
	if entry != nil {
		for _, v := range entry.ReasoningEffortVariants {
			if v.Description != "" {
				descByTier[v.Tier] = v.Description
			}
		}
	}
	choices := make([]provider.ModelOptionChoice, 0, len(efforts))
	for _, id := range efforts {
		choices = append(choices, provider.ModelOptionChoice{
			ID:          id,
			Label:       reasoningEffortLabels[id],
			Description: descByTier[id],
			IsDefault:   id == defaultVal,
		})
	}
	return []provider.ModelOptionDescriptor{
		{
			ID:      "reasoningEffort",
			Label:   "Reasoning",
			Kind:    provider.ModelOptionSelect,
			Role:    "reasoning",
			Choices: choices,
		},
	}
}

func ResolveReasoningEffort(options []provider.ModelOptionDescriptor, selected string) string {
	for _, desc := range options {
		if desc.ID != "reasoningEffort" || desc.Kind != provider.ModelOptionSelect {
			continue
		}
		if selected != "" {
			for _, c := range desc.Choices {
				if c.ID == selected {
					return c.ID
				}
			}
		}
		for _, c := range desc.Choices {
			if c.IsDefault {
				return c.ID
			}
		}
		if len(desc.Choices) > 0 {
			return desc.Choices[0].ID
		}
	}
	return selected
}

func ProbeVersion(ctx context.Context, binary string, env []string) (string, string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, versionProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, binary, "--version")
	if len(env) > 0 {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	combined := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
	ver, _ := ParseVersion(combined)
	if err != nil {
		if strings.Contains(stderr.String(), "installed binary is missing") {
			return ver, "Muse Code has not finished installing. Run `muse --version` on this T3 server host, then refresh its status.", err
		}
		return ver, "Muse Code CLI is installed but failed to run.", err
	}
	return ver, "", nil
}

func DiscoverModelsViaMSP(ctx context.Context, binary string, extraArgs []string, env []string, cwd string, startupTimeout time.Duration) ([]provider.ModelInfo, error) {
	if startupTimeout <= 0 {
		startupTimeout = catalogStartupTimeout
	}
	totalCtx, cancel := context.WithTimeout(ctx, startupTimeout+catalogRequestExtraBudget)
	defer cancel()

	client, err := StartMSPClient(totalCtx, MSPClientOptions{
		Binary:         binary,
		ExtraArgs:      extraArgs,
		Cwd:            cwd,
		Env:            env,
		ReadOnly:       true,
		StartupTimeout: startupTimeout,
	})
	if err != nil {
		return nil, err
	}
	defer client.Close()

	go func() {
		for range client.Notifications() {
		}
	}()

	raw, err := client.Request(totalCtx, "model/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var resp ModelListResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode muse model/list: %w", err)
	}
	if resp.ProviderID != StrictProviderID {
		return nil, errors.New("Muse returned a catalog for another provider.")
	}

	seen := make(map[string]struct{}, len(resp.Models))
	models := make([]provider.ModelInfo, 0, len(resp.Models))
	for i := range resp.Models {
		entry := resp.Models[i]
		if entry.ProviderID != StrictProviderID || strings.TrimSpace(entry.ModelID) == "" {
			continue
		}
		if _, dup := seen[entry.ModelID]; dup {
			continue
		}
		seen[entry.ModelID] = struct{}{}
		label := strings.TrimSpace(entry.DisplayLabel)
		if label == "" {
			label = entry.ModelID
		}
		if label == entry.ModelID && strings.HasPrefix(label, "muse-") {
			label = titleCaseSlug(label)
		}
		opts := ModelOptions(&entry)
		models = append(models, provider.ModelInfo{
			ID:                entry.ModelID,
			DisplayName:       label,
			IsDefault:         entry.IsDefault,
			SupportsReasoning: len(opts) > 0,
			Options:           opts,
		})
	}
	return models, nil
}

func titleCaseSlug(slug string) string {
	parts := strings.Split(slug, "-")
	for i, part := range parts {
		if part == "" {
			continue
		}
		runes := []rune(part)
		runes[0] = unicode.ToUpper(runes[0])
		parts[i] = string(runes)
	}
	return strings.Join(parts, " ")
}
