package domain

import (
	"fmt"
	"regexp"
	"slices"
)

type AttachmentKind string

const (
	AttachmentKindImage AttachmentKind = "image"
	AttachmentKindFile  AttachmentKind = "file"
)

const (
	MaxAttachmentsPerMessage     = 100
	MaxImageAttachmentBytes      = 10 << 20
	MaxImageAttachmentTotalBytes = 80 << 20
	MaxFileAttachmentBytes       = 50 << 20
)

type ChatAttachment struct {
	ID       string         `json:"id"`
	Kind     AttachmentKind `json:"kind"`
	Name     string         `json:"name"`
	Path     string         `json:"path,omitempty"`
	MimeType string         `json:"mimeType,omitempty"`
	Size     int64          `json:"size,omitempty"`
}

const attachmentIDExpression = `atch_[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}`

var (
	attachmentIDInText = regexp.MustCompile(attachmentIDExpression)
	attachmentIDAlone  = regexp.MustCompile("^" + attachmentIDExpression + "$")
)

func NewAttachmentID() string { return newPrefixedID("atch") }

func IsAttachmentID(id string) bool { return attachmentIDAlone.MatchString(id) }

func AttachmentIDs(text string) []string {
	ids := attachmentIDInText.FindAllString(text, -1)
	slices.Sort(ids)
	return slices.Compact(ids)
}

func CheckAttachmentLimits(attachments []ChatAttachment) error {
	if len(attachments) > MaxAttachmentsPerMessage {
		return fmt.Errorf("a message takes at most %d attachments", MaxAttachmentsPerMessage)
	}
	imageBytes := int64(0)
	for _, attachment := range attachments {
		if attachment.Kind == AttachmentKindImage {
			imageBytes += attachment.Size
		}
	}
	if imageBytes > MaxImageAttachmentTotalBytes {
		return fmt.Errorf("images in one message are limited to %d MiB in total", MaxImageAttachmentTotalBytes>>20)
	}
	return nil
}

func AttachmentIDsOf(attachments []ChatAttachment) []string {
	ids := make([]string, 0, len(attachments))
	for _, attachment := range attachments {
		ids = append(ids, attachment.ID)
	}
	return ids
}
