package pi

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type sessionEntry struct {
	ParentID      string
	HasParent     bool
	IsUserMessage bool
	IsLabel       bool
	Timestamp     *time.Time
}

type sessionListing struct {
	Entries map[string]sessionEntry
	LeafID  string
}

type branchWalk struct {
	EntryCount   int
	UserEntryIDs []string
	ReachedStop  bool
}

func parseSessionListing(data any) *sessionListing {
	if data == nil {
		return nil
	}
	rawEntries, ok := recordField(data, "entries").([]any)
	if !ok {
		return nil
	}
	rawLeaf := recordField(data, "leafId")
	leafID := ""
	if rawLeaf != nil {
		s, ok := rawLeaf.(string)
		if !ok {
			return nil
		}
		leafID = s
	}
	entries := make(map[string]sessionEntry, len(rawEntries))
	for _, raw := range rawEntries {
		id, entry, ok := parseSessionEntry(raw)
		if !ok {
			return nil
		}
		if _, dup := entries[id]; dup {
			return nil
		}
		entries[id] = entry
	}
	return &sessionListing{Entries: entries, LeafID: leafID}
}

func parseSessionEntry(raw any) (string, sessionEntry, bool) {
	id := recordString(raw, "id")
	if id == "" {
		return "", sessionEntry{}, false
	}
	rawParent := recordField(raw, "parentId")
	parentID := ""
	hasParent := false
	if rawParent != nil {
		s, ok := rawParent.(string)
		if !ok {
			return "", sessionEntry{}, false
		}
		parentID = s
		hasParent = true
	}
	var ts *time.Time
	if rawTS := recordString(raw, "timestamp"); rawTS != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, rawTS); err == nil {
			t := parsed.UTC()
			ts = &t
		}
	}
	entryType := recordString(raw, "type")
	isUser := entryType == "message" && recordString(recordField(raw, "message"), "role") == "user"
	return id, sessionEntry{
		ParentID:      parentID,
		HasParent:     hasParent,
		IsUserMessage: isUser,
		IsLabel:       entryType == "label",
		Timestamp:     ts,
	}, true
}

func walkBranch(entries map[string]sessionEntry, leafID string, stopAt string) *branchWalk {
	visited := make(map[string]struct{})
	var userEntryIDs []string
	current := leafID
	for current != "" && current != stopAt {
		entry, ok := entries[current]
		if !ok {
			break
		}
		if _, seen := visited[current]; seen {
			return nil
		}
		visited[current] = struct{}{}
		if entry.IsUserMessage {
			userEntryIDs = append(userEntryIDs, current)
		}
		if !entry.HasParent {
			current = ""
		} else {
			current = entry.ParentID
		}
	}
	return &branchWalk{
		EntryCount:   len(visited),
		UserEntryIDs: userEntryIDs,
		ReachedStop:  current == stopAt,
	}
}

type forkBoundaryKind string

const (
	boundaryNothing    forkBoundaryKind = "nothing"
	boundaryEntry      forkBoundaryKind = "entry"
	boundaryUncaptured forkBoundaryKind = "uncaptured"
)

type forkBoundary struct {
	Kind    forkBoundaryKind
	EntryID string
	Turn    *domain.ProviderTurn
	Target  *domain.ProviderTurn
}

func resolveForkBoundary(target provider.RollbackTarget, turns []domain.ProviderTurn, sessionFile string) forkBoundary {
	var targetTurn *domain.ProviderTurn
	targetOrdinal := 0
	if target.Type == "provider_turn" && target.ProviderTurn != nil {
		t := *target.ProviderTurn
		targetTurn = &t
		targetOrdinal = t.Ordinal
	}

	candidates := make([]domain.ProviderTurn, 0, len(turns))
	for _, turn := range turns {
		if turn.Ordinal <= targetOrdinal {
			continue
		}
		if turn.NativeTurnRef == nil {
			continue
		}
		if sessionFile != "" && (turn.NativeThreadRef == nil || turn.NativeThreadRef.NativeID != sessionFile) {
			continue
		}
		candidates = append(candidates, turn)
	}
	if len(candidates) == 0 {
		return forkBoundary{Kind: boundaryNothing}
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Ordinal < candidates[j].Ordinal
	})
	first := candidates[0]
	if first.NativeTurnRef.Strength == domain.NativeRefStrong && first.NativeTurnRef.NativeID != "" {
		return forkBoundary{
			Kind:    boundaryEntry,
			EntryID: first.NativeTurnRef.NativeID,
			Turn:    &first,
			Target:  targetTurn,
		}
	}
	return forkBoundary{
		Kind:   boundaryUncaptured,
		Turn:   &first,
		Target: targetTurn,
	}
}

func findUncapturedForkEntry(listing *sessionListing, boundary forkBoundary, threadCreatedAt time.Time) string {
	if listing == nil || boundary.Turn == nil || boundary.Turn.StartedAt == nil {
		return ""
	}
	var from time.Time
	if boundary.Target == nil {
		from = threadCreatedAt
		if boundary.Turn.StartedAt.Before(from) {
			from = *boundary.Turn.StartedAt
		}
	} else if boundary.Target.CompletedAt != nil {
		from = *boundary.Target.CompletedAt
	} else {
		from = *boundary.Turn.StartedAt
	}

	var to *time.Time
	if boundary.Turn.CompletedAt != nil {
		t := *boundary.Turn.CompletedAt
		to = &t
	}

	stopAt := ""
	if boundary.Target != nil && boundary.Target.NativeTurnRef != nil && boundary.Target.NativeTurnRef.Strength == domain.NativeRefStrong {
		stopAt = boundary.Target.NativeTurnRef.NativeID
	}
	if stopAt != "" {
		if _, ok := listing.Entries[stopAt]; !ok {
			return ""
		}
	}
	walk := walkBranch(listing.Entries, listing.LeafID, stopAt)
	if walk == nil || !walk.ReachedStop {
		return ""
	}
	earliest := ""
	for _, id := range walk.UserEntryIDs {
		entry := listing.Entries[id]
		if entry.Timestamp == nil {
			return ""
		}
		if entry.Timestamp.Before(from) {
			continue
		}
		if to != nil && entry.Timestamp.After(*to) {
			continue
		}
		earliest = id
	}
	return earliest
}

func sessionHeaderMatchesCwd(sessionFile string, cwd string) bool {
	if sessionFile == "" || cwd == "" {
		return true
	}
	f, err := os.Open(sessionFile)
	if err != nil {
		return true
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	if !scanner.Scan() {
		return true
	}
	var header map[string]any
	if err := json.Unmarshal(scanner.Bytes(), &header); err != nil {
		return true
	}
	sessionCwd := recordString(header, "cwd")
	if sessionCwd == "" || sessionCwd == cwd {
		return true
	}
	realCwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		realCwd = cwd
	}
	return sessionCwd == realCwd
}

func resolvePathInCwd(cwd, p string) string {
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	if cwd == "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			return filepath.Clean(p)
		}
		return abs
	}
	return filepath.Clean(filepath.Join(cwd, p))
}
