package domain

import (
	"cmp"
	"encoding/json"
	"strings"
	"time"
)

const RPCProtocolVersion = 6

type PeerLinkTransport string

const (
	PeerLinkTransportHTTP PeerLinkTransport = "http"
	PeerLinkTransportSSH  PeerLinkTransport = "ssh"
)

type PeerLinkStatus string

const (
	PeerLinkStatusConnected   PeerLinkStatus = "connected"
	PeerLinkStatusUnreachable PeerLinkStatus = "unreachable"
	PeerLinkStatusUnverified  PeerLinkStatus = "unverified"
)

type PeerLink struct {
	EnvironmentID      EnvironmentID     `json:"environmentId,omitempty"`
	Name               string            `json:"name"`
	Label              string            `json:"label,omitempty"`
	Transport          PeerLinkTransport `json:"transport,omitempty"`
	SSHTarget          string            `json:"sshTarget,omitempty"`
	RemoteHome         string            `json:"remoteHome,omitempty"`
	BinaryURL          string            `json:"binaryUrl,omitempty"`
	CandidateURLs      []string          `json:"candidateUrls"`
	ActiveURL          string            `json:"activeUrl,omitempty"`
	GrantedScope       string            `json:"grantedScope"`
	TokenSecretRef     SecretRef         `json:"-"`
	RemoteTokenID      string            `json:"remoteTokenId,omitempty"`
	TLSFingerprint     string            `json:"tlsFingerprint,omitempty"`
	InsecureSkipVerify bool              `json:"insecureSkipVerify,omitempty"`
	Status             PeerLinkStatus    `json:"status"`
	LastProbedAt       *time.Time        `json:"lastProbedAt,omitempty"`
	LastError          string            `json:"lastError,omitempty"`
	LinkedAt           time.Time         `json:"linkedAt"`
	UpdatedAt          time.Time         `json:"updatedAt"`
}

func (l PeerLink) EffectiveTransport() PeerLinkTransport {
	switch PeerLinkTransport(strings.ToLower(strings.TrimSpace(string(l.Transport)))) {
	case PeerLinkTransportSSH:
		return PeerLinkTransportSSH
	case PeerLinkTransportHTTP:
		return PeerLinkTransportHTTP
	default:
		if strings.TrimSpace(l.SSHTarget) != "" {
			return PeerLinkTransportSSH
		}
		return PeerLinkTransportHTTP
	}
}

func (l PeerLink) IsSSH() bool {
	return l.EffectiveTransport() == PeerLinkTransportSSH
}

func (l PeerLink) DisplayTarget() string {
	if l.IsSSH() {
		if active := strings.TrimSpace(l.ActiveURL); active != "" {
			return active
		}
		if target := strings.TrimSpace(l.SSHTarget); target != "" {
			return "ssh://" + target
		}
		return ""
	}
	if active := strings.TrimSpace(l.ActiveURL); active != "" {
		return active
	}
	for _, u := range l.CandidateURLs {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			return trimmed
		}
	}
	return cmp.Or(strings.TrimSpace(l.ActiveURL), "")
}

type PeerLinkAddInput struct {
	Name               string            `json:"name"`
	Transport          PeerLinkTransport `json:"transport,omitempty"`
	SSHTarget          string            `json:"sshTarget,omitempty"`
	RemoteHome         string            `json:"remoteHome,omitempty"`
	BinaryURL          string            `json:"binaryUrl,omitempty"`
	CandidateURLs      []string          `json:"candidateUrls,omitempty"`
	Token              string            `json:"token,omitempty"`
	Scope              string            `json:"scope,omitempty"`
	TLSFingerprint     string            `json:"tlsFingerprint,omitempty"`
	InsecureSkipVerify bool              `json:"insecureSkipVerify,omitempty"`
	SkipVerify         bool              `json:"skipVerify,omitempty"`
}

func (in PeerLinkAddInput) IsSSH() bool {
	switch PeerLinkTransport(strings.ToLower(strings.TrimSpace(string(in.Transport)))) {
	case PeerLinkTransportSSH:
		return true
	case PeerLinkTransportHTTP:
		return false
	default:
		return strings.TrimSpace(in.SSHTarget) != ""
	}
}

type PeerLinkRemoveResult struct {
	Removed           bool          `json:"removed"`
	EnvironmentID     EnvironmentID `json:"environmentId,omitempty"`
	Name              string        `json:"name,omitempty"`
	RemoteRevoked     bool          `json:"remoteRevoked"`
	RemoteRevokeError string        `json:"remoteRevokeError,omitempty"`
}

type PeerMCPCallInput struct {
	EnvironmentID         EnvironmentID   `json:"environmentId,omitempty"`
	ToolName              string          `json:"toolName"`
	Arguments             json.RawMessage `json:"arguments,omitempty"`
	SourceEnvironmentID   EnvironmentID   `json:"sourceEnvironmentId,omitempty"`
	CallerRuntimeMode     RuntimeMode     `json:"callerRuntimeMode,omitempty"`
	CallerInteractionMode InteractionMode `json:"callerInteractionMode,omitempty"`
	HopCount              int             `json:"hopCount"`
}

type PeerMCPCallResult struct {
	Content           string          `json:"content,omitempty"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
}

func IsIdempotentPeerRead(subPath string) bool {
	base, _, _ := strings.Cut(strings.TrimPrefix(subPath, "/"), "?")
	switch base {
	case "status",
		"events",
		"Config",
		"ConfigForEdit",
		"PeerInfo",
		"ListPeerLinks",
		"ListPairingTokens",
		"ListExternalMCPTokens",
		"ExternalMCPURL",
		"ListProjects",
		"ListThreads",
		"GetThread",
		"LoadSnapshot",
		"DiffThread",
		"DiffCheckpoint",
		"InspectHealth",
		"UsageLimits",
		"UsageReport",
		"ShowProject",
		"Search",
		"Suggest",
		"SlashCommands",
		"ProbeProvider",
		"ProbeProviders",
		"DiscoverAllProviderModels",
		"DiscoverProviderModelsFor",
		"ListFavoriteModels",
		"ListACPRegistryAgents",
		"ListNativeSessions",
		"ListPermissionRules",
		"ListWorkflowRuns",
		"WorkflowRun",
		"OpenWorkflowAsks",
		"FindWorkflowWait",
		"ResolveProject",
		"TraceSummary",
		"ListMCPServers",
		"GetMCPServer",
		"GetMCPOAuthStatus",
		"UIGetThread",
		"UIDiffThread",
		"UIDiffCheckpoint",
		"UIListProviders",
		"UIDiscoverProviderModels",
		"UIListWorkflows",
		"UIListWorkflowDefs",
		"ListProjectToolApprovals",
		"ExportThreadHandoff",
		"PrepareProviderLogin",
		"WaitEffects",
		"WaitForSentMessage",
		"WaitThread":
		return true
	default:
		return false
	}
}
