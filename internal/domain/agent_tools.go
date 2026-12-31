package domain

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	ReservedMCPServerName       = "xo-code"
	ReservedMCPDirectServerName = "xo-code-direct"
	MaxMCPServerNameChars       = 48
)

var mcpServerNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

func ValidateMCPServerName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("MCP server name must not be empty")
	}
	if len(name) > MaxMCPServerNameChars {
		return "", fmt.Errorf("MCP server name %q exceeds %d characters", name, MaxMCPServerNameChars)
	}
	if !mcpServerNamePattern.MatchString(name) {
		return "", fmt.Errorf("MCP server name %q must start with a lowercase letter and contain only lowercase letters, digits, '-' or '_'", name)
	}
	if name == ReservedMCPServerName || name == ReservedMCPDirectServerName {
		return "", fmt.Errorf("%q is reserved for xocode", name)
	}
	return name, nil
}

type MCPServerVariable struct {
	Name          string    `toml:"name" json:"name"`
	Value         string    `toml:"value,omitempty" json:"value,omitempty"`
	Sensitive     bool      `toml:"sensitive,omitempty" json:"sensitive,omitempty"`
	ValueRedacted bool      `toml:"value_redacted,omitempty" json:"valueRedacted,omitempty"`
	SecretRef     SecretRef `toml:"secret_ref,omitempty" json:"secretRef,omitempty"`
	Prefix        string    `toml:"prefix,omitempty" json:"prefix,omitempty"`
}

type MCPOAuthConfig struct {
	ClientID     string             `toml:"client_id" json:"clientId"`
	ClientSecret *MCPServerVariable `toml:"client_secret,omitempty" json:"clientSecret,omitempty"`
}

type MCPServerTransport struct {
	Type    string              `toml:"type" json:"type"` // "stdio" | "http"
	Command string              `toml:"command,omitempty" json:"command,omitempty"`
	Args    []string            `toml:"args,omitempty" json:"args,omitempty"`
	Env     []MCPServerVariable `toml:"env,omitempty" json:"env,omitempty"`
	URL     string              `toml:"url,omitempty" json:"url,omitempty"`
	Headers []MCPServerVariable `toml:"headers,omitempty" json:"headers,omitempty"`
	OAuth   *MCPOAuthConfig     `toml:"oauth,omitempty" json:"oauth,omitempty"`
}

type MCPServerConfig struct {
	Enabled   bool               `toml:"enabled" json:"enabled"`
	Transport MCPServerTransport `toml:"transport" json:"transport"`
}

type MCPServerProjectOverride struct {
	Enabled   bool                `toml:"enabled" json:"enabled"`
	Transport *MCPServerTransport `toml:"transport,omitempty" json:"transport,omitempty"`
}

type ThreadToolOverrides struct {
	MCPServers map[string]bool `json:"mcpServers,omitempty"`
	Skills     map[string]bool `json:"skills,omitempty"`
}

type ResolvedMCPServer struct {
	Name    string            `json:"name"`
	Type    string            `json:"type"` // "stdio" | "http"
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	OAuth   *MCPOAuthConfig   `json:"oauth,omitempty"`
}

type ProjectScript struct {
	Name         string `json:"name"`
	Command      string `json:"command"`
	Setup        bool   `json:"setup,omitempty"`
	Settle       bool   `json:"settle,omitempty"`
	Async        bool   `json:"async,omitempty"`
	StopOnSettle bool   `json:"stopOnSettle,omitempty"`
}

type SecretRequestField struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Placeholder string `json:"placeholder,omitempty"`
	Secret      *bool  `json:"secret,omitempty"`
}

func (f SecretRequestField) IsSecret() bool {
	return f.Secret == nil || *f.Secret
}

type SecretRequestSpec struct {
	Label       string               `json:"label"`
	Reason      string               `json:"reason"`
	URL         string               `json:"url,omitempty"`
	Placeholder string               `json:"placeholder,omitempty"`
	Delivery    string               `json:"delivery"` // "secretRef" | "file"
	Fields      []SecretRequestField `json:"fields,omitempty"`
}

type BackgroundWaitTask struct {
	SessionID     ProviderSessionID `json:"sessionId,omitempty"`
	RunID         RunID             `json:"runId,omitempty"`
	TaskID        string            `json:"taskId"`
	Kind          string            `json:"kind"` // "subagent" | "command" | "monitor" | "background_task"
	Description   string            `json:"description,omitempty"`
	Awaited       bool              `json:"awaited,omitempty"`
	ChildThreadID *ThreadID         `json:"childThreadId,omitempty"`
}

type CancelledBackgroundWork struct {
	Kind        string    `json:"kind"`
	TaskID      string    `json:"taskId,omitempty"`
	Label       string    `json:"label"`
	CancelledAt time.Time `json:"cancelledAt"`
}

type SubagentDeliveryState string

const (
	SubagentDeliveryAcknowledged SubagentDeliveryState = "acknowledged"
	SubagentDeliveryDisposed     SubagentDeliveryState = "disposed"
)

type CompletionWake string

const (
	CompletionWakeSettledOnly CompletionWake = "settled_only"
	CompletionWakeAlways      CompletionWake = "always"
)

func (w CompletionWake) Valid() bool {
	return w == CompletionWakeSettledOnly || w == CompletionWakeAlways
}

type SubagentWorkState string

const (
	SubagentWorkWorking            SubagentWorkState = "working"
	SubagentWorkWaitingForChildren SubagentWorkState = "waiting_for_children"
	SubagentWorkResultAvailable    SubagentWorkState = "result_available"
)

type ScheduledTaskScheduleType string

const (
	ScheduleTypeInterval  ScheduledTaskScheduleType = "interval"
	ScheduleTypeFixedTime ScheduledTaskScheduleType = "fixed_time"
	ScheduleTypeOnce      ScheduledTaskScheduleType = "once"
	ScheduleTypeWebhook   ScheduledTaskScheduleType = "webhook"
)

type WebhookFilterRule struct {
	Path     string `json:"path"`
	Operator string `json:"operator,omitempty"`
	Value    string `json:"value,omitempty"`
}

type WebhookRateLimit struct {
	MaxRequests int `json:"maxRequests,omitempty"`
	WindowSec   int `json:"windowSec,omitempty"`
}

type WebhookHMACConfig struct {
	SecretRef       SecretRef `json:"secretRef,omitempty"`
	Secret          string    `json:"secret,omitempty"`
	Header          string    `json:"header,omitempty"`
	Algorithm       string    `json:"algorithm,omitempty"`
	Prefix          string    `json:"prefix,omitempty"`
	TimestampHeader string    `json:"timestampHeader,omitempty"`
	MaxAgeSec       int       `json:"maxAgeSec,omitempty"`
}

type WebhookScheduleConfig struct {
	HookID          string              `json:"hookId,omitempty"`
	TokenHash       string              `json:"tokenHash,omitempty"`
	HMAC            *WebhookHMACConfig  `json:"hmac,omitempty"`
	AllowedMethods  []string            `json:"allowedMethods,omitempty"`
	Filters         []WebhookFilterRule `json:"filters,omitempty"`
	RateLimit       *WebhookRateLimit   `json:"rateLimit,omitempty"`
	DedupeWindowSec int                 `json:"dedupeWindowSec,omitempty"`
	DedupeKeyPath   string              `json:"dedupeKeyPath,omitempty"`
	PromptTemplate  string              `json:"promptTemplate,omitempty"`
}

type WebhookDeliveryStatus string

const (
	WebhookDeliverySucceeded    WebhookDeliveryStatus = "succeeded"
	WebhookDeliveryRejected     WebhookDeliveryStatus = "rejected"
	WebhookDeliveryFiltered     WebhookDeliveryStatus = "filtered"
	WebhookDeliveryDeduplicated WebhookDeliveryStatus = "deduplicated"
	WebhookDeliveryRateLimited  WebhookDeliveryStatus = "rate_limited"
	WebhookDeliverySkipped      WebhookDeliveryStatus = "skipped"
	WebhookDeliveryFailed       WebhookDeliveryStatus = "failed"
)

type WebhookDelivery struct {
	ID            WebhookDeliveryID     `json:"deliveryId"`
	TaskID        ScheduledTaskID       `json:"scheduledTaskId,omitempty"`
	HookID        string                `json:"hookId"`
	Method        string                `json:"method"`
	Status        WebhookDeliveryStatus `json:"status"`
	HTTPStatus    int                   `json:"httpStatus"`
	FilterMatched *bool                 `json:"filterMatched,omitempty"`
	DedupeKey     string                `json:"dedupeKey,omitempty"`
	Error         string                `json:"error,omitempty"`
	ThreadID      *ThreadID             `json:"threadId,omitempty"`
	RunID         *RunID                `json:"runId,omitempty"`
	ReceivedAt    time.Time             `json:"receivedAt"`
}

type ScheduledTaskSchedule struct {
	Type      ScheduledTaskScheduleType `json:"type"`
	EveryMs   int64                     `json:"everyMs,omitempty"`
	TimeOfDay string                    `json:"timeOfDay,omitempty"`
	Weekdays  []int                     `json:"weekdays,omitempty"`
	TimeZone  string                    `json:"timeZone,omitempty"`
	RunAt     *time.Time                `json:"runAt,omitempty"`
	Webhook   *WebhookScheduleConfig    `json:"webhook,omitempty"`
}

type ScheduledTaskRunStatus string

const (
	ScheduledTaskStatusIdle      ScheduledTaskRunStatus = "idle"
	ScheduledTaskStatusRunning   ScheduledTaskRunStatus = "running"
	ScheduledTaskStatusSucceeded ScheduledTaskRunStatus = "succeeded"
	ScheduledTaskStatusFailed    ScheduledTaskRunStatus = "failed"
	ScheduledTaskStatusMissed    ScheduledTaskRunStatus = "missed"
	ScheduledTaskStatusSkipped   ScheduledTaskRunStatus = "skipped"
)

type ScheduledTask struct {
	ID                   ScheduledTaskID        `json:"scheduledTaskId"`
	ProjectID            ProjectID              `json:"projectId"`
	BoundThreadID        *ThreadID              `json:"boundThreadId,omitempty"`
	ThreadID             *ThreadID              `json:"threadId,omitempty"`
	Title                string                 `json:"title"`
	Prompt               string                 `json:"prompt,omitempty"`
	GateScript           string                 `json:"gateScript,omitempty"`
	Enabled              bool                   `json:"enabled"`
	FreshSession         bool                   `json:"freshSession"`
	UseWorktree          bool                   `json:"useWorktree,omitempty"`
	StartFromOrigin      bool                   `json:"startFromOrigin,omitempty"`
	BaseBranch           string                 `json:"baseBranch,omitempty"`
	Schedule             ScheduledTaskSchedule  `json:"schedule"`
	ModelSelection       ModelSelection         `json:"modelSelection"`
	RuntimeMode          RuntimeMode            `json:"runtimeMode"`
	InteractionMode      InteractionMode        `json:"interactionMode"`
	NextRunAt            *time.Time             `json:"nextRunAt,omitempty"`
	LastRunAt            *time.Time             `json:"lastRunAt,omitempty"`
	LastRunStatus        ScheduledTaskRunStatus `json:"lastRunStatus"`
	LastRunError         string                 `json:"lastRunError,omitempty"`
	ActiveThreadID       *ThreadID              `json:"activeThreadId,omitempty"`
	ActiveRunID          *RunID                 `json:"activeRunId,omitempty"`
	ActiveCommandID      CommandID              `json:"activeCommandId,omitempty"`
	PendingCommandID     CommandID              `json:"pendingCommandId,omitempty"`
	PendingMessageID     MessageID              `json:"pendingMessageId,omitempty"`
	PendingThreadCleared bool                   `json:"pendingThreadCleared,omitempty"`
	PriorNextRunAt       *time.Time             `json:"priorNextRunAt,omitempty"`
	PriorEnabled         bool                   `json:"priorEnabled,omitempty"`
	RunCount             int                    `json:"runCount"`
	CreatedAt            time.Time              `json:"createdAt"`
	UpdatedAt            time.Time              `json:"updatedAt"`
}

type PullRequestState string

const (
	PullRequestStateOpen   PullRequestState = "open"
	PullRequestStateClosed PullRequestState = "closed"
	PullRequestStateMerged PullRequestState = "merged"
)

type PullRequestChecksState string

const (
	PullRequestChecksPending          PullRequestChecksState = "pending"
	PullRequestChecksPassed           PullRequestChecksState = "passed"
	PullRequestChecksFailed           PullRequestChecksState = "failed"
	PullRequestChecksAwaitingApproval PullRequestChecksState = "awaiting_approval"
)

type PullRequestWatchUntil string

const (
	PullRequestWatchUntilChecks PullRequestWatchUntil = "checks"
	PullRequestWatchUntilMerged PullRequestWatchUntil = "merged"
)

type PullRequestRemarkDigest struct {
	ID        string `json:"id"`
	Author    string `json:"author,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

const (
	PRLinkAgent   = "agent"
	PRLinkUser    = "user"
	PRLinkCreated = "created"
	PRLinkBranch  = "branch"
)

func PullRequestStacks(prs []ThreadLinkedPullRequest) [][]int {
	type branch struct{ host, repo, ref string }
	heads := make(map[branch]int)
	for i, pr := range prs {
		if pr.HeadBranch == "" {
			continue
		}
		key := branch{pr.Host, pr.Repository, pr.HeadBranch}
		if _, exists := heads[key]; exists {
			heads[key] = -1
		} else {
			heads[key] = i
		}
	}
	children := make(map[int][]int)
	linked := make(map[int]bool)
	for i, pr := range prs {
		parent, ok := heads[branch{pr.Host, pr.Repository, pr.BaseBranch}]
		if ok && parent >= 0 && parent != i {
			children[parent] = append(children[parent], i)
			linked[i] = true
		}
	}
	var stacks [][]int
	for i := range prs {
		if linked[i] || len(children[i]) == 0 {
			continue
		}
		order := []int{i}
		for j := 0; j < len(order); j++ {
			index := order[j]
			order = append(order, children[index]...)
		}
		stacks = append(stacks, order)
	}
	return stacks
}

type ThreadLinkedPullRequest struct {
	LinkedAt                   *time.Time                `json:"linkedAt,omitempty"`
	Host                       string                    `json:"host"`
	Repository                 string                    `json:"repository"`
	Number                     int                       `json:"number"`
	URL                        string                    `json:"url"`
	Source                     string                    `json:"source,omitempty"`
	State                      *PullRequestState         `json:"state,omitempty"`
	Title                      string                    `json:"title,omitempty"`
	HeadBranch                 string                    `json:"headBranch,omitempty"`
	BaseBranch                 string                    `json:"baseBranch,omitempty"`
	HeadSHA                    string                    `json:"headSha,omitempty"`
	LastChecks                 PullRequestChecksState    `json:"lastChecks,omitempty"`
	LastChecksPending          int                       `json:"lastChecksPending,omitempty"`
	LastFailedChecks           []string                  `json:"lastFailedChecks,omitempty"`
	LastAwaitingApprovalChecks []string                  `json:"lastAwaitingApprovalChecks,omitempty"`
	LastMergeability           string                    `json:"lastMergeability,omitempty"`
	LastCommentCount           int                       `json:"lastCommentCount,omitempty"`
	LastReviewCount            int                       `json:"lastReviewCount,omitempty"`
	LastReviewDecision         string                    `json:"lastReviewDecision,omitempty"`
	LastRemarks                []PullRequestRemarkDigest `json:"lastRemarks,omitempty"`
	LastRemarksTracked         bool                      `json:"lastRemarksTracked,omitempty"`
	LastViewer                 string                    `json:"lastViewer,omitempty"`
	LastRateLimitedAt          *time.Time                `json:"lastRateLimitedAt,omitempty"`
	WatchGeneration            int64                     `json:"watchGeneration,omitempty"`
	LastPolledAt               *time.Time                `json:"lastPolledAt,omitempty"`
	ClosedAt                   *time.Time                `json:"closedAt,omitempty"`
	MergedAt                   *time.Time                `json:"mergedAt,omitempty"`
	IsDraft                    *bool                     `json:"isDraft,omitempty"`
	Watching                   bool                      `json:"watching"`
	WatchUntil                 PullRequestWatchUntil     `json:"watchUntil,omitempty"`
	WatchStartedAt             *time.Time                `json:"watchStartedAt,omitempty"`
	WatchPermissionCeiling     *PermissionCeiling        `json:"watchPermissionCeiling,omitempty"`
	UpdatedAt                  time.Time                 `json:"updatedAt"`
}

type PullRequestReviewGuideSection struct {
	Excerpts []string `json:"excerpts,omitempty"`
	Title    string   `json:"title"`
	Summary  string   `json:"summary"`
	Files    []string `json:"files,omitempty"`
}

type PullRequestReviewGuide struct {
	Kind       string                          `json:"kind,omitempty"`
	Truncated  bool                            `json:"truncated,omitempty"`
	Host       string                          `json:"host"`
	Repository string                          `json:"repository"`
	Number     int                             `json:"number"`
	HeadSHA    string                          `json:"headSha"`
	Summary    string                          `json:"summary"`
	Sections   []PullRequestReviewGuideSection `json:"sections,omitempty"`
	CreatedAt  time.Time                       `json:"createdAt"`
}

type PullRequestReviewGuideRun struct {
	Status      string     `json:"status"` // "running" | "completed" | "failed"
	HeadSHA     string     `json:"headSha"`
	StartedAt   time.Time  `json:"startedAt"`
	CompletedAt *time.Time `json:"completedAt,omitempty"`
	Error       string     `json:"error,omitempty"`
}

type IssueCommentAudience string

const (
	IssueAudienceInternal IssueCommentAudience = "internal"
	IssueAudiencePublic   IssueCommentAudience = "public"
)

type ThreadLinkedIssue struct {
	Host      string    `json:"host"`
	Scope     string    `json:"scope"`
	Key       string    `json:"key"`
	URL       string    `json:"url"`
	Title     string    `json:"title,omitempty"`
	State     string    `json:"state,omitempty"`
	Source    string    `json:"source,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}
