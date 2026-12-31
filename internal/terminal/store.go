package terminal

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/tyk-swe/xocode/internal/domain"
)

type diskStore struct {
	root     string
	maxLines int
	maxBytes int
}

type loadedSession struct {
	meta domain.TerminalSession
	log  string
}

func newDiskStore(root string, maxLines, maxBytes int) *diskStore {
	trimmed := strings.TrimSpace(root)
	if trimmed == "" {
		return nil
	}
	return &diskStore{
		root:     trimmed,
		maxLines: maxLines,
		maxBytes: maxBytes,
	}
}

func (s *diskStore) threadDir(threadID domain.ThreadID) string {
	return filepath.Join(s.root, safePathSegment(string(threadID)))
}

func (s *diskStore) metaPath(threadID domain.ThreadID, id domain.TerminalID) string {
	return filepath.Join(s.threadDir(threadID), safePathSegment(string(id))+".json")
}

func (s *diskStore) logPath(threadID domain.ThreadID, id domain.TerminalID) string {
	return filepath.Join(s.threadDir(threadID), safePathSegment(string(id))+".log")
}

func (s *diskStore) Save(meta domain.TerminalSession, rawLog string) error {
	if s == nil {
		return nil
	}
	dir := s.threadDir(meta.ThreadID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if len(rawLog) > s.maxBytes {
		rawLog = rawLog[len(rawLog)-s.maxBytes:]
	}
	if err := writeAtomically(s.logPath(meta.ThreadID, meta.ID), []byte(rawLog), dir); err != nil {
		return err
	}
	payload, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomically(s.metaPath(meta.ThreadID, meta.ID), append(payload, '\n'), dir)
}

func (s *diskStore) LoadAll() ([]loadedSession, error) {
	if s == nil {
		return nil, nil
	}
	threadEntries, err := os.ReadDir(s.root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []loadedSession
	for _, threadEntry := range threadEntries {
		if !threadEntry.IsDir() {
			continue
		}
		dir := filepath.Join(s.root, threadEntry.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			metaBytes, err := os.ReadFile(filepath.Join(dir, f.Name()))
			if err != nil {
				continue
			}
			var meta domain.TerminalSession
			if err := json.Unmarshal(metaBytes, &meta); err != nil || meta.ID == "" || meta.ThreadID == "" {
				continue
			}
			logName := strings.TrimSuffix(f.Name(), ".json") + ".log"
			logBytes, err := os.ReadFile(filepath.Join(dir, logName))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				continue
			}
			if len(logBytes) > s.maxBytes {
				logBytes = logBytes[len(logBytes)-s.maxBytes:]
			}
			out = append(out, loadedSession{
				meta: meta,
				log:  string(logBytes),
			})
		}
	}
	return out, nil
}

func (s *diskStore) RemoveSession(threadID domain.ThreadID, id domain.TerminalID) error {
	if s == nil {
		return nil
	}
	err1 := os.Remove(s.metaPath(threadID, id))
	if errors.Is(err1, os.ErrNotExist) {
		err1 = nil
	}
	err2 := os.Remove(s.logPath(threadID, id))
	if errors.Is(err2, os.ErrNotExist) {
		err2 = nil
	}
	return errors.Join(err1, err2)
}

func (s *diskStore) RemoveThread(threadID domain.ThreadID) error {
	if s == nil {
		return nil
	}
	err := os.RemoveAll(s.threadDir(threadID))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func safePathSegment(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "default"
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r), r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" || out == "." || out == ".." {
		return "default"
	}
	return out
}

func writeAtomically(path string, data []byte, dir string) error {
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
