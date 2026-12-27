package domain

import "time"

const RequestResponseTypeLocalApproval = "local_approval"

type ProjectToolApproval struct {
	ProjectID          ProjectID          `json:"projectId"`
	ProviderInstanceID ProviderInstanceID `json:"providerInstanceId"`
	ToolName           string             `json:"toolName"`
	ThreadID           ThreadID           `json:"threadId,omitempty"`
	CreatedAt          time.Time          `json:"createdAt"`
}

type SessionToolApproval struct {
	SessionID          ProviderSessionID  `json:"sessionId"`
	ProjectID          ProjectID          `json:"projectId"`
	ProviderInstanceID ProviderInstanceID `json:"providerInstanceId"`
	ToolName           string             `json:"toolName"`
	ThreadID           ThreadID           `json:"threadId,omitempty"`
	CreatedAt          time.Time          `json:"createdAt"`
}
