package attachment

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

var ErrRejected = errors.New("attachment rejected")

const (
	maxNameBytes                = 180
	MaxFileAttachmentTotalBytes = domain.MaxFileAttachmentTotalBytes
)

type Store struct {
	root    string
	imports *sync.RWMutex
}

func New(homeDir string) (Store, error) {
	root, err := filepath.Abs(filepath.Join(homeDir, config.AttachmentsDirName))
	if err != nil {
		return Store{}, fmt.Errorf("resolve attachment directory: %w", err)
	}
	return Store{root: root, imports: new(sync.RWMutex)}, nil
}

func (s Store) BeginImport() func() {
	s.imports.RLock()
	return s.imports.RUnlock
}

func (s Store) ListIDs() ([]string, error) {
	if !s.imports.TryLock() {
		return nil, errors.New("an attachment is being imported, retry after the message is accepted")
	}
	defer s.imports.Unlock()
	entries, err := os.ReadDir(s.root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("list attachments in %s: %w", s.root, err)
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() && domain.IsAttachmentID(entry.Name()) {
			ids = append(ids, entry.Name())
		}
	}
	return ids, nil
}

func ImportForCommand[T any](ctx context.Context, files Store, lookup func(context.Context, domain.CommandID) (domain.CommandReceipt, bool, error), commandID domain.CommandID, paths []string, dispatch func([]domain.ChatAttachment) (T, error)) (T, error) {
	if len(paths) > 0 {
		defer files.BeginImport()()
	}
	var none T
	attachments, err := files.Import(paths)
	if err != nil {
		return none, err
	}
	result, failure := dispatch(attachments)
	if failure == nil {
		return result, nil
	}
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	receipt, found, err := lookup(checkCtx, commandID)
	if err != nil || (found && receipt.Status != domain.ReceiptRejected) {
		return result, errors.Join(failure, err)
	}
	return result, errors.Join(failure, files.Remove(domain.AttachmentIDsOf(attachments)...))
}

func (s Store) Import(paths []string) ([]domain.ChatAttachment, error) {
	if len(paths) > domain.MaxAttachmentsPerMessage {
		return nil, fmt.Errorf("%w: a message takes at most %d attachments", ErrRejected, domain.MaxAttachmentsPerMessage)
	}
	var imported []domain.ChatAttachment
	for _, path := range paths {
		attachment, err := s.importFile(path)
		if err == nil {
			imported = append(imported, attachment)
			if exceeded := domain.CheckAttachmentLimits(imported); exceeded != nil {
				err = fmt.Errorf("%w: %w", ErrRejected, exceeded)
			}
		}
		if err != nil {
			return nil, errors.Join(err, s.Remove(domain.AttachmentIDsOf(imported)...))
		}
	}
	return imported, nil
}

func (s Store) Remove(ids ...string) error {
	var failures []error
	for _, id := range ids {
		if !domain.IsAttachmentID(id) {
			failures = append(failures, fmt.Errorf("remove attachment: invalid id %q", id))
			continue
		}
		failures = append(failures, os.RemoveAll(filepath.Join(s.root, id)))
	}
	return errors.Join(failures...)
}

func ValidateFile(source string) error {
	preInfo, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRejected, err)
	}
	if !preInfo.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrRejected, source)
	}
	file, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRejected, err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRejected, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrRejected, source)
	}
	head, err := io.ReadAll(io.LimitReader(file, 512))
	if err != nil {
		return fmt.Errorf("read attachment %s: %w", source, err)
	}
	if len(head) == 0 {
		return fmt.Errorf("%w: %s is empty", ErrRejected, source)
	}
	kind, limit := classifyAttachment(head)
	if info.Size() > limit {
		return fmt.Errorf("%w: %s is larger than the %d MiB %s limit", ErrRejected, source, limit>>20, kind)
	}
	return nil
}

func classifyAttachment(head []byte) (domain.AttachmentKind, int64) {
	switch http.DetectContentType(head) {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return domain.AttachmentKindImage, domain.MaxImageAttachmentBytes
	default:
		return domain.AttachmentKindFile, domain.MaxFileAttachmentBytes
	}
}

func (s Store) importFile(source string) (domain.ChatAttachment, error) {
	preInfo, err := os.Stat(source)
	if err != nil {
		return domain.ChatAttachment{}, fmt.Errorf("%w: %w", ErrRejected, err)
	}
	if !preInfo.Mode().IsRegular() {
		return domain.ChatAttachment{}, fmt.Errorf("%w: %s is not a regular file", ErrRejected, source)
	}

	file, err := os.Open(source)
	if err != nil {
		return domain.ChatAttachment{}, fmt.Errorf("%w: %w", ErrRejected, err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return domain.ChatAttachment{}, fmt.Errorf("%w: %w", ErrRejected, err)
	}
	if !info.Mode().IsRegular() {
		return domain.ChatAttachment{}, fmt.Errorf("%w: %s is not a regular file", ErrRejected, source)
	}

	head, err := io.ReadAll(io.LimitReader(file, 512))
	if err != nil {
		return domain.ChatAttachment{}, fmt.Errorf("read attachment %s: %w", source, err)
	}
	if len(head) == 0 {
		return domain.ChatAttachment{}, fmt.Errorf("%w: %s is empty", ErrRejected, source)
	}
	mimeType := http.DetectContentType(head)
	kind, limit := domain.AttachmentKindFile, int64(domain.MaxFileAttachmentBytes)
	switch mimeType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		kind, limit = domain.AttachmentKindImage, domain.MaxImageAttachmentBytes
	}
	if info.Size() > limit {
		return domain.ChatAttachment{}, fmt.Errorf("%w: %s is larger than the %d MiB %s limit", ErrRejected, source, limit>>20, kind)
	}

	id := domain.NewAttachmentID()
	name := safeName(filepath.Base(source))
	target := filepath.Join(s.root, id, name)
	size, err := copyPrivately(target, io.LimitReader(io.MultiReader(bytes.NewReader(head), file), limit+1))
	if err == nil && size > limit {
		err = fmt.Errorf("%w: %s is larger than the %d MiB %s limit", ErrRejected, source, limit>>20, kind)
	}
	if err != nil {
		return domain.ChatAttachment{}, errors.Join(err, s.Remove(id))
	}
	return domain.ChatAttachment{ID: id, Kind: kind, Name: name, Path: target, MimeType: mimeType, Size: size}, nil
}

func copyPrivately(target string, content io.Reader) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return 0, fmt.Errorf("create attachment directory: %w", err)
	}
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, fmt.Errorf("create attachment copy: %w", err)
	}
	size, copyErr := io.Copy(file, content)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return 0, fmt.Errorf("copy attachment: %w", err)
	}
	return size, nil
}

func safeName(name string) string {
	printable := strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, name)
	trimmed := strings.ToValidUTF8(printable[max(len(printable)-maxNameBytes, 0):], "")
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return "attachment"
	}
	return trimmed
}
