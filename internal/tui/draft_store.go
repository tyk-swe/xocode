package tui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/tui/composer"
	"github.com/tyk-swe/xocode/internal/tui/dock"
)

const (
	draftFileVersion      = 1
	draftSaveDebounce     = 400 * time.Millisecond
	staleQueuedEditNotice = "Queued message is no longer queued · kept draft in composer"

	newThreadDraftKey domain.ThreadID = ""
)

var errDraftCorrupt = errors.New("corrupt drafts file")

type persistedDraftFile struct {
	Version   int                        `json:"version"`
	Threads   map[string]json.RawMessage `json:"threads,omitempty"`
	Questions map[string]json.RawMessage `json:"questions,omitempty"`
	NewThread json.RawMessage            `json:"new_thread,omitempty"`
}

type persistedThreadDraft struct {
	Draft                composer.DraftSnapshot `json:"draft"`
	FreshContext         bool                   `json:"fresh_context,omitempty"`
	EditingQueuedRunID   domain.RunID           `json:"editing_queued_run_id,omitempty"`
	EditingAttachmentIDs []string               `json:"editing_attachment_ids,omitempty"`
}

type persistedNewThreadDraft struct {
	Draft       composer.DraftSnapshot `json:"draft"`
	ProjectID   domain.ProjectID       `json:"project_id,omitempty"`
	Scratch     bool                   `json:"scratch,omitempty"`
	Title       string                 `json:"title,omitempty"`
	UseWorktree bool                   `json:"use_worktree,omitempty"`
	Branch      string                 `json:"branch,omitempty"`
	BaseRef     string                 `json:"base_ref,omitempty"`
}

type newThreadDraftMeta struct {
	projectID   domain.ProjectID
	scratch     bool
	title       string
	useWorktree bool
	branch      string
	baseRef     string
}

type newThreadDraft struct {
	draft composer.Draft
	meta  newThreadDraftMeta
}

type draftSnapshotState struct {
	threads   map[domain.ThreadID]restore
	questions map[domain.RuntimeRequestID]dock.QuestionSnapshot
	newThread *newThreadDraft
}

type draftLoadResult struct {
	threads     map[domain.ThreadID]restore
	questions   map[domain.RuntimeRequestID]dock.QuestionSnapshot
	newThread   *newThreadDraft
	dropped     []string
	quarantined string
	err         error
}

type draftsLoadedMsg struct {
	threads     map[domain.ThreadID]restore
	questions   map[domain.RuntimeRequestID]dock.QuestionSnapshot
	newThread   *newThreadDraft
	dropped     []string
	quarantined string
	err         error
}

type draftSaveTickMsg struct {
	seq uint64
}

type draftDirtySet struct {
	threads   map[domain.ThreadID]uint64
	questions map[domain.RuntimeRequestID]uint64
	all       bool
}

func (d draftDirtySet) empty() bool {
	return !d.all && len(d.threads) == 0 && len(d.questions) == 0
}

func (d draftDirtySet) hasThread(id domain.ThreadID) bool {
	if d.all {
		return true
	}
	_, ok := d.threads[id]
	return ok
}

func (d draftDirtySet) hasNewThread() bool {
	return d.hasThread(newThreadDraftKey)
}

func (d draftDirtySet) hasQuestion(id domain.RuntimeRequestID) bool {
	if d.all {
		return true
	}
	_, ok := d.questions[id]
	return ok
}

type draftsSavedMsg struct {
	threads     map[domain.ThreadID]uint64
	questions   map[domain.RuntimeRequestID]uint64
	quarantined string
	err         error
}

type localDrafts struct {
	threads              map[string]json.RawMessage
	questions            map[string]json.RawMessage
	newThread            json.RawMessage
	threadAttachments    map[string][]string
	questionAttachments  map[string][]string
	newThreadAttachments []string
	attachments          map[string]struct{}
}

type draftStore struct {
	mu             sync.Mutex
	path           string
	attachmentsDir string
	previous       localDrafts
	quarantined    string
	promoted       map[string]string
	pinned         map[string]int
}

func newDraftStore(path string) *draftStore {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	return &draftStore{
		path:           path,
		attachmentsDir: config.DraftAttachmentsDir(filepath.Dir(path)),
		promoted:       make(map[string]string),
		pinned:         make(map[string]int),
	}
}

func defaultDraftsPath() string {
	homeDir, err := config.ResolveHomeDir()
	if err != nil || strings.TrimSpace(homeDir) == "" {
		return ""
	}
	return config.DraftsPath(homeDir)
}

func readDraftFile(path string) (persistedDraftFile, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return persistedDraftFile{}, nil
	}
	if err != nil {
		return persistedDraftFile{}, err
	}
	var file persistedDraftFile
	if err := json.Unmarshal(data, &file); err != nil {
		return persistedDraftFile{}, fmt.Errorf("%w: %w", errDraftCorrupt, err)
	}
	return file, nil
}

func quarantineDraftFile(path string) (string, error) {
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	base := fmt.Sprintf("%s.%s", path, stamp)
	target := base + ".corrupt"
	for i := 1; ; i++ {
		if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
			break
		}
		target = fmt.Sprintf("%s-%d.corrupt", base, i)
	}
	if err := os.Rename(path, target); err != nil {
		return "", err
	}
	return target, nil
}

func (s *draftStore) Load() draftLoadResult {
	s.mu.Lock()
	defer s.mu.Unlock()

	file, err := readDraftFile(s.path)
	if errors.Is(err, errDraftCorrupt) {
		var quarantined string
		lockErr := config.WithLock(filepath.Dir(s.path), func(string) error {
			retryFile, retryErr := readDraftFile(s.path)
			if !errors.Is(retryErr, errDraftCorrupt) {
				file = retryFile
				return retryErr
			}
			backupPath, qErr := quarantineDraftFile(s.path)
			if errors.Is(qErr, os.ErrNotExist) {
				file = persistedDraftFile{}
				return nil
			}
			if qErr != nil {
				return qErr
			}
			quarantined = backupPath
			file = persistedDraftFile{}
			return nil
		})
		if lockErr != nil {
			return draftLoadResult{err: lockErr}
		}
		if quarantined != "" {
			s.previous = localDrafts{
				threads:     make(map[string]json.RawMessage),
				questions:   make(map[string]json.RawMessage),
				attachments: make(map[string]struct{}),
			}
			return draftLoadResult{quarantined: quarantined}
		}
	} else if err != nil {
		return draftLoadResult{err: err}
	}
	threads := make(map[domain.ThreadID]restore, len(file.Threads))
	questions := make(map[domain.RuntimeRequestID]dock.QuestionSnapshot, len(file.Questions))
	var dropped []string

	for id, raw := range file.Threads {
		r, ok := decodeThreadDraftEntry(raw)
		if !ok {
			continue
		}
		cleanDraft, skipped := r.draft.WithoutUnreadableFiles()
		dropped = append(dropped, skipped...)
		r.draft = cleanDraft
		if r.draft.Empty() && !r.freshContext && r.editingRun == "" {
			continue
		}
		threads[domain.ThreadID(id)] = r
	}

	for id, raw := range file.Questions {
		snap, ok := decodeQuestionDraftEntry(id, raw)
		if !ok {
			continue
		}
		cleanSnap, skipped := snap.WithoutUnreadableFiles()
		dropped = append(dropped, skipped...)
		questions[domain.RuntimeRequestID(id)] = cleanSnap
	}

	var newThread *newThreadDraft
	if nt, ok := decodeNewThreadDraftEntry(file.NewThread); ok {
		cleanDraft, skipped := nt.draft.WithoutUnreadableFiles()
		dropped = append(dropped, skipped...)
		nt.draft = cleanDraft
		if !nt.draft.Empty() {
			newThread = &nt
		}
	}

	previous, err := s.encodeLocked(draftSnapshotState{threads: threads, questions: questions, newThread: newThread}, draftDirtySet{all: true}, nil)
	if err != nil {
		return draftLoadResult{err: err}
	}
	s.previous = previous
	return draftLoadResult{
		threads:   threads,
		questions: questions,
		newThread: newThread,
		dropped:   dropped,
	}
}

func decodeThreadDraftEntry(raw json.RawMessage) (restore, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return restore{}, false
	}
	var rec persistedThreadDraft
	if err := json.Unmarshal(trimmed, &rec); err != nil {
		return restore{}, false
	}
	draft, err := composer.FromSnapshot(rec.Draft)
	if err != nil {
		return restore{}, false
	}
	draft = draft.WithoutRedacted()
	if draft.Empty() && !rec.FreshContext && rec.EditingQueuedRunID == "" {
		return restore{}, false
	}
	return restore{
		draft:                draft,
		freshContext:         rec.FreshContext,
		editingRun:           rec.EditingQueuedRunID,
		editingAttachmentIDs: slices.Clone(rec.EditingAttachmentIDs),
	}, true
}

func decodeQuestionDraftEntry(id string, raw json.RawMessage) (dock.QuestionSnapshot, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return dock.QuestionSnapshot{}, false
	}
	var snap dock.QuestionSnapshot
	if err := json.Unmarshal(trimmed, &snap); err != nil {
		return dock.QuestionSnapshot{}, false
	}
	if err := snap.Validate(); err != nil {
		return dock.QuestionSnapshot{}, false
	}
	if string(snap.RequestID) != id {
		return dock.QuestionSnapshot{}, false
	}
	return snap, true
}

func decodeNewThreadDraftEntry(raw json.RawMessage) (newThreadDraft, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return newThreadDraft{}, false
	}
	var rec persistedNewThreadDraft
	if err := json.Unmarshal(trimmed, &rec); err != nil {
		return newThreadDraft{}, false
	}
	draft, err := composer.FromSnapshot(rec.Draft)
	if err != nil {
		return newThreadDraft{}, false
	}
	draft = draft.WithoutRedacted()
	if draft.Empty() {
		return newThreadDraft{}, false
	}
	return newThreadDraft{
		draft: draft,
		meta: newThreadDraftMeta{
			projectID:   rec.ProjectID,
			scratch:     rec.Scratch,
			title:       rec.Title,
			useWorktree: rec.UseWorktree,
			branch:      rec.Branch,
			baseRef:     rec.BaseRef,
		},
	}, true
}

func (s *draftStore) encodeLocked(state draftSnapshotState, dirty draftDirtySet, clipboard *clipboardStore) (localDrafts, error) {
	file := localDrafts{
		attachments:         make(map[string]struct{}),
		threads:             make(map[string]json.RawMessage, len(s.previous.threads)+len(state.threads)),
		questions:           make(map[string]json.RawMessage, len(s.previous.questions)+len(state.questions)),
		threadAttachments:   make(map[string][]string, len(s.previous.threadAttachments)),
		questionAttachments: make(map[string][]string, len(s.previous.questionAttachments)),
	}
	addAttachmentRefs := func(dst map[string][]string, id string, names []string) {
		if len(names) == 0 {
			return
		}
		dst[id] = names
		for _, name := range names {
			file.attachments[name] = struct{}{}
		}
	}
	if !dirty.all {
		for id, raw := range s.previous.threads {
			if dirty.hasThread(domain.ThreadID(id)) {
				continue
			}
			file.threads[id] = raw
			addAttachmentRefs(file.threadAttachments, id, s.previous.threadAttachments[id])
		}
		for id, raw := range s.previous.questions {
			if dirty.hasQuestion(domain.RuntimeRequestID(id)) {
				continue
			}
			file.questions[id] = raw
			addAttachmentRefs(file.questionAttachments, id, s.previous.questionAttachments[id])
		}
		if !dirty.hasNewThread() {
			file.newThread = s.previous.newThread
			file.newThreadAttachments = s.previous.newThreadAttachments
			for _, name := range file.newThreadAttachments {
				file.attachments[name] = struct{}{}
			}
		}
	}

	var refs []string
	promote := func(path string) string {
		promoted := s.promoteAttachmentLocked(path, clipboard)
		if name, ok := s.attachmentName(promoted); ok {
			refs = append(refs, name)
			file.attachments[name] = struct{}{}
		}
		return promoted
	}

	encodeThread := func(threadID domain.ThreadID, r restore) error {
		clean := r.draft.WithoutRedacted()
		if threadID == "" || (clean.Empty() && !r.freshContext && r.editingRun == "") {
			return nil
		}
		refs = nil
		encoded, err := json.Marshal(persistedThreadDraft{
			Draft:                clean.RemapFiles(promote).Snapshot(),
			FreshContext:         r.freshContext,
			EditingQueuedRunID:   r.editingRun,
			EditingAttachmentIDs: r.editingAttachmentIDs,
		})
		if err != nil {
			return err
		}
		id := string(threadID)
		file.threads[id] = encoded
		if len(refs) > 0 {
			file.threadAttachments[id] = refs
		}
		return nil
	}

	encodeQuestion := func(reqID domain.RuntimeRequestID, snap dock.QuestionSnapshot) error {
		if reqID == "" {
			return nil
		}
		refs = nil
		encoded, err := json.Marshal(snap.RemapAttachments(promote))
		if err != nil {
			return err
		}
		id := string(reqID)
		file.questions[id] = encoded
		if len(refs) > 0 {
			file.questionAttachments[id] = refs
		}
		return nil
	}

	if dirty.all {
		for threadID, r := range state.threads {
			if err := encodeThread(threadID, r); err != nil {
				return localDrafts{}, err
			}
		}
		for reqID, snap := range state.questions {
			if err := encodeQuestion(reqID, snap); err != nil {
				return localDrafts{}, err
			}
		}
	} else {
		for threadID := range dirty.threads {
			r, exists := state.threads[threadID]
			if !exists {
				continue
			}
			if err := encodeThread(threadID, r); err != nil {
				return localDrafts{}, err
			}
		}
		for reqID := range dirty.questions {
			snap, exists := state.questions[reqID]
			if !exists {
				continue
			}
			if err := encodeQuestion(reqID, snap); err != nil {
				return localDrafts{}, err
			}
		}
	}
	if state.newThread != nil {
		clean := state.newThread.draft.WithoutRedacted()
		if !clean.Empty() {
			refs = nil
			encoded, err := json.Marshal(persistedNewThreadDraft{
				Draft:       clean.RemapFiles(promote).Snapshot(),
				ProjectID:   state.newThread.meta.projectID,
				Scratch:     state.newThread.meta.scratch,
				Title:       state.newThread.meta.title,
				UseWorktree: state.newThread.meta.useWorktree,
				Branch:      state.newThread.meta.branch,
				BaseRef:     state.newThread.meta.baseRef,
			})
			if err != nil {
				return localDrafts{}, err
			}
			file.newThread = encoded
			file.newThreadAttachments = refs
		}
	}
	return file, nil
}

func mergeSingleDraft(disk, previous, local json.RawMessage) json.RawMessage {
	if bytes.Equal(previous, local) {
		return disk
	}
	return local
}

func mergeDraftEntries(disk, previous, local map[string]json.RawMessage) map[string]json.RawMessage {
	merged := make(map[string]json.RawMessage, len(disk))
	maps.Copy(merged, disk)
	for id := range previous {
		if _, kept := local[id]; !kept {
			delete(merged, id)
		}
	}
	for id, raw := range local {
		if !bytes.Equal(previous[id], raw) {
			merged[id] = raw
		}
	}
	return merged
}

func (s *draftStore) Save(state draftSnapshotState, dirty draftDirtySet, clipboard *clipboardStore) (string, error) {
	if dirty.empty() {
		return "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var quarantined string
	err := config.WithLock(filepath.Dir(s.path), func(home string) error {
		local, err := s.encodeLocked(state, dirty, clipboard)
		if err != nil {
			return err
		}
		equal := func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }
		if s.quarantined == "" && maps.EqualFunc(s.previous.threads, local.threads, equal) &&
			maps.EqualFunc(s.previous.questions, local.questions, equal) &&
			bytes.Equal(s.previous.newThread, local.newThread) {
			return nil
		}
		candidates := s.previous.attachments
		disk, err := readDraftFile(s.path)
		if errors.Is(err, errDraftCorrupt) {
			backupPath, qErr := quarantineDraftFile(s.path)
			if qErr != nil && !errors.Is(qErr, os.ErrNotExist) {
				return qErr
			}
			s.quarantined = backupPath
			disk = persistedDraftFile{}
		} else if err != nil {
			return err
		}
		base := s.previous
		if s.quarantined != "" {
			base = localDrafts{}
		}
		merged := persistedDraftFile{
			Version:   draftFileVersion,
			Threads:   mergeDraftEntries(disk.Threads, base.threads, local.threads),
			Questions: mergeDraftEntries(disk.Questions, base.questions, local.questions),
			NewThread: mergeSingleDraft(disk.NewThread, base.newThread, local.newThread),
		}
		payload, err := s.writeLocked(merged, filepath.Join(home, config.RunDirName))
		if err != nil {
			return err
		}
		quarantined, s.quarantined = s.quarantined, ""
		s.previous = local
		s.gcAttachmentsLocked(candidates, payload)
		return nil
	})
	return quarantined, err
}

func (s *draftStore) writeLocked(file persistedDraftFile, tempDir string) ([]byte, error) {
	if len(file.Threads) == 0 && len(file.Questions) == 0 && len(bytes.TrimSpace(file.NewThread)) == 0 {
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return []byte{}, nil
	}
	payload, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')
	if err := writeFileAtomically(s.path, payload, tempDir); err != nil {
		return nil, err
	}
	return payload, nil
}

func (s *draftStore) Pin(paths []string) {
	if s == nil || len(paths) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, path := range paths {
		if mapped, ok := s.promoted[path]; ok {
			path = mapped
		}
		if name, ok := s.attachmentName(path); ok {
			s.pinned[name]++
		}
	}
}

func (s *draftStore) Unpin(paths []string) {
	if s == nil || len(paths) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	released := make(map[string]struct{})
	for _, path := range paths {
		if mapped, ok := s.promoted[path]; ok {
			path = mapped
		}
		if name, ok := s.attachmentName(path); ok {
			if count := s.pinned[name]; count <= 1 {
				delete(s.pinned, name)
				released[name] = struct{}{}
			} else {
				s.pinned[name] = count - 1
			}
		}
	}
	if len(released) == 0 {
		return
	}
	_ = config.WithLock(filepath.Dir(s.path), func(string) error {
		s.gcAttachmentsLocked(released, nil)
		return nil
	})
}

func (s *draftStore) promoteAttachmentLocked(src string, clipboard *clipboardStore) string {
	if src == "" {
		return src
	}
	if dst, ok := s.promoted[src]; ok {
		if isRegularReadableFile(dst) {
			return dst
		}
		delete(s.promoted, src)
	}
	if clipboard == nil || !clipboard.ownsPath(src) {
		return src
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return src
	}
	ext := strings.ToLower(filepath.Ext(src))
	if ext == "" {
		ext = ".bin"
	}
	sum := sha256.Sum256(data)
	dst := filepath.Join(s.attachmentsDir, hex.EncodeToString(sum[:])+ext)
	if !isRegularReadableFile(dst) {
		if err := os.MkdirAll(s.attachmentsDir, 0o700); err != nil {
			return src
		}
		_ = os.Chmod(s.attachmentsDir, 0o700)
		if err := writeFileAtomically(dst, data, s.attachmentsDir); err != nil {
			return src
		}
	}
	s.promoted[src] = dst
	return dst
}

func (s *draftStore) attachmentName(path string) (string, bool) {
	if s == nil || path == "" || s.attachmentsDir == "" {
		return "", false
	}
	rel, err := filepath.Rel(s.attachmentsDir, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	if strings.ContainsRune(rel, filepath.Separator) {
		return "", false
	}
	return rel, true
}

func (s *draftStore) gcAttachmentsLocked(candidates map[string]struct{}, payload []byte) {
	if len(candidates) == 0 {
		return
	}
	data := payload
	if data == nil {
		var err error
		data, err = os.ReadFile(s.path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return
		}
	}
	for name := range candidates {
		if _, kept := s.previous.attachments[name]; kept || s.pinned[name] > 0 || bytes.Contains(data, []byte(name)) {
			continue
		}
		full := filepath.Join(s.attachmentsDir, name)
		_ = os.Remove(full)
		for src, dst := range s.promoted {
			if dst == full {
				delete(s.promoted, src)
			}
		}
	}
}

func writeFileAtomically(path string, data []byte, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func isRegularReadableFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	return err == nil && info.Mode().IsRegular()
}

func isDraftLifecycleMsg(msg tea.Msg) bool {
	switch msg.(type) {
	case draftsLoadedMsg, draftsSavedMsg, draftSaveTickMsg:
		return true
	default:
		return false
	}
}

func (m Model) markThreadDraftDirty(id domain.ThreadID) Model {
	if id == newThreadDraftKey {
		return m
	}
	return m.markThreadKeyDirty(id)
}

func (m Model) markNewThreadDraftDirty() Model {
	return m.markThreadKeyDirty(newThreadDraftKey)
}

func (m Model) markThreadKeyDirty(id domain.ThreadID) Model {
	m.draftDirtySeq++
	next := make(map[domain.ThreadID]uint64, len(m.dirtyThreadDrafts)+1)
	maps.Copy(next, m.dirtyThreadDrafts)
	next[id] = m.draftDirtySeq
	m.dirtyThreadDrafts = next
	return m
}

func (m Model) markQuestionDraftDirty(id domain.RuntimeRequestID) Model {
	if id == "" {
		return m
	}
	m.draftDirtySeq++
	next := make(map[domain.RuntimeRequestID]uint64, len(m.dirtyQuestionDrafts)+1)
	maps.Copy(next, m.dirtyQuestionDrafts)
	next[id] = m.draftDirtySeq
	m.dirtyQuestionDrafts = next
	return m
}

func (m Model) clearSavedDirtyDrafts(msg draftsSavedMsg) Model {
	if len(msg.threads) > 0 && len(m.dirtyThreadDrafts) > 0 {
		next := make(map[domain.ThreadID]uint64, len(m.dirtyThreadDrafts))
		for id, seq := range m.dirtyThreadDrafts {
			if savedSeq, ok := msg.threads[id]; !ok || savedSeq != seq {
				next[id] = seq
			}
		}
		if len(next) == 0 {
			m.dirtyThreadDrafts = nil
		} else {
			m.dirtyThreadDrafts = next
		}
	}
	if len(msg.questions) > 0 && len(m.dirtyQuestionDrafts) > 0 {
		next := make(map[domain.RuntimeRequestID]uint64, len(m.dirtyQuestionDrafts))
		for id, seq := range m.dirtyQuestionDrafts {
			if savedSeq, ok := msg.questions[id]; !ok || savedSeq != seq {
				next[id] = seq
			}
		}
		if len(next) == 0 {
			m.dirtyQuestionDrafts = nil
		} else {
			m.dirtyQuestionDrafts = next
		}
	}
	return m
}

func (m Model) dirtyDrafts() draftDirtySet {
	return draftDirtySet{
		threads:   maps.Clone(m.dirtyThreadDrafts),
		questions: maps.Clone(m.dirtyQuestionDrafts),
	}
}

func (m Model) draftSnapshot(dirty draftDirtySet) draftSnapshotState {
	var threads map[domain.ThreadID]restore
	if len(dirty.threads) > 0 {
		threads = make(map[domain.ThreadID]restore, len(dirty.threads))
		for id := range dirty.threads {
			if id == newThreadDraftKey {
				continue
			}
			if id == m.activeThreadID {
				active := restore{
					draft:                m.composer.Draft(),
					freshContext:         m.freshContext,
					editingRun:           m.editingQueuedRunID,
					editingAttachmentIDs: slices.Clone(m.editingAttachmentIDs),
				}
				if !active.draft.Empty() || active.freshContext || active.editingRun != "" {
					threads[id] = active
				} else if m.activeProj == nil {
					if saved, ok := m.threadDrafts[id]; ok {
						threads[id] = saved
					}
				}
				continue
			}
			if saved, ok := m.threadDrafts[id]; ok {
				threads[id] = saved
			}
		}
	}

	var questions map[domain.RuntimeRequestID]dock.QuestionSnapshot
	if len(dirty.questions) > 0 {
		questions = make(map[domain.RuntimeRequestID]dock.QuestionSnapshot, len(dirty.questions))
		activeQ, hasActiveQ := m.prompt.(dock.Question)
		var activeQID domain.RuntimeRequestID
		if hasActiveQ {
			activeQID = domain.RuntimeRequestID(activeQ.Key())
		}
		for id := range dirty.questions {
			if id == "" {
				continue
			}
			if hasActiveQ && id == activeQID {
				if activeQ.HasDraft() {
					questions[id] = activeQ.Snapshot()
				}
				continue
			}
			if q, ok := m.questionDrafts[id]; ok {
				if q.HasDraft() {
					questions[id] = q.Snapshot()
				}
				continue
			}
			if snap, ok := m.savedQuestionDrafts[id]; ok {
				questions[id] = snap
			}
		}
	}

	var newThread *newThreadDraft
	if dirty.hasNewThread() {
		if m.draftMode {
			newThread = m.currentNewThreadDraft()
		} else {
			newThread = m.savedNewThreadDraft
		}
	}

	return draftSnapshotState{threads: threads, questions: questions, newThread: newThread}
}

func (m Model) loadDraftsCmd() tea.Cmd {
	if m.draftStore == nil {
		return nil
	}
	store := m.draftStore
	return func() tea.Msg {
		res := store.Load()
		return draftsLoadedMsg{
			threads:     res.threads,
			questions:   res.questions,
			newThread:   res.newThread,
			dropped:     res.dropped,
			quarantined: res.quarantined,
			err:         res.err,
		}
	}
}

func (m Model) saveDraftsCmd() (Model, tea.Cmd) {
	if m.draftStore == nil {
		return m, nil
	}
	dirty := m.dirtyDrafts()
	if dirty.empty() {
		return m, nil
	}
	store := m.draftStore
	clipboard := m.clipboard
	snap := m.draftSnapshot(dirty)
	return m, func() tea.Msg {
		quarantined, err := store.Save(snap, dirty, clipboard)
		return draftsSavedMsg{
			threads:     dirty.threads,
			questions:   dirty.questions,
			quarantined: quarantined,
			err:         err,
		}
	}
}

func (m Model) scheduleDraftSave() (Model, tea.Cmd) {
	if m.draftStore == nil {
		return m, nil
	}
	m.draftSaveSeq++
	return m, m.after(draftSaveDebounce, draftSaveTickMsg{seq: m.draftSaveSeq})
}

func (m Model) flushDraftsNow() {
	if m.draftStore == nil {
		return
	}
	dirty := m.dirtyDrafts()
	if dirty.empty() {
		return
	}
	_, _ = m.draftStore.Save(m.draftSnapshot(dirty), dirty, m.clipboard)
}

func hasQueuedRun(proj *domain.ThreadProjection, runID domain.RunID) bool {
	if proj == nil || runID == "" {
		return false
	}
	return slices.ContainsFunc(proj.Runs, func(r domain.Run) bool {
		return r.ID == runID && r.Status == domain.RunStatusQueued
	})
}

func corruptDraftsNotice(quarantined string) string {
	return fmt.Sprintf("Corrupt drafts.json moved to %s", filepath.Base(quarantined))
}

func (m Model) applyDraftsLoaded(msg draftsLoadedMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.warnAndLog(formatErrorWithContext("Could not load drafts", msg.err))
	}
	if msg.quarantined != "" {
		return m, m.warnAndLog(corruptDraftsNotice(msg.quarantined))
	}
	if len(msg.threads) > 0 {
		merged := make(map[domain.ThreadID]restore, len(msg.threads)+len(m.threadDrafts))
		maps.Copy(merged, msg.threads)
		maps.Copy(merged, m.threadDrafts)
		m.threadDrafts = merged
		m.bumpDomain(domainThreads)
	}
	if len(msg.questions) > 0 {
		merged := make(map[domain.RuntimeRequestID]dock.QuestionSnapshot, len(msg.questions)+len(m.savedQuestionDrafts))
		maps.Copy(merged, msg.questions)
		maps.Copy(merged, m.savedQuestionDrafts)
		for id := range m.questionDrafts {
			delete(merged, id)
		}
		m.savedQuestionDrafts = merged
		m.bumpDomain(domainThreads)
	}
	var warnCmd tea.Cmd
	if m.activeThreadID != "" && m.activeProj != nil {
		if saved, ok := m.threadDrafts[m.activeThreadID]; ok {
			if m.composer.Empty() && !m.freshContext && m.editingQueuedRunID == "" {
				m = m.withoutThreadDraft(m.activeThreadID)
				m.composer = m.composer.Restore(saved.draft)
				m.recalculateLayout()
				m.freshContext = saved.freshContext
				if saved.editingRun != "" && !hasQueuedRun(m.activeProj, saved.editingRun) {
					m.editingQueuedRunID = ""
					m.editingAttachmentIDs = nil
					warnCmd = m.setToast(toastWarn, staleQueuedEditNotice)
					m = m.markThreadDraftDirty(m.activeThreadID)
				} else {
					m.editingQueuedRunID = saved.editingRun
					m.editingAttachmentIDs = slices.Clone(saved.editingAttachmentIDs)
				}
			}
		}
	}
	if msg.newThread != nil {
		if m.draftMode {
			if m.composer.Empty() {
				m.savedNewThreadDraft = msg.newThread
				m = m.restoreSavedNewThreadDraft("")
				m.recalculateLayout()
			}
		} else if m.savedNewThreadDraft == nil {
			m.savedNewThreadDraft = msg.newThread
		}
	}
	if q, ok := m.prompt.(dock.Question); ok && !q.HasDraft() {
		id := domain.RuntimeRequestID(q.Key())
		if snap, exists := m.savedQuestionDrafts[id]; exists && m.activeProj != nil {
			if req, ok := pendingRequest(m.activeProj); ok && req.ID == id {
				restored, focusCmd := dock.RestoreQuestion(m.palette, req, m.activeWorkspaceDir(), snap)
				m.prompt = restored
				m.savedQuestionDrafts = maps.Clone(m.savedQuestionDrafts)
				delete(m.savedQuestionDrafts, id)
				m.recalculateLayout()
				if len(msg.dropped) > 0 {
					return m, tea.Batch(focusCmd, warnCmd, m.setToast(toastWarn, missingDraftAttachmentsNotice(msg.dropped)))
				}
				return m, tea.Batch(focusCmd, warnCmd)
			}
		}
	}
	if len(msg.dropped) > 0 {
		return m, tea.Batch(warnCmd, m.setToast(toastWarn, missingDraftAttachmentsNotice(msg.dropped)))
	}
	return m, warnCmd
}

func missingDraftAttachmentsNotice(dropped []string) string {
	if len(dropped) == 1 {
		return fmt.Sprintf("Dropped missing draft attachment: %s", filepath.Base(dropped[0]))
	}
	return fmt.Sprintf("Dropped %d missing draft attachments", len(dropped))
}

func flattenAttachmentMap(attachments map[string][]string) []string {
	var out []string
	for _, paths := range attachments {
		out = append(out, paths...)
	}
	return out
}

type draftTrackingState struct {
	threadID      domain.ThreadID
	draftMode     bool
	draftMeta     newThreadDraftMeta
	composerRev   uint64
	composerFiles int
	composerEmpty bool
	freshContext  bool
	editingRunID  domain.RunID
	threadCount   int
	hasActiveQ    bool
	activeQKey    string
	activeQRev    uint64
}

func (m Model) captureDraftTracking() draftTrackingState {
	state := draftTrackingState{
		threadID:      m.activeThreadID,
		draftMode:     m.draftMode,
		composerRev:   m.composer.Revision(),
		composerFiles: m.composer.FileCount(),
		composerEmpty: m.composer.Empty(),
		freshContext:  m.freshContext,
		editingRunID:  m.editingQueuedRunID,
		threadCount:   len(m.threadDrafts),
	}
	if m.draftMode {
		state.draftMeta = m.currentNewThreadDraftMeta()
	}
	if q, ok := m.prompt.(dock.Question); ok {
		state.hasActiveQ = true
		state.activeQKey = q.Key()
		state.activeQRev = q.Revision()
	}
	return state
}

func (m Model) syncDraftPersistence(prev draftTrackingState) (Model, tea.Cmd) {
	next := m.captureDraftTracking()

	sameThread := prev.threadID == next.threadID && next.threadID != ""
	leftThread := prev.threadID != "" && prev.threadID != next.threadID
	leftDraftMode := prev.draftMode && !next.draftMode
	clearedActive := sameThread &&
		((!prev.composerEmpty && next.composerEmpty) ||
			(prev.freshContext && !next.freshContext) ||
			(prev.editingRunID != "" && next.editingRunID == ""))
	clearedActiveDraft := prev.draftMode && next.draftMode && !prev.composerEmpty && next.composerEmpty
	leftQuestion := prev.hasActiveQ && (!next.hasActiveQ || prev.activeQKey != next.activeQKey)
	stashedThread := prev.threadCount < next.threadCount && prev.threadID == next.threadID

	editedComposer := sameThread &&
		(prev.composerRev != next.composerRev ||
			prev.composerFiles != next.composerFiles ||
			prev.freshContext != next.freshContext ||
			prev.editingRunID != next.editingRunID)
	editedDraftComposer := next.draftMode &&
		(prev.composerRev != next.composerRev ||
			prev.composerFiles != next.composerFiles ||
			(!next.composerEmpty && prev.draftMeta != next.draftMeta))
	editedQuestion := next.hasActiveQ && prev.hasActiveQ && prev.activeQKey == next.activeQKey && prev.activeQRev != next.activeQRev

	if clearedActive || editedComposer {
		m = m.markThreadDraftDirty(next.threadID)
	}
	if leftDraftMode || clearedActiveDraft || editedDraftComposer {
		m = m.markNewThreadDraftDirty()
	}
	if editedQuestion {
		m = m.markQuestionDraftDirty(domain.RuntimeRequestID(next.activeQKey))
	}

	if leftThread || leftDraftMode || clearedActive || clearedActiveDraft || leftQuestion || stashedThread {
		m.draftSaveSeq++
		return m.saveDraftsCmd()
	}

	if editedComposer || editedDraftComposer || editedQuestion {
		return m.scheduleDraftSave()
	}
	return m, nil
}
