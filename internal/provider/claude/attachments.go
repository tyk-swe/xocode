package claude

import (
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"slices"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func userMessage(attachments []domain.ChatAttachment, text string, context []string) (OutgoingMessageBody, error) {
	images, notes := provider.SplitAttachments(attachments, provider.IsImageAttachment)
	sources := make([]ImageSource, 0, len(images))
	for _, image := range images {
		data, err := provider.ReadAttachment(image)
		if err != nil {
			return OutgoingMessageBody{}, err
		}
		sources = append(sources, ImageSource{Type: "base64", MediaType: image.MimeType, Data: base64.StdEncoding.EncodeToString(data)})
	}
	return OutgoingMessageBody{Role: "user", Context: slices.Concat(context, notes), Images: sources, Text: text}, nil
}

func canonicalAttachmentPath(path string) string {
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
		return resolved
	}
	return clean
}

func (s *Session) allowReadingOf(attachments []domain.ChatAttachment) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, attachment := range attachments {
		clean := filepath.Clean(attachment.Path)
		s.attached[clean] = struct{}{}
		s.attached[canonicalAttachmentPath(clean)] = struct{}{}
	}
}

func (s *Session) readsAttachment(input json.RawMessage) bool {
	var read struct {
		FilePath string `json:"file_path"`
	}
	if err := json.Unmarshal(input, &read); err != nil || read.FilePath == "" {
		return false
	}
	clean := filepath.Clean(read.FilePath)
	canon := canonicalAttachmentPath(clean)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, attached := s.attached[clean]; attached {
		return true
	}
	_, attached := s.attached[canon]
	return attached
}
