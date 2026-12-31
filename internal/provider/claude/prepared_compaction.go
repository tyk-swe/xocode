package claude

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

var _ provider.PreparedCompactionAdapter = (*Adapter)(nil)

func (a *Adapter) PrepareCompaction(ctx context.Context, input provider.PrepareCompactionInput) (provider.PreparedCompaction, error) {
	sourceNativeID, err := provider.ValidateNativeThreadID(
		domain.DriverClaude,
		input.SourceProviderThread,
		"cannot prepare background compaction without a Claude native session ID",
		false,
	)
	if err != nil {
		return provider.PreparedCompaction{}, err
	}

	resolvedEnv, err := a.resolvedEnv(ctx)
	if err != nil {
		return provider.PreparedCompaction{}, claudeErr(domain.FailureClassProviderError, true, err)
	}
	sessionEnv := provider.MergeSessionEnv(resolvedEnv, input.Env)

	parsedOpts := parseClaudeOptions(input.ModelSelection.Options)
	settings := flagSettings(parsedOpts)
	launchEffort, _ := settings[effortSetting].(string)
	launchSettings := maps.Clone(settings)
	delete(launchSettings, effortSetting)

	opts := LaunchOptions{
		Binary:          a.cfg.Binary,
		ExtraArgs:       a.cfg.ExtraArgs,
		CWD:             provider.CanonicalizeCWD(input.RuntimePolicy.Cwd),
		AdditionalDirs:  slices.Clone(input.RuntimePolicy.AdditionalDirs),
		Env:             sessionEnv,
		ExactEnv:        len(sessionEnv) > 0,
		Model:           cmp.Or(provider.NormalizeModelSlug(input.ModelSelection.Model), provider.NormalizeModelSlug(a.cfg.DefaultModel)),
		Effort:          launchEffort,
		Settings:        launchSettings,
		PermissionMode:  PermissionModeForPolicy(input.RuntimePolicy),
		ResumeSessionID: sourceNativeID,
		ForkSession:     true,
		IncludePartials: false,
	}

	var (
		mu             sync.Mutex
		forkedNativeID string
		resultCh       = make(chan *ResultMessage, 1)
		clientRef      *Client
	)

	client, err := StartClient(ctx, opts, ClientHooks{
		OnFrame: func(frame *Frame) {
			if frame == nil {
				return
			}
			if frame.ControlRequest != nil {
				mu.Lock()
				c := clientRef
				mu.Unlock()
				if c != nil {
					_ = c.WriteFrame(ctx, NewControlErrorResponse(frame.ControlRequest.RequestID, "background compaction does not allow interactive tool requests"))
				}
				return
			}
			if sid := strings.TrimSpace(frame.SessionID); sid != "" {
				mu.Lock()
				forkedNativeID = sid
				mu.Unlock()
			}
			if frame.SystemInit != nil {
				if sid := strings.TrimSpace(frame.SystemInit.SessionID); sid != "" {
					mu.Lock()
					forkedNativeID = sid
					mu.Unlock()
				}
			}
			if frame.Result != nil {
				select {
				case resultCh <- frame.Result:
				default:
				}
			}
		},
	})
	if err != nil {
		return provider.PreparedCompaction{}, claudeErr(domain.FailureClassTransportError, true, err)
	}
	mu.Lock()
	clientRef = client
	mu.Unlock()
	defer func() { _ = client.Close() }()

	prompt, err := userMessage(nil, domain.CompactCommand, nil)
	if err != nil {
		return provider.PreparedCompaction{}, claudeErr(domain.FailureClassValidationError, true, err)
	}
	if err := client.SendUserMessage(ctx, sourceNativeID, uuid.NewString(), prompt); err != nil {
		return provider.PreparedCompaction{}, claudeErr(domain.FailureClassTransportError, true, err)
	}

	var result *ResultMessage
	select {
	case result = <-resultCh:
	case <-ctx.Done():
		return provider.PreparedCompaction{}, ctx.Err()
	case <-client.Done():
		exitErr := client.ExitError()
		if exitErr == nil {
			exitErr = fmt.Errorf("claude background compaction exited before returning a result")
		}
		return provider.PreparedCompaction{}, claudeErr(domain.FailureClassProviderError, true, exitErr)
	}

	if result.IsError {
		msg := strings.TrimSpace(strings.Join(result.Errors, "; "))
		if msg == "" {
			msg = cmp.Or(strings.TrimSpace(result.Result), "claude background compaction failed")
		}
		return provider.PreparedCompaction{}, &provider.AdapterError{
			Driver:    domain.DriverClaude,
			Class:     domain.FailureClassProviderError,
			Message:   msg,
			Retryable: true,
		}
	}

	mu.Lock()
	nativeID := forkedNativeID
	mu.Unlock()
	if nativeID == "" || nativeID == sourceNativeID {
		return provider.PreparedCompaction{}, &provider.AdapterError{
			Driver:    domain.DriverClaude,
			Class:     domain.FailureClassProviderError,
			Message:   fmt.Sprintf("claude background compaction did not produce a distinct forked session ID (source=%q, got=%q)", sourceNativeID, nativeID),
			Retryable: true,
		}
	}

	compacted := provider.NewProviderThread(
		domain.DriverClaude,
		a.cfg.InstanceID,
		"",
		input.ThreadID,
		nativeID,
		&domain.ProviderThreadForkOrigin{ProviderThreadID: input.SourceProviderThread.ID},
		nil,
	)
	compacted.ProviderSessionID = nil
	compacted.Status = domain.ProviderThreadIdle

	return provider.PreparedCompaction{
		ProviderThread: compacted,
		Summary:        strings.TrimSpace(result.Result),
	}, nil
}
