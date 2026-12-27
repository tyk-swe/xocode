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
	MaxFileAttachmentTotalBytes  = 250 << 20
)

type ChatAttachment struct {
	ID       string         `json:"id"`
	Kind     AttachmentKind `json:"kind"`
	Name     string         `json:"name"`
	Path     string         `json:"path,omitempty"`
	MimeType string         `json:"mimeType,omitempty"`
	Size     int64          `json:"size,omitempty"`
}

var attachmentIDAlone = regexp.MustCompile(`^atch_[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func NewAttachmentID() string { return newPrefixedID("atch") }

func IsAttachmentID(id string) bool { return attachmentIDAlone.MatchString(id) }

func CheckAttachmentLimits(attachments []ChatAttachment) error {
	if len(attachments) > MaxAttachmentsPerMessage {
		return fmt.Errorf("a message takes at most %d attachments", MaxAttachmentsPerMessage)
	}
	var imageBytes, fileBytes int64
	for _, attachment := range attachments {
		if attachment.Kind == AttachmentKindImage {
			imageBytes += attachment.Size
		} else {
			fileBytes += attachment.Size
		}
	}
	if fileBytes > MaxFileAttachmentTotalBytes {
		return fmt.Errorf("file attachments exceed the %d MiB per-message total limit", MaxFileAttachmentTotalBytes>>20)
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

func ProjectionAttachmentIDs(proj ThreadProjection) []string {
	var ids []string
	addAttachments := func(list []ChatAttachment) {
		for _, attachment := range list {
			if attachment.ID != "" {
				ids = append(ids, attachment.ID)
			}
		}
	}
	addAnswerAttachments := func(byQuestion map[string][]string) {
		for _, list := range byQuestion {
			for _, id := range list {
				if id != "" {
					ids = append(ids, id)
				}
			}
		}
	}
	for _, m := range proj.Messages {
		addAttachments(m.Attachments)
	}
	for _, it := range proj.TurnItems {
		addAttachments(it.Attachments)
		addAnswerAttachments(it.AnswerAttachments)
	}
	for _, h := range proj.ContextHandoffs {
		addAttachments(h.Attachments)
	}
	for _, r := range proj.RuntimeRequests {
		addAttachments(r.Attachments)
		addAnswerAttachments(r.AnswerAttachments)
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}
