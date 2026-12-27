package domain

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestNormalizeThreadTags(t *testing.T) {
	t.Parallel()

	got, err := NormalizeThreadTags([]string{"  auto  ", "ci", "auto", "\tprod\t"})
	if err != nil {
		t.Fatalf("NormalizeThreadTags unexpected error: %v", err)
	}
	want := []string{"auto", "ci", "prod"}
	if !slices.Equal(got, want) {
		t.Fatalf("NormalizeThreadTags = %v, want %v", got, want)
	}

	maxTag := strings.Repeat("a", MaxThreadTagLength)
	if gotMax, err := NormalizeThreadTags([]string{maxTag}); err != nil || !slices.Equal(gotMax, []string{maxTag}) {
		t.Fatalf("expected 64-char tag to succeed, got %v err=%v", gotMax, err)
	}

	cases := []struct {
		name string
		raw  []string
	}{
		{name: "empty", raw: []string{""}},
		{name: "whitespace only", raw: []string{"   \t  "}},
		{name: "newline inside", raw: []string{"auto\nci"}},
		{name: "carriage return", raw: []string{"auto\rci"}},
		{name: "trailing newline", raw: []string{"auto\n"}},
		{name: "over 64 chars", raw: []string{strings.Repeat("x", MaxThreadTagLength+1)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := NormalizeThreadTags(tc.raw); err == nil {
				t.Fatalf("expected error for %q, got nil", tc.raw)
			}
		})
	}
}

func TestLenientStoredThreadTagsDecoding(t *testing.T) {
	t.Parallel()

	tooLong := strings.Repeat("z", MaxThreadTagLength+5)
	payload := `{"id":"thr_1","title":"Legacy","tags":["  auto  ","",123,null,"bad\nline","` + tooLong + `","auto","ci"]}`
	var thread AppThread
	if err := json.Unmarshal([]byte(payload), &thread); err != nil {
		t.Fatalf("AppThread.UnmarshalJSON failed on malformed tags: %v", err)
	}
	if !slices.Equal(thread.Tags, []string{"auto", "ci"}) {
		t.Fatalf("AppThread.Tags = %v, want [auto ci]", thread.Tags)
	}

	var shell ThreadShell
	if err := json.Unmarshal([]byte(`{"id":"thr_2","title":"NonArray","tags":"not-an-array"}`), &shell); err != nil {
		t.Fatalf("ThreadShell.UnmarshalJSON failed on non-array tags: %v", err)
	}
	if len(shell.Tags) != 0 {
		t.Fatalf("ThreadShell.Tags = %v, want empty", shell.Tags)
	}

	built := BuildThreadShell(ThreadProjection{
		Thread: AppThread{
			ID:   "thr_3",
			Tags: []string{"  ops  ", "", "bad\nline", "ops"},
		},
	})
	if !slices.Equal(built.Tags, []string{"ops"}) {
		t.Fatalf("BuildThreadShell.Tags = %v, want [ops]", built.Tags)
	}
}

func TestHiddenThreadIDsInheritsParentLineage(t *testing.T) {
	t.Parallel()

	parentID := ThreadID("thr_parent")
	subagentID := ThreadID("thr_subagent")
	nestedSubagentID := ThreadID("thr_nested_sub")
	sideChatID := ThreadID("thr_sidechat")
	forkID := ThreadID("thr_fork")
	visibleID := ThreadID("thr_visible")
	cycleA := ThreadID("thr_cycle_a")
	cycleB := ThreadID("thr_cycle_b")

	subRel := ThreadRelationshipSubagent
	forkRel := ThreadRelationshipFork

	shells := []ThreadShell{
		{ID: parentID, Tags: []string{"auto"}, Lineage: ThreadLineage{RootThreadID: parentID}},
		{ID: subagentID, Lineage: ThreadLineage{ParentThreadID: &parentID, RelationshipToParent: &subRel, RootThreadID: parentID}},
		{ID: nestedSubagentID, Lineage: ThreadLineage{ParentThreadID: &subagentID, RelationshipToParent: &subRel, RootThreadID: parentID}},
		{ID: sideChatID, Lineage: ThreadLineage{ParentThreadID: &parentID, RelationshipToParent: &forkRel, RootThreadID: parentID, SideChat: true, SideChatContextThreadID: &parentID}},
		{ID: forkID, Lineage: ThreadLineage{ParentThreadID: &parentID, RelationshipToParent: &forkRel, RootThreadID: parentID}},
		{ID: visibleID, Tags: []string{"manual"}, Lineage: ThreadLineage{RootThreadID: visibleID}},
		{ID: cycleA, Lineage: ThreadLineage{ParentThreadID: &cycleB, RelationshipToParent: &subRel, RootThreadID: cycleB}},
		{ID: cycleB, Lineage: ThreadLineage{ParentThreadID: &cycleA, RelationshipToParent: &subRel, RootThreadID: cycleA}},
	}

	hidden := HiddenThreadIDs(shells, []string{"auto"})
	for _, wantHidden := range []ThreadID{parentID, subagentID, nestedSubagentID, sideChatID} {
		if _, ok := hidden[wantHidden]; !ok {
			t.Fatalf("expected %s to be hidden, got %v", wantHidden, hidden)
		}
	}
	for _, wantVisible := range []ThreadID{forkID, visibleID, cycleA, cycleB} {
		if _, ok := hidden[wantVisible]; ok {
			t.Fatalf("expected %s to remain visible, got %v", wantVisible, hidden)
		}
	}
}
