package codex

import (
	"strings"

	"github.com/tyk-swe/xocode/internal/provider"
)

func userInput(message provider.TurnMessage, appContext []provider.AppContextNote) []UserInputItem {
	images, attachmentNotes := provider.SplitAttachments(message.Attachments, provider.IsImageAttachment)
	textParts := append(provider.AppContextTexts(appContext), attachmentNotes...)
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
