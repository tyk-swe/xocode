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

func (s *Session) allowReadingOf(attachments []domain.ChatAttachment) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, attachment := range attachments {
		s.attached[filepath.Clean(attachment.Path)] = struct{}{}
	}
}

func (s *Session) readsAttachment(input json.RawMessage) bool {
	var read struct {
		FilePath string `json:"file_path"`
	}
	if err := json.Unmarshal(input, &read); err != nil || read.FilePath == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, attached := s.attached[filepath.Clean(read.FilePath)]
	return attached
}
