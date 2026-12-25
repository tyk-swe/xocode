package provider

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
)

const MaxACPAudioBudgetBytes = 10 * 1024 * 1024

func AttachmentNote(attachment domain.ChatAttachment) string {
	return fmt.Sprintf("[Attached %s %q is saved at: %s]", attachment.Kind, attachment.Name, attachment.Path)
}

func QuestionAttachments(
	questionID string,
	totalQuestions int,
	attachments []domain.ChatAttachment,
	answerAttachments map[string][]string,
) []domain.ChatAttachment {
	if len(attachments) == 0 {
		return nil
	}
	if len(answerAttachments) == 0 {
		if totalQuestions <= 1 {
			return attachments
		}
		return nil
	}
	ids := answerAttachments[questionID]
	if len(ids) == 0 {
		return nil
	}
	byID := make(map[string]domain.ChatAttachment, len(attachments))
	for _, att := range attachments {
		byID[att.ID] = att
	}
	matched := make([]domain.ChatAttachment, 0, len(ids))
	for _, id := range ids {
		if att, ok := byID[id]; ok {
			matched = append(matched, att)
		}
	}
	return matched
}

func QuestionAttachmentNotes(
	questionID string,
	totalQuestions int,
	attachments []domain.ChatAttachment,
	answerAttachments map[string][]string,
) []string {
	matched := QuestionAttachments(questionID, totalQuestions, attachments, answerAttachments)
	if len(matched) == 0 {
		return nil
	}
	notes := make([]string, len(matched))
	for i, att := range matched {
		notes[i] = AttachmentNote(att)
	}
	return notes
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

func IsWAVAttachmentCandidate(attachment domain.ChatAttachment) bool {
	if attachment.Kind != domain.AttachmentKindFile {
		return false
	}
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(attachment.Name)), ".wav") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(attachment.MimeType)) {
	case "audio/wav", "audio/wave", "audio/x-wav":
		return true
	default:
		return false
	}
}

func IsValidWAVAudio(data []byte) bool {
	if len(data) <= 44 {
		return false
	}
	if !bytes.Equal(data[0:4], []byte("RIFF")) || !bytes.Equal(data[8:12], []byte("WAVE")) {
		return false
	}
	var hasFmt, hasData bool
	offset := 12
	for offset+8 <= len(data) {
		chunkID := data[offset : offset+4]
		chunkSize := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		payloadStart := offset + 8
		if chunkSize < 0 || payloadStart+chunkSize > len(data) {
			break
		}
		if bytes.Equal(chunkID, []byte("fmt ")) && chunkSize >= 16 {
			hasFmt = true
		} else if bytes.Equal(chunkID, []byte("data")) && chunkSize > 0 {
			hasData = true
		}
		offset = payloadStart + chunkSize
		if chunkSize%2 == 1 {
			offset++
		}
	}
	return hasFmt && hasData
}

func ReadAttachment(attachment domain.ChatAttachment) ([]byte, error) {
	data, err := os.ReadFile(attachment.Path)
	if err != nil {
		return nil, fmt.Errorf("read attachment %q: %w", attachment.Name, err)
	}
	return data, nil
}
