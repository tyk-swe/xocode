package domain

import "github.com/google/uuid"

type ProjectID string
type ThreadID string
type RunID string
type RunAttemptID string
type NodeID string
type MessageID string
type TurnItemID string
type ProviderSessionID string
type ProviderThreadID string
type ProviderTurnID string
type RuntimeRequestID string
type CheckpointID string
type CheckpointScopeID string
type CheckpointRef string
type ContextHandoffID string
type ContextTransferID string
type PlanID string
type CommandID string
type EventID string
type EffectID string
type ProviderDriverKind string
type ProviderInstanceID string
type WorkflowRunID string
type WorkflowStepID string
type WorkflowAskID string
type ScheduledTaskID string
type WebhookDeliveryID string
type SecretRef string
type EnvironmentID string
type ExternalMCPTokenID string

const (
	DriverClaude      ProviderDriverKind = "claude"
	DriverCodex       ProviderDriverKind = "codex"
	DriverACP         ProviderDriverKind = "acp"
	DriverCursor      ProviderDriverKind = "cursor"
	DriverFx          ProviderDriverKind = "fx"
	DriverAntigravity ProviderDriverKind = "antigravity"
	DriverPi          ProviderDriverKind = "pi"
	DriverOpenCode    ProviderDriverKind = "opencode"
	DriverKiro        ProviderDriverKind = "kiro"
	DriverCopilot     ProviderDriverKind = "copilot"
	DriverMock        ProviderDriverKind = "mock"
)

func (id ProviderDriverKind) SpeaksACP() bool {
	switch id {
	case DriverACP, DriverCursor, DriverFx, DriverAntigravity, DriverOpenCode, DriverKiro, DriverCopilot:
		return true
	default:
		return false
	}
}

func newPrefixedID(prefix string) string {
	return prefix + "_" + uuid.NewString()
}

func NewProjectID() ProjectID                   { return ProjectID(newPrefixedID("prj")) }
func NewThreadID() ThreadID                     { return ThreadID(newPrefixedID("thr")) }
func NewRunID() RunID                           { return RunID(newPrefixedID("run")) }
func NewRunAttemptID() RunAttemptID             { return RunAttemptID(newPrefixedID("att")) }
func NewNodeID() NodeID                         { return NodeID(newPrefixedID("nod")) }
func NewMessageID() MessageID                   { return MessageID(newPrefixedID("msg")) }
func NewTurnItemID() TurnItemID                 { return TurnItemID(newPrefixedID("itm")) }
func NewProviderSessionID() ProviderSessionID   { return ProviderSessionID(newPrefixedID("pses")) }
func NewProviderThreadID() ProviderThreadID     { return ProviderThreadID(newPrefixedID("pthr")) }
func NewProviderTurnID() ProviderTurnID         { return ProviderTurnID(newPrefixedID("ptrn")) }
func NewRuntimeRequestID() RuntimeRequestID     { return RuntimeRequestID(newPrefixedID("req")) }
func NewCheckpointID() CheckpointID             { return CheckpointID(newPrefixedID("chk")) }
func NewCheckpointScopeID() CheckpointScopeID   { return CheckpointScopeID(newPrefixedID("scp")) }
func NewContextHandoffID() ContextHandoffID     { return ContextHandoffID(newPrefixedID("hnd")) }
func NewContextTransferID() ContextTransferID   { return ContextTransferID(newPrefixedID("xfr")) }
func NewPlanID() PlanID                         { return PlanID(newPrefixedID("pln")) }
func NewCommandID() CommandID                   { return CommandID(newPrefixedID("cmd")) }
func NewEventID() EventID                       { return EventID(newPrefixedID("evt")) }
func NewEffectID() EffectID                     { return EffectID(newPrefixedID("eff")) }
func NewWorkflowRunID() WorkflowRunID           { return WorkflowRunID(newPrefixedID("wfr")) }
func NewWorkflowStepID() WorkflowStepID         { return WorkflowStepID(newPrefixedID("wfs")) }
func NewWorkflowAskID() WorkflowAskID           { return WorkflowAskID(newPrefixedID("wfa")) }
func NewScheduledTaskID() ScheduledTaskID       { return ScheduledTaskID(newPrefixedID("stsk")) }
func NewWebhookDeliveryID() WebhookDeliveryID   { return WebhookDeliveryID(newPrefixedID("whd")) }
func NewSecretRef() SecretRef                   { return SecretRef(newPrefixedID("sec")) }
func NewEnvironmentID() EnvironmentID           { return EnvironmentID(newPrefixedID("env")) }
func NewExternalMCPTokenID() ExternalMCPTokenID { return ExternalMCPTokenID(newPrefixedID("tok")) }

func AssistantMessageItemID(id MessageID) TurnItemID {
	return TurnItemID("asst_" + string(id))
}

func (id ProjectID) String() string          { return string(id) }
func (id ThreadID) String() string           { return string(id) }
func (id RunID) String() string              { return string(id) }
func (id RunAttemptID) String() string       { return string(id) }
func (id NodeID) String() string             { return string(id) }
func (id MessageID) String() string          { return string(id) }
func (id TurnItemID) String() string         { return string(id) }
func (id ProviderSessionID) String() string  { return string(id) }
func (id ProviderThreadID) String() string   { return string(id) }
func (id ProviderTurnID) String() string     { return string(id) }
func (id RuntimeRequestID) String() string   { return string(id) }
func (id CheckpointID) String() string       { return string(id) }
func (id CheckpointScopeID) String() string  { return string(id) }
func (id CheckpointRef) String() string      { return string(id) }
func (id ContextHandoffID) String() string   { return string(id) }
func (id ContextTransferID) String() string  { return string(id) }
func (id PlanID) String() string             { return string(id) }
func (id CommandID) String() string          { return string(id) }
func (id EventID) String() string            { return string(id) }
func (id EffectID) String() string           { return string(id) }
func (id ProviderDriverKind) String() string { return string(id) }
func (id ProviderInstanceID) String() string { return string(id) }
func (id WorkflowRunID) String() string      { return string(id) }
func (id WorkflowStepID) String() string     { return string(id) }
func (id WorkflowAskID) String() string      { return string(id) }
func (id ScheduledTaskID) String() string    { return string(id) }
func (id WebhookDeliveryID) String() string  { return string(id) }
func (id SecretRef) String() string          { return string(id) }
func (id EnvironmentID) String() string      { return string(id) }
func (id ExternalMCPTokenID) String() string { return string(id) }

func DefaultInstanceIDForDriver(driver ProviderDriverKind) ProviderInstanceID {
	return ProviderInstanceID(driver)
}
