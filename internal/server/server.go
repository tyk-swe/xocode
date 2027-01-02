package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/scheduler"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/trace"
	"github.com/tyk-swe/xocode/internal/tui"
)

const maxEventReplayWindow = 200

type ListenConfig struct {
	Host                    string
	Port                    int
	TLSCertFile             string
	TLSKeyFile              string
	AllowedOrigins          []string
	RequireTLS              bool
	TailscaleServe          bool
	TailscaleServePort      int
	TailscaleResolver       TailscaleResolver
	TailscaleRunner         TailscaleRunner
	TailscaleTCPProbe       TailscaleTCPProbe
	TailscaleHTTPClient     *http.Client
	TailscaleRepairInterval time.Duration
}

type Server struct {
	App      *app.App
	endpoint rpc.Endpoint
	done     chan struct{}
	cancel   context.CancelFunc
	err      error
}

func (s *Server) Endpoint() rpc.Endpoint { return s.endpoint }

func (s *Server) Wait() error { <-s.done; return s.err }

func (s *Server) Close() error { s.cancel(); return s.Wait() }

func Start(parent context.Context, home string, opts ...app.Option) (*Server, error) {
	return StartWithConfig(parent, home, ListenConfig{}, opts...)
}

func StartWithConfig(parent context.Context, home string, listenCfg ListenConfig, opts ...app.Option) (*Server, error) {
	if _, err := service.ApplyEnv(home); err != nil {
		return nil, fmt.Errorf("load service.env: %w", err)
	}
	path := rpc.RunPath(home, "server.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	lock := flock.New(rpc.RunPath(home, "server.lock"))
	lockWait, stopLockWait := context.WithTimeout(parent, time.Second)
	defer stopLockWait()
	if _, err := lock.TryLockContext(lockWait, 25*time.Millisecond); errors.Is(err, context.DeadlineExceeded) {
		return nil, app.ErrHomeInUse
	} else if err != nil {
		return nil, err
	}
	if removed := config.SweepAbandonedTempFiles(home, time.Now().Add(-config.AbandonedTempFileAge)); removed > 0 {
		log.Printf("removed %d abandoned temp files from %s", removed, home)
	}
	ctx, cancel := context.WithCancel(parent)
	a, err := app.Open(ctx, append(opts, app.WithHomeDir(home))...)
	if err != nil {
		cancel()
		return nil, errors.Join(err, lock.Unlock())
	}
	s := &Server{App: a, cancel: cancel, done: make(chan struct{})}
	if err := s.listen(ctx, home, path, lock, listenCfg); err != nil {
		cancel()
		return nil, errors.Join(err, a.Close(context.Background()), lock.Unlock())
	}
	return s, nil
}

func (s *Server) listen(ctx context.Context, home, path string, lock *flock.Flock, listenCfg ListenConfig) error {
	srvCfg := s.App.Config().Server
	rawHost := cmp.Or(strings.TrimSpace(listenCfg.Host), srvCfg.EffectiveHost())
	port := listenCfg.Port
	if port == 0 {
		port = srvCfg.Port
	}
	certFile := cmp.Or(strings.TrimSpace(listenCfg.TLSCertFile), strings.TrimSpace(srvCfg.TLSCertFile))
	keyFile := cmp.Or(strings.TrimSpace(listenCfg.TLSKeyFile), strings.TrimSpace(srvCfg.TLSKeyFile))
	allowedOrigins := listenCfg.AllowedOrigins
	if len(allowedOrigins) == 0 {
		allowedOrigins = srvCfg.AllowedOrigins
	}

	tailscaleServe := listenCfg.TailscaleServe || srvCfg.TailscaleServe
	tailscaleServePort := listenCfg.TailscaleServePort
	if tailscaleServePort == 0 {
		tailscaleServePort = srvCfg.TailscaleServePort
	}
	if tailscaleServePort == 0 {
		tailscaleServePort = defaultTailscaleServePort
	}
	if tailscaleServe && (tailscaleServePort < 1 || tailscaleServePort > 65535) {
		return fmt.Errorf("invalid tailscale serve port %d: expected 1..65535", tailscaleServePort)
	}

	policy := s.App.Config().ManagedPolicy
	if tailscaleServe && !policy.AllowsRemoteServer() {
		return fmt.Errorf("%w: managed Tailscale Serve is disallowed by managed policy (server.allow_remote = false)", config.ErrPolicyViolation)
	}
	if !tailscaleServe && !policy.AllowsRemoteServer() && (strings.EqualFold(rawHost, "lan") || strings.EqualFold(rawHost, "tailscale")) {
		return fmt.Errorf("%w: server.host %q is disallowed by managed policy (server.allow_remote = false)", config.ErrPolicyViolation, rawHost)
	}

	var (
		bindHost      string
		advertiseHost string
		tailscaleDNS  string
		err           error
	)
	if tailscaleServe {
		bindHost = "127.0.0.1"
		advertiseHost = "127.0.0.1"
	} else {
		bindHost, advertiseHost, tailscaleDNS, err = resolveBindHost(ctx, rawHost, listenCfg.TailscaleResolver)
		if err != nil {
			return err
		}
	}
	remoteMode := tailscaleServe || !isLoopbackHost(bindHost) || tailscaleDNS != ""
	if remoteMode && !policy.AllowsRemoteServer() {
		return fmt.Errorf("%w: server.host %q resolves to non-loopback address %q which is disallowed by managed policy (server.allow_remote = false)", config.ErrPolicyViolation, rawHost, bindHost)
	}
	useTLS := !tailscaleServe && (remoteMode || listenCfg.RequireTLS || certFile != "" || keyFile != "")

	network := "tcp"
	if ip := net.ParseIP(bindHost); ip != nil && ip.To4() != nil {
		network = "tcp4"
	}
	rawListener, err := net.Listen(network, net.JoinHostPort(bindHost, strconv.Itoa(port)))
	if err != nil {
		return err
	}

	listener := rawListener
	scheme := "http"
	var tlsFingerprint string
	if useTLS {
		tlsCfg, fp, tlsErr := loadOrCreateTLSConfig(ctx, home, certFile, keyFile, bindHost, advertiseHost, tailscaleDNS)
		if tlsErr != nil {
			_ = rawListener.Close()
			return tlsErr
		}
		listener = tls.NewListener(rawListener, tlsCfg)
		scheme = "https"
		tlsFingerprint = fp
	}

	endpoint := rpc.Endpoint{
		Host:           advertiseHost,
		Scheme:         scheme,
		Port:           rawListener.Addr().(*net.TCPAddr).Port,
		Token:          rand.Text(),
		PID:            os.Getpid(),
		Version:        rpc.Version,
		TLSFingerprint: tlsFingerprint,
	}
	s.endpoint = endpoint
	s.App.SetWebhookBaseURL(webhookBaseURL(endpoint))

	versionPrefix := fmt.Sprintf("/v%d", rpc.Version)
	webhookMux := http.NewServeMux()
	webhookHandler := s.handleWebhook(ctx)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch} {
		webhookMux.HandleFunc(method+" /api/hooks/{hookId}/{token}", webhookHandler)
	}
	mux := http.NewServeMux()
	routes(mux, s.App, ctx)
	mux.HandleFunc("POST /status", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK); s.cancel() })
	mux.HandleFunc("POST /events", events(s.App))
	mux.HandleFunc("POST /peer/{peer}/{path...}", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now().UTC()
		peer := r.PathValue("peer")
		subPath := r.PathValue("path")
		rec := &statusResponseWriter{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			recorder := traceRecorderFromContext(r.Context())
			if recorder == nil {
				return
			}
			isStream := subPath == "events" || strings.HasSuffix(subPath, "/events") || strings.Contains(rec.Header().Get("Content-Type"), "ndjson")
			status := trace.StatusOK
			level := trace.LevelInfo
			errCode := ""
			cause := ""
			if rec.status >= http.StatusBadRequest {
				status = trace.StatusError
				level = trace.LevelError
				errCode = fmt.Sprintf("http_%d", rec.status)
				cause = strings.TrimSpace(rec.errBody)
				if cause == "" {
					cause = http.StatusText(rec.status)
				}
			}
			recorder.Record(trace.Record{
				Name:       "POST /peer/" + subPath,
				Kind:       "rpc",
				StartTime:  start,
				DurationMs: float64(time.Since(start)) / float64(time.Millisecond),
				Status:     status,
				Level:      level,
				ErrorCode:  errCode,
				Cause:      cause,
				Streaming:  isStream,
				Attributes: map[string]string{
					"peer": peer,
				},
			})
		}()
		if authTokenIDFromContext(r.Context()) != "" {
			http.Error(rec, "peer proxy is only available to local clients", http.StatusForbidden)
			return
		}
		requiredScope := requiredScopeForMethod(subPath)
		if subPath == string(rpc.PeerMCPCall) {
			requiredScope = config.PairingScopeFullAccess
		}
		s.App.ProxyPeerHTTP(r.Context(), peer, subPath, requiredScope, r, rec)
	})
	handler := http.StripPrefix(versionPrefix, mux)
	var active sync.WaitGroup
	h := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       time.Minute,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/hooks/") {
				active.Add(1)
				defer active.Done()
				r.Header.Del("Cookie")
				webhookMux.ServeHTTP(w, r)
				return
			}
			cfg := s.App.Config()
			origins := allowedOrigins
			if len(origins) == 0 {
				origins = cfg.Server.AllowedOrigins
			}
			status, msg, scope, tokenID := authorizeRequest(r, endpoint.Token, cfg.PairingTokens, origins, remoteMode, cfg.ManagedPolicy.AllowsPairing(), versionPrefix)
			if status != http.StatusOK {
				http.Error(w, msg, status)
				return
			}
			active.Add(1)
			defer active.Done()
			reqCtx := withTraceRecorder(withAuthTokenID(withAuthScope(app.WithPairingScope(r.Context(), scope), scope), tokenID), s.App.TraceRecorder())
			handler.ServeHTTP(w, r.WithContext(reqCtx))
		}),
	}
	stopped := make(chan error, 1)
	go func() { stopped <- h.Serve(listener) }()

	var tsManager *tailscaleServeManager
	if tailscaleServe {
		tsManager = newTailscaleServeManager(tailscaleServeOptions{
			Runner:         listenCfg.TailscaleRunner,
			ProbeTCP:       listenCfg.TailscaleTCPProbe,
			HTTPClient:     listenCfg.TailscaleHTTPClient,
			ServePort:      tailscaleServePort,
			MountPath:      defaultTailscaleServeMountPath,
			LocalPort:      endpoint.Port,
			RepairInterval: listenCfg.TailscaleRepairInterval,
		})
		publicURL, tsErr := tsManager.Enable(ctx)
		if tsErr != nil {
			_ = h.Close()
			<-stopped
			return tsErr
		}
		if probeErr := tsManager.ProbeHTTPS(ctx, endpoint.Token, s.App.Config().EnvironmentID, allowedOrigins); probeErr != nil {
			rollbackCtx, rollbackStop := context.WithTimeout(context.Background(), 3*time.Second)
			_ = tsManager.Teardown(rollbackCtx)
			rollbackStop()
			_ = h.Close()
			<-stopped
			return probeErr
		}
		endpoint.PublicURL = publicURL
		s.endpoint = endpoint
		s.App.SetTailscaleServeStatusProvider(tsManager.StatusSnapshot)
		s.App.SetWebhookBaseURL(webhookBaseURL(endpoint))
	}

	if err := publish(path, endpoint); err != nil {
		if tsManager != nil {
			rollbackCtx, rollbackStop := context.WithTimeout(context.Background(), 3*time.Second)
			_ = tsManager.Teardown(rollbackCtx)
			rollbackStop()
		}
		_ = h.Close()
		<-stopped
		return err
	}

	var repairDone chan struct{}
	if tsManager != nil {
		repairDone = make(chan struct{})
		go func() {
			defer close(repairDone)
			tsManager.RunRepairLoop(ctx)
		}()
	}

	go func() {
		defer close(s.done)
		select {
		case <-ctx.Done():
		case err := <-stopped:
			s.err = err
			s.cancel()
		}
		shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if repairDone != nil {
			select {
			case <-repairDone:
			case <-shutdown.Done():
			}
		}
		if tsManager != nil {
			teardownCtx, teardownStop := context.WithTimeout(shutdown, 3*time.Second)
			if err := tsManager.Teardown(teardownCtx); err != nil {
				log.Printf("tailscale serve teardown warning: %v", err)
			}
			teardownStop()
		}
		if err := h.Shutdown(shutdown); err != nil {
			_ = h.Close()
		}
		active.Wait()
		s.err = errors.Join(s.err, s.App.Close(shutdown), os.Remove(path), lock.Unlock())
	}()
	return nil
}

func publish(path string, e rpc.Endpoint) error {
	f, err := os.CreateTemp(filepath.Dir(path), config.ServerTempPattern)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := errors.Join(json.NewEncoder(f).Encode(e), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func webhookBaseURL(ep rpc.Endpoint) string {
	if ep.PublicURL != "" {
		return strings.TrimRight(ep.PublicURL, "/")
	}
	return fmt.Sprintf("%s://%s", ep.Scheme, net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port)))
}

func (s *Server) handleWebhook(lifetime context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("Cookie")
		hookID := r.PathValue("hookId")
		token := r.PathValue("token")

		var body []byte
		bodyTooLarge := false
		if r.Body != nil {
			if r.ContentLength > scheduler.MaxWebhookBodyBytes {
				bodyTooLarge = true
			} else {
				limited := io.LimitReader(r.Body, scheduler.MaxWebhookBodyBytes+1)
				readBytes, err := io.ReadAll(limited)
				if err != nil {
					writeWebhookJSON(w, http.StatusBadRequest, scheduler.WebhookOutcome{
						Status: domain.WebhookDeliveryRejected,
						Error:  "failed to read request body",
					})
					return
				}
				if len(readBytes) > scheduler.MaxWebhookBodyBytes {
					bodyTooLarge = true
				} else {
					body = readBytes
				}
			}
		}

		outcome := s.App.HandleWebhook(lifetime, scheduler.WebhookInput{
			HookID:       hookID,
			Token:        token,
			Method:       r.Method,
			Headers:      r.Header,
			Query:        r.URL.Query(),
			Body:         body,
			BodyTooLarge: bodyTooLarge,
		})
		if outcome.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(outcome.RetryAfter))
		}
		writeWebhookJSON(w, outcome.HTTPStatus, outcome)
	}
}

func writeWebhookJSON(w http.ResponseWriter, status int, outcome scheduler.WebhookOutcome) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(outcome)
}

func handle[I, O any](mux *http.ServeMux, method rpc.Method[I, O], fn func(context.Context, I) (O, error)) {
	mux.HandleFunc("POST /"+string(method), func(w http.ResponseWriter, r *http.Request) {
		start := time.Now().UTC()
		recorder := traceRecorderFromContext(r.Context())
		spanName := "POST /" + string(method)
		var in I
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		if err := decoder.Decode(&in); err != nil {
			if recorder != nil {
				recorder.Record(trace.Record{
					Name:       spanName,
					Kind:       "rpc",
					StartTime:  start,
					DurationMs: float64(time.Since(start)) / float64(time.Millisecond),
					Status:     trace.StatusError,
					Level:      trace.LevelWarn,
					ErrorCode:  "bad_request",
					Cause:      err.Error(),
				})
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ctx := r.Context()
		value, err := fn(ctx, in)
		result := rpc.Response[O]{Value: value}
		if err != nil {
			result.Error = err.Error()
			switch {
			case errors.Is(err, checkpoint.ErrCheckpointNotFound):
				result.Code = "checkpoint_missing"
			case errors.Is(err, checkpoint.ErrSharedWorkspace):
				result.Code = "shared_workspace"
			case errors.Is(err, config.ErrConfigConflict):
				result.Code = "config_conflict"
			case errors.Is(err, config.ErrPolicyViolation):
				result.Code = "policy_violation"
			case errors.Is(err, config.ErrInsufficientScope):
				result.Code = "insufficient_scope"
			case errors.Is(err, orchestrator.ErrWorkspaceMissing):
				result.Code = "workspace_missing"
			case errors.Is(err, orchestrator.ErrInvalidRelocateTarget):
				result.Code = "invalid_relocate_target"
			case errors.Is(err, orchestrator.ErrProjectRelocateConflict):
				result.Code = "project_relocate_conflict"
			case errors.Is(err, orchestrator.ErrSharedCheckoutBusy):
				result.Code = "shared_checkout_busy"
			case errors.Is(err, os.ErrExist):
				result.Code = "already_exists"
			case errors.Is(err, forge.ErrPushHooksApprovalRequired):
				result.Code = "push_hooks_approval_required"
			case errors.Is(err, forge.ErrPRForceSyncRequired):
				result.Code = "pr_force_sync_required"
			}
		}
		w.Header().Set("Content-Type", "application/json")
		encodeErr := json.NewEncoder(w).Encode(result)
		if encodeErr != nil && r.Context().Err() == nil {
			log.Print("response interrupted for ", method)
		}
		if recorder != nil {
			rec := trace.Record{
				Name:       spanName,
				Kind:       "rpc",
				StartTime:  start,
				DurationMs: float64(time.Since(start)) / float64(time.Millisecond),
				Status:     trace.StatusOK,
				Level:      trace.LevelInfo,
			}
			switch {
			case encodeErr != nil:
				rec.Status = trace.StatusInterrupted
				rec.Level = trace.LevelWarn
				rec.Interrupted = true
				rec.ErrorCode = "response_interrupted"
				rec.Cause = encodeErr.Error()
			case err != nil:
				rec.Status = trace.StatusError
				rec.Level = trace.LevelError
				rec.ErrorCode = result.Code
				rec.Cause = err.Error()
			}
			recorder.Record(rec)
		}
	})
}

func events(a *app.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now().UTC()
		recorder := traceRecorderFromContext(r.Context())
		ctx := r.Context()
		var (
			spanStatus  = trace.StatusOK
			spanLevel   = trace.LevelInfo
			spanCause   = ""
			spanCode    = ""
			interrupted bool
		)
		defer func() {
			if recorder == nil {
				return
			}
			recorder.Record(trace.Record{
				Name:        "POST /events",
				Kind:        "rpc",
				StartTime:   start,
				DurationMs:  float64(time.Since(start)) / float64(time.Millisecond),
				Status:      spanStatus,
				Level:       spanLevel,
				ErrorCode:   spanCode,
				Cause:       spanCause,
				Streaming:   true,
				Interrupted: interrupted,
			})
		}()
		var since int64
		if raw := r.URL.Query().Get("since"); raw != "" {
			if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
				since = parsed
			}
		}
		var clientState int64
		if raw := r.URL.Query().Get("state"); raw != "" {
			if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
				clientState = parsed
			}
		}
		ch, unsubscribe, err := a.TUIBackend().Subscribe(ctx)
		if err != nil {
			spanStatus = trace.StatusError
			spanLevel = trace.LevelError
			spanCode = "subscribe_failed"
			spanCause = err.Error()
			http.Error(w, err.Error(), 500)
			return
		}
		defer unsubscribe()
		stateVer := a.StateVersion()
		latestSeq, seqErr := a.Store().Events().LatestSequence(ctx, "")
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set(rpc.StateVersionHeader, strconv.FormatInt(stateVer, 10))
		w.WriteHeader(http.StatusOK)
		enc := json.NewEncoder(w)
		controller := http.NewResponseController(w)
		var sequence uint64
		write := func(event tui.Event, durableSeq int64, frameState int64) bool {
			sequence++
			if durableSeq <= 0 {
				durableSeq = event.DurableSequence
			}
			_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
			if err := enc.Encode(rpc.Frame{Sequence: sequence, DurableSequence: durableSeq, StateVersion: frameState, Event: event}); err != nil {
				if ctx.Err() == nil {
					spanStatus = trace.StatusInterrupted
					spanLevel = trace.LevelWarn
					spanCode = "stream_interrupted"
					spanCause = err.Error()
					interrupted = true
				}
				return false
			}
			if err := controller.Flush(); err != nil {
				if ctx.Err() == nil {
					spanStatus = trace.StatusInterrupted
					spanLevel = trace.LevelWarn
					spanCode = "stream_interrupted"
					spanCause = err.Error()
					interrupted = true
				}
				return false
			}
			return true
		}
		resync := func() bool {
			return write(tui.Event{Type: tui.EventResync, DurableSequence: latestSeq}, latestSeq, stateVer)
		}
		stateMismatch := clientState > 0 && clientState != stateVer
		switch {
		case seqErr != nil || stateMismatch || since <= 0 || since > latestSeq || latestSeq-since > maxEventReplayWindow:
			if !resync() {
				return
			}
		case since == latestSeq:
			if controller.Flush() != nil {
				return
			}
		default:
			replayed, ok := replayMissedEvents(ctx, a, since, latestSeq, func(event tui.Event, durableSeq int64) bool {
				return write(event, durableSeq, 0)
			})
			if !ok {
				return
			}
			if !replayed {
				if !resync() {
					return
				}
			}
		}
		for event := range ch {
			if since > 0 && event.DurableSequence > 0 && event.DurableSequence <= latestSeq {
				continue
			}
			if !write(event, event.DurableSequence, 0) {
				return
			}
		}
	}
}

func replayMissedEvents(
	ctx context.Context,
	a *app.App,
	since int64,
	latestSeq int64,
	write func(tui.Event, int64) bool,
) (replayed bool, ok bool) {
	missed, err := a.Store().Events().Read(ctx, store.EventQuery{
		AfterSequence:   since,
		ThroughSequence: &latestSeq,
		Limit:           maxEventReplayWindow + 1,
	})
	if err != nil || len(missed) > maxEventReplayWindow {
		return false, true
	}
	type threadReplay struct {
		threadID domain.ThreadID
		deleted  bool
		seq      int64
	}
	indexByThread := make(map[domain.ThreadID]int, len(missed))
	ordered := make([]threadReplay, 0, len(missed))
	for _, ev := range missed {
		if ev.Event.ThreadID == "" {
			return false, true
		}
		deleted := ev.Event.Type == domain.EventThreadDeleted
		if idx, exists := indexByThread[ev.Event.ThreadID]; exists {
			ordered[idx].deleted = deleted
			ordered[idx].seq = ev.Sequence
			continue
		}
		indexByThread[ev.Event.ThreadID] = len(ordered)
		ordered = append(ordered, threadReplay{
			threadID: ev.Event.ThreadID,
			deleted:  deleted,
			seq:      ev.Sequence,
		})
	}
	slices.SortFunc(ordered, func(a, b threadReplay) int {
		return cmp.Compare(a.seq, b.seq)
	})
	threadIDs := make([]domain.ThreadID, 0, len(ordered))
	for _, item := range ordered {
		if !item.deleted {
			threadIDs = append(threadIDs, item.threadID)
		}
	}
	var projections map[domain.ThreadID]domain.ThreadProjection
	if len(threadIDs) > 0 {
		projections, err = a.GetThreads(ctx, threadIDs)
		if err != nil {
			return false, true
		}
	}
	for i, item := range ordered {
		seq := item.seq
		if i == len(ordered)-1 && latestSeq > seq {
			seq = latestSeq
		}
		if item.deleted {
			if !write(tui.Event{Type: tui.EventThreadDeleted, ThreadID: item.threadID, DurableSequence: seq}, seq) {
				return false, false
			}
			continue
		}
		proj, found := projections[item.threadID]
		if !found {
			if !write(tui.Event{Type: tui.EventThreadDeleted, ThreadID: item.threadID, DurableSequence: seq}, seq) {
				return false, false
			}
			continue
		}
		sh := domain.BuildThreadShell(proj)
		if !write(tui.Event{Type: tui.EventThreadUpdated, ThreadID: item.threadID, Projection: &proj, Shell: &sh, DurableSequence: seq}, seq) {
			return false, false
		}
	}
	return true, true
}

func diffOptions(stat bool) []checkpoint.DiffOption {
	if stat {
		return []checkpoint.DiffOption{checkpoint.WithStatOnly(true)}
	}
	return nil
}

type traceRecorderKey struct{}

func withTraceRecorder(ctx context.Context, r trace.Recorder) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, traceRecorderKey{}, r)
}

func traceRecorderFromContext(ctx context.Context) trace.Recorder {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(traceRecorderKey{}).(trace.Recorder)
	return r
}

type statusResponseWriter struct {
	http.ResponseWriter
	status  int
	errBody string
}

func (w *statusResponseWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusResponseWriter) Write(p []byte) (int, error) {
	if w.status >= http.StatusBadRequest && len(w.errBody) < 512 {
		rem := 512 - len(w.errBody)
		if len(p) < rem {
			rem = len(p)
		}
		w.errBody += string(p[:rem])
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *statusResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
