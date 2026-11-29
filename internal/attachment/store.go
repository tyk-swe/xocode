package attachment

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/tyk-swe/xocode/internal/domain"
)

var ErrRejected = errors.New("attachment rejected")

const maxNameBytes = 180

type Store struct {
	root string
}

func New(homeDir string) (Store, error) {
	root, err := filepath.Abs(filepath.Join(homeDir, "attachments"))
	if err != nil {
		return Store{}, fmt.Errorf("resolve attachment directory: %w", err)
	}
	return Store{root: root}, nil
}

func (s Store) Import(paths []string) ([]domain.ChatAttachment, error) {
	if len(paths) > domain.MaxAttachmentsPerMessage {
		return nil, fmt.Errorf("%w: a message takes at most %d attachments", ErrRejected, domain.MaxAttachmentsPerMessage)
	}
	var imported []domain.ChatAttachment
	imageBytes := int64(0)
	for _, path := range paths {
		attachment, err := s.importFile(path)
		if err == nil {
			imported = append(imported, attachment)
			if attachment.Kind == domain.AttachmentKindImage {
				imageBytes += attachment.Size
			}
			if imageBytes > domain.MaxImageAttachmentTotalBytes {
				err = fmt.Errorf("%w: images in one message are limited to %d MiB in total", ErrRejected, domain.MaxImageAttachmentTotalBytes>>20)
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

func (s Store) importFile(source string) (domain.ChatAttachment, error) {
	info, err := os.Stat(source)
	if err != nil {
		return domain.ChatAttachment{}, fmt.Errorf("%w: %w", ErrRejected, err)
	}
	if !info.Mode().IsRegular() {
		return domain.ChatAttachment{}, fmt.Errorf("%w: %s is not a regular file", ErrRejected, source)
	}
	file, err := os.Open(source)
	if err != nil {
		return domain.ChatAttachment{}, fmt.Errorf("%w: %w", ErrRejected, err)
	}
	defer func() { _ = file.Close() }()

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
