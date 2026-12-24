package domain

import "time"

type QuotaWindow struct {
	Name               string     `json:"name,omitempty"`
	UsedPercent        float64    `json:"usedPercent"`
	WindowDurationMins *int       `json:"windowDurationMins,omitempty"`
	ResetsAt           *time.Time `json:"resetsAt,omitempty"`
}

type RateLimitSnapshot struct {
	ProviderInstanceID ProviderInstanceID `json:"providerInstanceId"`
	Driver             ProviderDriverKind `json:"driver"`
	LimitID            string             `json:"limitId,omitempty"`
	PlanType           string             `json:"planType,omitempty"`
	Status             string             `json:"status,omitempty"`
	OverageStatus      string             `json:"overageStatus,omitempty"`
	Windows            []QuotaWindow      `json:"windows,omitempty"`
	UpdatedAt          time.Time          `json:"updatedAt"`
}

type UsageRecord struct {
	ID                    string             `json:"id"`
	ProviderInstanceID    ProviderInstanceID `json:"providerInstanceId"`
	Driver                ProviderDriverKind `json:"driver"`
	Model                 string             `json:"model,omitempty"`
	ProjectID             ProjectID          `json:"projectId,omitempty"`
	ThreadID              ThreadID           `json:"threadId,omitempty"`
	RunID                 *RunID             `json:"runId,omitempty"`
	ProviderTurnID        *ProviderTurnID    `json:"providerTurnId,omitempty"`
	InputTokens           int                `json:"inputTokens"`
	CachedInputTokens     int                `json:"cachedInputTokens"`
	OutputTokens          int                `json:"outputTokens"`
	ReasoningOutputTokens int                `json:"reasoningOutputTokens"`
	TotalTokens           int                `json:"totalTokens"`
	ReportedCostUSD       *float64           `json:"reportedCostUsd,omitempty"`
	RecordedAt            time.Time          `json:"recordedAt"`
}
