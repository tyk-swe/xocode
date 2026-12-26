package tui

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/tui/dialog"
	"github.com/tyk-swe/xocode/internal/tui/ui"
)

func (m Model) handleInitCommand(sc SlashCommand) (Model, tea.Cmd) {
	force := false
	for _, arg := range sc.Args {
		switch strings.ToLower(strings.TrimSpace(arg)) {
		case "--force", "-f", "force":
			force = true
		default:
			return m, m.setToast(toastError, "Usage: /init [--force]")
		}
	}

	targetDir := m.initWorkspaceDir()
	if targetDir == "" {
		return m, m.setToast(toastError, "Could not determine workspace directory for /init")
	}

	res, err := config.ScaffoldProjectInstructions(targetDir, force)
	if errors.Is(err, config.ErrInstructionsExist) {
		targetPath := res.Path
		confirm := dialog.NewConfirm(
			m.palette,
			"Overwrite AGENTS.md?",
			fmt.Sprintf("%s already exists. Overwrite it with a newly generated starter template?", targetPath),
			dialog.Medium,
			[]dialog.ConfirmOption[intent]{
				{Label: "Keep existing", Intent: func(m Model) (Model, tea.Cmd) { return m, nil }},
				{Label: "Overwrite", Hint: "replace AGENTS.md", Destructive: true, Intent: func(m Model) (Model, tea.Cmd) {
					overwritten, overwriteErr := config.ScaffoldProjectInstructions(targetDir, true)
					if overwriteErr != nil {
						return m, m.setToast(toastError, formatError(overwriteErr))
					}
					return m, m.setToast(toastSuccess, "Overwrote "+overwritten.Path)
				}},
			},
		)
		return m.pushDialog(confirm), nil
	}
	if err != nil {
		return m, m.setToast(toastError, formatError(err))
	}

	action := "Created "
	if res.Overwritten {
		action = "Overwrote "
	}
	return m, m.setToast(toastSuccess, action+res.Path)
}

func (m Model) initWorkspaceDir() string {
	if dir := strings.TrimSpace(m.activeWorkspaceDir()); dir != "" {
		return dir
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return cwd
}

func (m Model) openRules() (Model, tea.Cmd) {
	workspaceRoot := ""
	if p := m.findProject(m.activeProjectID()); p != nil {
		workspaceRoot = p.WorkspaceRoot
	}
	cwd := m.activeWorkspaceDir()
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	driver := domain.ProviderDriverKind("")
	if p := m.activeProvider(); p != nil {
		driver = p.Driver
	}

	resolved, err := config.ResolveInstructions(config.ResolveInstructionsInput{
		WorkspaceRoot:      workspaceRoot,
		Cwd:                cwd,
		GlobalInstructions: m.defaultConfig.CustomInstructions,
		Driver:             driver,
	})

	return m.openTextWithDomains("Instructions", dialog.Large, domainProviders|domainThreadProj|domainTheme, func(m Model, width int) []string {
		return renderRulesBody(m, width, resolved, err)
	}), nil
}

func renderRulesBody(m Model, width int, resolved config.ResolvedInstructions, resolveErr error) []string {
	driver := domain.ProviderDriverKind("")
	providerLabel := "default"
	if p := m.activeProvider(); p != nil {
		driver = p.Driver
		providerLabel = cmp.Or(p.DisplayName, string(p.InstanceID))
	}

	rendered := resolved.ToProviderBundle().RenderDetailsForDriver(driver)
	truncated := rendered.Truncated || resolved.GlobCapped

	summaryRows := []statusRow{
		{"Workspace", cmp.Or(resolved.WorkspaceRoot, "-")},
		{"Directory", cmp.Or(resolved.Cwd, "-")},
		{"Provider", providerLabel},
		{"Budget", fmt.Sprintf("%d / %d bytes", rendered.IncludedBytes, rendered.MaxBytes)},
	}
	if truncated {
		detail := fmt.Sprintf("Truncated (%d bytes total exceeds %d-byte limit)", rendered.TotalBytes, rendered.MaxBytes)
		if rendered.TotalBytes <= rendered.MaxBytes {
			detail = "Truncated (source file or glob match limit exceeded)"
		}
		summaryRows = append(summaryRows, statusRow{"Truncation", detail})
	}
	if len(resolved.Warnings) > 0 {
		summaryRows = append(summaryRows, statusRow{"Warnings", fmt.Sprintf("%d", len(resolved.Warnings))})
	}
	if resolveErr != nil {
		summaryRows = append(summaryRows, statusRow{"Error", formatError(resolveErr)})
	}

	lines := renderStatusSections(m, width, []statusSection{{title: "Active Instructions", rows: summaryRows}})
	heading := ui.Fg(m.palette.Muted).Bold(true)
	muted := ui.Fg(m.palette.Muted)
	text := ui.Fg(m.palette.Text)

	if len(resolved.Warnings) > 0 {
		warningStyle := ui.Fg(m.palette.Warning)
		lines = append(lines, "", heading.Render(fmt.Sprintf("Warnings (%d)", len(resolved.Warnings))))
		for i, warn := range resolved.Warnings {
			entry := fmt.Sprintf("%d. %s", i+1, warn.Message)
			for part := range strings.SplitSeq(ansi.Wrap(oneLine(entry), max(width, 1), ""), "\n") {
				lines = append(lines, warningStyle.Render(part))
			}
		}
	}

	lines = append(lines, "", heading.Render(fmt.Sprintf("Instruction Sources (%d)", len(resolved.Sources))))
	if len(resolved.Sources) == 0 {
		lines = append(lines, muted.Render("No active instruction sources. Run /init to scaffold AGENTS.md or set custom_instructions in config.toml."))
		return lines
	}

	for i, src := range resolved.Sources {
		delivery := "injected"
		if driver != "" && (provider.InstructionSource{Kind: provider.InstructionKind(src.Kind)}).IsNativeForDriver(driver) {
			delivery = "native"
		}
		sourceName := src.Label
		if sourceName == "" && src.Path != "" {
			sourceName = filepath.Base(src.Path)
		}
		entry := fmt.Sprintf("%d. [%s] %s (%d bytes, %s)", i+1, src.Tier, sourceName, src.Bytes, delivery)
		for part := range strings.SplitSeq(ansi.Wrap(oneLine(entry), max(width, 1), ""), "\n") {
			lines = append(lines, text.Render(part))
		}
	}
	return lines
}
