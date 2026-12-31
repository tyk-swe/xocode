package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/tui"
)

const (
	Version            = domain.RPCProtocolVersion
	StateVersionHeader = "X-Xocode-State-Version"
)

type Endpoint struct {
	Host           string `json:",omitempty"`
	Scheme         string `json:",omitempty"`
	Port           int
	Token          string
	PID            int
	Version        int
	TLSFingerprint string `json:",omitempty"`
	PublicURL      string `json:",omitempty"`
}

func RunPath(home, name string) string { return filepath.Join(home, config.RunDirName, name) }

func (e Endpoint) EffectiveScheme() string {
	if s := strings.TrimSpace(e.Scheme); s != "" {
		return s
	}
	return "http"
}

func (e Endpoint) DialHost() string {
	h := strings.TrimSpace(e.Host)
	switch h {
	case "", "0.0.0.0":
		return "127.0.0.1"
	case "::":
		return "::1"
	default:
		return h
	}
}

func (e Endpoint) DialAddr() string {
	return net.JoinHostPort(e.DialHost(), strconv.Itoa(e.Port))
}

func (e Endpoint) URL(path string) string {
	return fmt.Sprintf("%s://%s/v%d/%s", e.EffectiveScheme(), e.DialAddr(), Version, path)
}

type Frame struct {
	Sequence        uint64
	DurableSequence int64 `json:",omitempty"`
	StateVersion    int64 `json:",omitempty"`
	Event           tui.Event
}

type Response[T any] struct {
	Code  string `json:",omitempty"`
	Value T
	Error string `json:",omitempty"`
}

type Pair[A, B any] struct {
	First  A
	Second B
}

type Empty struct{}

type Method[I, O any] string
type Caller interface {
	Request(context.Context, string, []byte) (io.ReadCloser, error)
}

func (m Method[I, O]) Invoke(ctx context.Context, c Caller, in I) (O, error) {
	var out Response[O]
	data, err := json.Marshal(in)
	if err != nil {
		return out.Value, err
	}
	body, err := c.Request(ctx, string(m), data)
	if err != nil {
		return out.Value, err
	}
	defer body.Close()
	decoder := json.NewDecoder(body)
	decoder.UseNumber()
	if err := decoder.Decode(&out); err != nil {
		return out.Value, err
	}
	if out.Error != "" {
		switch out.Code {
		case "checkpoint_missing":
			return out.Value, fmt.Errorf("%w (%s)", checkpoint.ErrCheckpointNotFound, out.Error)
		case "shared_workspace":
			msg := strings.TrimPrefix(out.Error, checkpoint.ErrSharedWorkspace.Error()+": ")
			if msg == checkpoint.ErrSharedWorkspace.Error() {
				return out.Value, checkpoint.ErrSharedWorkspace
			}
			return out.Value, fmt.Errorf("%w: %s", checkpoint.ErrSharedWorkspace, msg)
		case "config_conflict":
			return out.Value, fmt.Errorf("%w (%s)", config.ErrConfigConflict, out.Error)
		case "policy_violation":
			msg := strings.TrimPrefix(out.Error, config.ErrPolicyViolation.Error()+": ")
			if msg == config.ErrPolicyViolation.Error() {
				return out.Value, config.ErrPolicyViolation
			}
			return out.Value, fmt.Errorf("%w: %s", config.ErrPolicyViolation, msg)
		case "insufficient_scope":
			msg := strings.TrimPrefix(out.Error, config.ErrInsufficientScope.Error()+": ")
			if msg == config.ErrInsufficientScope.Error() {
				return out.Value, config.ErrInsufficientScope
			}
			return out.Value, fmt.Errorf("%w: %s", config.ErrInsufficientScope, msg)
		case "workspace_missing":
			msg := strings.TrimPrefix(out.Error, orchestrator.ErrWorkspaceMissing.Error()+": ")
			if msg == orchestrator.ErrWorkspaceMissing.Error() {
				return out.Value, orchestrator.ErrWorkspaceMissing
			}
			return out.Value, fmt.Errorf("%w: %s", orchestrator.ErrWorkspaceMissing, msg)
		case "invalid_relocate_target":
			msg := strings.TrimPrefix(out.Error, orchestrator.ErrInvalidRelocateTarget.Error()+": ")
			if msg == orchestrator.ErrInvalidRelocateTarget.Error() {
				return out.Value, orchestrator.ErrInvalidRelocateTarget
			}
			return out.Value, fmt.Errorf("%w: %s", orchestrator.ErrInvalidRelocateTarget, msg)
		case "project_relocate_conflict":
			msg := strings.TrimPrefix(out.Error, orchestrator.ErrProjectRelocateConflict.Error()+": ")
			if msg == orchestrator.ErrProjectRelocateConflict.Error() {
				return out.Value, orchestrator.ErrProjectRelocateConflict
			}
			return out.Value, fmt.Errorf("%w: %s", orchestrator.ErrProjectRelocateConflict, msg)
		case "shared_checkout_busy":
			msg := strings.TrimPrefix(out.Error, orchestrator.ErrSharedCheckoutBusy.Error()+": ")
			if msg == orchestrator.ErrSharedCheckoutBusy.Error() {
				msg = ""
			}
			return out.Value, &sharedCheckoutBusyRPCError{detail: msg}
		case "already_exists":
			return out.Value, fmt.Errorf("%w: %s", os.ErrExist, out.Error)
		case "push_hooks_approval_required":
			msg := strings.TrimLeft(strings.TrimPrefix(out.Error, forge.ErrPushHooksApprovalRequired.Error()), ": ")
			if msg == "" {
				return out.Value, forge.ErrPushHooksApprovalRequired
			}
			return out.Value, fmt.Errorf("%w: %s", forge.ErrPushHooksApprovalRequired, msg)
		case "pr_force_sync_required":
			msg := strings.TrimLeft(strings.TrimPrefix(out.Error, forge.ErrPRForceSyncRequired.Error()), ": ")
			if msg == "" {
				return out.Value, forge.ErrPRForceSyncRequired
			}
			return out.Value, fmt.Errorf("%w: %s", forge.ErrPRForceSyncRequired, msg)
		}
		return out.Value, errors.New(out.Error)
	}
	return out.Value, nil
}

type Command struct{ domain.Command }

func (c Command) MarshalJSON() ([]byte, error) { return json.Marshal(c.Command) }

func (c *Command) UnmarshalJSON(data []byte) error {
	var base domain.BaseCommand
	if err := json.Unmarshal(data, &base); err != nil {
		return err
	}
	switch base.Type {
	case domain.CmdPreparedRunRetry:
		return decode[domain.PreparedRunRetryCommand](c, data)
	case domain.CmdProviderSwitch:
		return decode[domain.ProviderSwitchCommand](c, data)
	case domain.CmdQueueResume:
		return decode[domain.QueueResumeCommand](c, data)
	case domain.CmdQueuedRunCancel:
		return decode[domain.QueuedRunCancelCommand](c, data)
	case domain.CmdQueuedRunPromoteToSteer:
		return decode[domain.QueuedRunPromoteToSteerCommand](c, data)
	case domain.CmdQueuedRunReorder:
		return decode[domain.QueuedRunReorderCommand](c, data)
	case domain.CmdQueuedRunStart:
		return decode[domain.QueuedRunStartCommand](c, data)
	case domain.CmdRunForceStop:
		return decode[domain.RunForceStopCommand](c, data)
	case domain.CmdRunInterrupt:
		return decode[domain.RunInterruptCommand](c, data)
	case domain.CmdRuntimeRequestRespond:
		return decode[domain.RuntimeRequestRespondCommand](c, data)
	case domain.CmdThreadArchive:
		return decode[domain.ThreadArchiveCommand](c, data)
	case domain.CmdThreadAutoSettleSet:
		return decode[domain.ThreadAutoSettleSetCommand](c, data)
	case domain.CmdThreadGoalUpdate:
		return decode[domain.ThreadGoalUpdateCommand](c, data)
	case domain.CmdThreadAdditionalDirsSet:
		return decode[domain.ThreadAdditionalDirsSetCommand](c, data)
	case domain.CmdThreadDelete:
		return decode[domain.ThreadDeleteCommand](c, data)
	case domain.CmdThreadInteractionModeSet:
		return decode[domain.ThreadInteractionModeSetCommand](c, data)
	case domain.CmdThreadMetadataUpdate:
		return decode[domain.ThreadMetadataUpdateCommand](c, data)
	case domain.CmdThreadTagsUpdate:
		return decode[domain.ThreadTagsUpdateCommand](c, data)
	case domain.CmdThreadModelSelectionSet:
		return decode[domain.ThreadModelSelectionSetCommand](c, data)
	case domain.CmdThreadModesSet:
		return decode[domain.ThreadModesSetCommand](c, data)
	case domain.CmdThreadPinSet:
		return decode[domain.ThreadPinSetCommand](c, data)
	case domain.CmdThreadReadMark:
		return decode[domain.ThreadReadMarkCommand](c, data)
	case domain.CmdThreadRuntimeModeSet:
		return decode[domain.ThreadRuntimeModeSetCommand](c, data)
	case domain.CmdThreadSettleSet:
		return decode[domain.ThreadSettleSetCommand](c, data)
	case domain.CmdThreadStop:
		return decode[domain.ThreadStopCommand](c, data)
	case domain.CmdThreadSessionRestart:
		return decode[domain.ThreadSessionRestartCommand](c, data)
	case domain.CmdThreadResumeCancel:
		return decode[domain.ThreadResumeCancelCommand](c, data)
	case domain.CmdThreadUnarchive:
		return decode[domain.ThreadUnarchiveCommand](c, data)
	case domain.CmdThreadWorkspaceMove:
		return decode[domain.ThreadWorkspaceMoveCommand](c, data)
	case domain.CmdSubagentStop:
		return decode[domain.SubagentStopCommand](c, data)
	default:
		return fmt.Errorf("unsupported client command %q", base.Type)
	}
}

func decode[T domain.Command](c *Command, data []byte) error {
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	c.Command = value
	return nil
}

type sharedCheckoutBusyRPCError struct {
	detail string
}

func (e *sharedCheckoutBusyRPCError) Error() string {
	if e.detail == "" {
		return orchestrator.ErrSharedCheckoutBusy.Error()
	}
	return fmt.Sprintf("%s: %s", orchestrator.ErrSharedCheckoutBusy.Error(), e.detail)
}

func (e *sharedCheckoutBusyRPCError) Unwrap() []error {
	return []error{orchestrator.ErrSharedCheckoutBusy, orchestrator.ErrActiveRunInProgress}
}
