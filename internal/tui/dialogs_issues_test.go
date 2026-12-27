package tui

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
)

func TestOpenIssueByKeyOrURLSkipsPickerWhenUnambiguousAndPromptsWhenAmbiguous(t *testing.T) {
	t.Parallel()

	fb := newFakeBackend()
	fb.projects[0].IssueTrackers = []domain.IssueTracker{
		{Kind: domain.IssueTrackerLinear, Scope: "ENG", AdditionalScopes: []string{"SHARED"}},
		{Kind: domain.IssueTrackerJira, Scope: "WEB", AdditionalScopes: []string{"SHARED"}, Site: "https://team.atlassian.net", Email: "dev@team.test"},
	}
	fb.issueFn = func(req forge.IssueRequest) (forge.IssueResult, error) {
		return forge.IssueResult{
			Issue: &forge.IssueItem{
				Key:   req.Issue,
				URL:   "https://example.test/issues/1",
				Title: "Loaded issue",
				State: "Open",
			},
		}, nil
	}

	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	for _, ref := range []string{
		"ENG-42",
		"https://team.atlassian.net/browse/WEB-7",
		"https://linear.app/team/issue/ENG-42/fix-bug",
		"https://github.com/org/repo/issues/12",
	} {
		fb.issues = nil
		var cmd tea.Cmd
		m, cmd = m.openIssueByKeyOrURL(m.target(), ref)
		if cmd == nil {
			t.Fatalf("openIssueByKeyOrURL(%q) opened a picker instead of fetching directly; view:\n%s", ref, ansi.Strip(m.View().Content))
		}
		m = runCmd(t, m, cmd)
		if len(fb.issues) != 1 || fb.issues[0].Issue != ref || fb.issues[0].Tracker != "" || fb.issues[0].Scope != "" {
			t.Fatalf("openIssueByKeyOrURL(%q) sent %+v, want direct show with empty tracker/scope", ref, fb.issues)
		}
		m = m.closeDialogs()
	}

	for _, ambiguous := range []string{"SHARED-9", "UNKNOWN-3"} {
		fb.issues = nil
		var cmd tea.Cmd
		m, cmd = m.openIssueByKeyOrURL(m.target(), ambiguous)
		view := ansi.Strip(m.View().Content)
		if !strings.Contains(view, "Open issue — tracker") {
			t.Fatalf("expected tracker picker for %q, got:\n%s", ambiguous, view)
		}
		if strings.Contains(view, "All trackers") {
			t.Fatalf("tracker disambiguation picker should not offer All trackers, got:\n%s", view)
		}
		_ = cmd
		if len(fb.issues) != 0 {
			t.Fatalf("openIssueByKeyOrURL(%q) should not invoke backend before tracker selection, got %+v", ambiguous, fb.issues)
		}
		m = m.closeDialogs()
	}
}

func TestReadIssueGatesInternalNoteOnSupportsInternalNotes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		supports bool
	}{
		{name: "unsupported", supports: false},
		{name: "supported", supports: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fb := newFakeBackend()
			fb.issueFn = func(req forge.IssueRequest) (forge.IssueResult, error) {
				return forge.IssueResult{
					Issue: &forge.IssueItem{
						Key:                   "5",
						URL:                   "https://gitlab.example.test/team/app/-/issues/5",
						Title:                 "Check capability",
						State:                 "open",
						SupportsInternalNotes: tc.supports,
					},
				}, nil
			}
			m := bootModel(t, fb, 140, 40)
			defer m.Close()

			var cmd tea.Cmd
			m, cmd = m.readIssue(forge.IssueRequest{Target: m.target(), Action: "show", Issue: "5"})
			m = runCmd(t, m, cmd)

			view := ansi.Strip(m.View().Content)
			hasInternalNote := strings.Contains(view, "internal note")
			if hasInternalNote != tc.supports {
				t.Fatalf("SupportsInternalNotes=%v: menu contains internal note=%v\n%s", tc.supports, hasInternalNote, view)
			}
		})
	}
}

func TestEditIssueSendsOnlyChangedFieldsAndSkipsNoOp(t *testing.T) {
	t.Parallel()

	baseline := forge.IssueItem{
		Key:       "ENG-42",
		URL:       "https://linear.app/team/issue/ENG-42",
		Title:     "Original title",
		Body:      "Original body",
		State:     "Todo",
		Labels:    []string{"bug", "ui"},
		Assignees: []string{"alice"},
	}

	titleOnly := buildIssueUpdate(forge.IssueRequest{
		Action:    "edit",
		Title:     "Updated title",
		Body:      "Original body",
		Labels:    []string{"bug", "ui"},
		Assignees: []string{"alice"},
	}, &baseline)
	if titleOnly.Title == nil || *titleOnly.Title != "Updated title" {
		t.Fatalf("expected Title pointer to be set, got %+v", titleOnly)
	}
	if titleOnly.Body != nil || titleOnly.Labels != nil || titleOnly.Assignees != nil {
		t.Fatalf("expected unchanged Body/Labels/Assignees to be nil, got %+v", titleOnly)
	}

	clearedLabels := buildIssueUpdate(forge.IssueRequest{
		Action:    "edit",
		Title:     "Original title",
		Body:      "Original body",
		Labels:    nil,
		Assignees: []string{"alice"},
	}, &baseline)
	if clearedLabels.Labels == nil || len(*clearedLabels.Labels) != 0 {
		t.Fatalf("expected cleared Labels to be non-nil empty slice pointer, got %+v", clearedLabels.Labels)
	}
	if clearedLabels.Title != nil || clearedLabels.Body != nil || clearedLabels.Assignees != nil {
		t.Fatalf("expected only Labels set when clearing labels, got %+v", clearedLabels)
	}

	fb := newFakeBackend()
	fb.issueFn = func(req forge.IssueRequest) (forge.IssueResult, error) {
		return forge.IssueResult{Issue: &baseline}, nil
	}
	m := bootModel(t, fb, 140, 40)
	defer m.Close()

	req := forge.IssueRequest{
		Target:    m.target(),
		Action:    "edit",
		Issue:     baseline.URL,
		Title:     baseline.Title,
		Body:      baseline.Body,
		Labels:    slices.Clone(baseline.Labels),
		Assignees: slices.Clone(baseline.Assignees),
	}
	m, _ = m.editIssueWithBaseline(req, nil, &baseline)
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press(tea.KeyEnter))
	m = sendKey(t, m, press('s', tea.ModCtrl))

	if len(fb.issues) != 0 {
		t.Fatalf("no-op edit should not call Backend.Issue, got %+v", fb.issues)
	}
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "No changes to save") {
		t.Fatalf("expected no-op edit toast in view, got:\n%s", view)
	}
}
