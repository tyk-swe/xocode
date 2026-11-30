package provider

import (
	"fmt"
	"os"

	"github.com/tyk-swe/xocode/internal/domain"
)

func AttachmentNote(attachment domain.ChatAttachment) string {
	return fmt.Sprintf("[Attached %s %q is saved at: %s]", attachment.Kind, attachment.Name, attachment.Path)
}

func SplitAttachments(
	attachments []domain.ChatAttachment,
	sendsDirectly func(domain.ChatAttachment) bool,
) (direct []domain.ChatAttachment, notes []string) {
	for _, attachment := range attachments {
		if sendsDirectly(attachment) {
			direct = append(direct, attachment)
		} else {
			notes = append(notes, AttachmentNote(attachment))
		}
	}
	return direct, notes
}

func IsImageAttachment(attachment domain.ChatAttachment) bool {
	return attachment.Kind == domain.AttachmentKindImage
}

func ReadAttachment(attachment domain.ChatAttachment) ([]byte, error) {
	data, err := os.ReadFile(attachment.Path)
	if err != nil {
		return nil, fmt.Errorf("read attachment %q: %w", attachment.Name, err)
	}
	return data, nil
}
