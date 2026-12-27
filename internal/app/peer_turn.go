package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	DefaultRemoteTurnLostReadRounds = 4
	defaultRemoteTurnRetryBackoff   = 250 * time.Millisecond
	defaultRemoteTurnMaxBackoff     = 2 * time.Second
)

type RemoteTurnWaitStatus string

const (
	RemoteTurnStatusCompleted  RemoteTurnWaitStatus = "completed"
	RemoteTurnStatusFailed     RemoteTurnWaitStatus = "failed"
	RemoteTurnStatusUnreadable RemoteTurnWaitStatus = "unreadable"
)

type RemoteTurnWaitOptions struct {
	MaxLostReadRounds int
	RetryBaseBackoff  time.Duration
	RetryMaxBackoff   time.Duration
}

type RemoteTurnAttempt struct {
	Done        bool
	ReachedPeer bool
	StatusCode  int
	Run         domain.Run
	Thread      *domain.ThreadProjection
	Err         error
}

type RemoteTurnWaitResult struct {
	Status         RemoteTurnWaitStatus
	Run            domain.Run
	Thread         *domain.ThreadProjection
	ReachedPeer    bool
	LostReadRounds int
	Err            error
}

type PeerTurnWaitInput struct {
	EnvironmentID domain.EnvironmentID
	ThreadID      domain.ThreadID
	MessageID     domain.MessageID
	Options       RemoteTurnWaitOptions
}

type peerWaitForSentMessageRequest struct {
	ThreadID  domain.ThreadID  `json:"ThreadID"`
	MessageID domain.MessageID `json:"MessageID"`
}

type peerWaitForSentMessageResult struct {
	First  domain.Run              `json:"First"`
	Second domain.ThreadProjection `json:"Second"`
}

func ClassifyPeerRPCError(status int, err error) (transient bool, reachedPeer bool) {
	if err == nil {
		return false, true
	}
	if errors.Is(err, context.Canceled) || isTLSError(err) {
		return false, false
	}
	switch status {
	case 0:
		return isTransientPeerTransportError(err), false
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true, false
	case http.StatusOK:
		if isTransientPeerTransportError(err) {
			return true, true
		}
		return false, true
	default:
		return false, true
	}
}

func WaitRemoteTurn(
	ctx context.Context,
	opts RemoteTurnWaitOptions,
	attemptFn func(context.Context) RemoteTurnAttempt,
) (RemoteTurnWaitResult, error) {
	maxRounds := opts.MaxLostReadRounds
	if maxRounds <= 0 {
		maxRounds = DefaultRemoteTurnLostReadRounds
	}
	baseBackoff := opts.RetryBaseBackoff
	if baseBackoff <= 0 {
		baseBackoff = defaultRemoteTurnRetryBackoff
	}
	maxBackoff := opts.RetryMaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultRemoteTurnMaxBackoff
	}

	lostReads := 0
	reachedPeer := false
	delay := baseBackoff

	for {
		attempt := attemptFn(ctx)
		if attempt.Done && attempt.Err == nil {
			return RemoteTurnWaitResult{
				Status:         RemoteTurnStatusCompleted,
				Run:            attempt.Run,
				Thread:         attempt.Thread,
				ReachedPeer:    true,
				LostReadRounds: lostReads,
			}, nil
		}
		if ctx.Err() != nil {
			return RemoteTurnWaitResult{
				Status:         RemoteTurnStatusUnreadable,
				ReachedPeer:    reachedPeer || attempt.ReachedPeer,
				LostReadRounds: lostReads,
				Err:            ctx.Err(),
			}, ctx.Err()
		}

		transient, errReachedPeer := ClassifyPeerRPCError(attempt.StatusCode, attempt.Err)
		attemptReached := attempt.ReachedPeer || errReachedPeer
		if !transient {
			return RemoteTurnWaitResult{
				Status:         RemoteTurnStatusFailed,
				Run:            attempt.Run,
				Thread:         attempt.Thread,
				ReachedPeer:    reachedPeer || attemptReached,
				LostReadRounds: lostReads,
				Err:            attempt.Err,
			}, attempt.Err
		}

		if attemptReached {
			reachedPeer = true
			lostReads = 0
			delay = baseBackoff
		}
		lostReads++
		if lostReads >= maxRounds {
			return RemoteTurnWaitResult{
				Status:         RemoteTurnStatusUnreadable,
				ReachedPeer:    reachedPeer,
				LostReadRounds: lostReads,
				Err:            attempt.Err,
			}, nil
		}
		if waitErr := waitWithContext(ctx, delay); waitErr != nil {
			return RemoteTurnWaitResult{
				Status:         RemoteTurnStatusUnreadable,
				ReachedPeer:    reachedPeer,
				LostReadRounds: lostReads,
				Err:            waitErr,
			}, waitErr
		}
		delay = nextPeerRetryBackoff(delay, maxBackoff)
	}
}

func (a *App) WaitPeerTurn(ctx context.Context, req PeerTurnWaitInput) (RemoteTurnWaitResult, error) {
	targetID := strings.TrimSpace(string(req.EnvironmentID))
	if targetID == "" {
		return RemoteTurnWaitResult{}, fmt.Errorf("target environmentId is required")
	}
	if req.ThreadID == "" {
		return RemoteTurnWaitResult{}, fmt.Errorf("threadId is required")
	}
	link, found, err := a.store.PeerLinks().Resolve(ctx, targetID)
	if err != nil {
		return RemoteTurnWaitResult{}, err
	}
	if !found {
		return RemoteTurnWaitResult{}, fmt.Errorf("linked peer environment %q not found", targetID)
	}
	token, err := a.loadPeerToken(ctx, link)
	if err != nil {
		return RemoteTurnWaitResult{}, err
	}
	hc := newPeerHTTPClient(link.TLSFingerprint, link.InsecureSkipVerify)
	defer hc.CloseIdleConnections()

	activeURL := strings.TrimSpace(link.ActiveURL)
	if activeURL == "" {
		urls := orderedProbeURLs(link)
		if len(urls) == 0 {
			return RemoteTurnWaitResult{}, fmt.Errorf("peer %q has no candidate URLs", link.Name)
		}
		activeURL = urls[0]
	}

	return WaitRemoteTurn(ctx, req.Options, func(callCtx context.Context) RemoteTurnAttempt {
		target := activeURL
		var (
			run    domain.Run
			thread *domain.ThreadProjection
			status int
			rpcErr error
		)
		if req.MessageID != "" {
			var pair peerWaitForSentMessageResult
			pair, status, rpcErr = callPeerRPC[peerWaitForSentMessageRequest, peerWaitForSentMessageResult](
				callCtx, hc, target, token, "WaitForSentMessage",
				peerWaitForSentMessageRequest{ThreadID: req.ThreadID, MessageID: req.MessageID},
			)
			if rpcErr == nil {
				proj := pair.Second
				run = pair.First
				thread = &proj
			}
		} else {
			_, status, rpcErr = callPeerRPC[domain.ThreadID, struct{}](
				callCtx, hc, target, token, "WaitThread", req.ThreadID,
			)
		}
		if rpcErr == nil {
			return RemoteTurnAttempt{
				Done:        true,
				ReachedPeer: true,
				StatusCode:  status,
				Run:         run,
				Thread:      thread,
			}
		}
		if status == 0 && callCtx.Err() == nil {
			remaining := slices.DeleteFunc(orderedProbeURLs(link), func(u string) bool { return u == target })
			if len(remaining) > 0 {
				if fallbackURL, info, probeErr := probeCandidateURLs(callCtx, remaining, token, link.TLSFingerprint, link.InsecureSkipVerify); probeErr == nil {
					activeURL = fallbackURL
					now := time.Now().UTC()
					_ = a.store.PeerLinks().UpdateProbeState(
						callCtx, link.Name, info.EnvironmentID, info.EnvironmentLabel, fallbackURL, info.GrantedScope, info.TokenID,
						domain.PeerLinkStatusConnected, now, "",
					)
				}
			}
		}
		return RemoteTurnAttempt{
			Done:        false,
			ReachedPeer: status == http.StatusOK,
			StatusCode:  status,
			Err:         rpcErr,
		}
	})
}
