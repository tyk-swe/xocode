package codex

import (
	"strings"

	"github.com/tyk-swe/xocode/internal/provider"
)

func userInput(message provider.TurnMessage, appContext []provider.AppContextNote) []UserInputItem {
	images, attachmentNotes := provider.SplitAttachments(message.Attachments, provider.IsImageAttachment)
	var textParts []string
	for _, note := range appContext {
		if text := strings.TrimSpace(note.Text); text != "" {
			textParts = append(textParts, text)
		}
	}
	textParts = append(textParts, attachmentNotes...)
	if message.Text != "" {
		textParts = append(textParts, message.Text)
	}

	input := make([]UserInputItem, 0, 1+len(images))
	if len(textParts) > 0 || len(images) == 0 {
		input = append(input, UserInputItem{Type: "text", Text: strings.Join(textParts, "\n\n")})
	}
	for _, image := range images {
		input = append(input, UserInputItem{Type: "localImage", Path: image.Path})
	}
	return input
}
