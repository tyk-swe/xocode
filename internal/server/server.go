package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/store"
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
	held, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, app.ErrHomeInUse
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

	versionPrefix := fmt.Sprintf("/v%d", rpc.Version)
	mux := http.NewServeMux()
	routes(mux, s.App, ctx)
	mux.HandleFunc("POST /status", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK); s.cancel() })
	mux.HandleFunc("POST /events", events(s.App))
	mux.HandleFunc("POST /peer/{peer}/{path...}", func(w http.ResponseWriter, r *http.Request) {
		if authTokenIDFromContext(r.Context()) != "" {
			http.Error(w, "peer proxy is only available to local clients", http.StatusForbidden)
			return
		}
		path := r.PathValue("path")
		requiredScope := requiredScopeForMethod(path)
		if path == string(rpc.PeerMCPCall) {
			requiredScope = config.PairingScopeFullAccess
		}
		s.App.ProxyPeerHTTP(r.Context(), r.PathValue("peer"), path, requiredScope, r, w)
	})
	handler := http.StripPrefix(versionPrefix, mux)
	var active sync.WaitGroup
	h := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       time.Minute,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			reqCtx := withAuthTokenID(withAuthScope(r.Context(), scope), tokenID)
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
	f, err := os.CreateTemp(filepath.Dir(path), "server-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := errors.Join(json.NewEncoder(f).Encode(e), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func handle[I, O any](mux *http.ServeMux, method rpc.Method[I, O], fn func(context.Context, I) (O, error)) {
	mux.HandleFunc("POST /"+string(method), func(w http.ResponseWriter, r *http.Request) {
		var in I
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		if err := decoder.Decode(&in); err != nil {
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
			case errors.Is(err, orchestrator.ErrWorkspaceMissing):
				result.Code = "workspace_missing"
			case errors.Is(err, orchestrator.ErrProjectRelocateConflict):
				result.Code = "project_relocate_conflict"
			case errors.Is(err, os.ErrExist):
				result.Code = "already_exists"
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(result); err != nil && r.Context().Err() == nil {
			log.Print("response interrupted for ", method)
		}
	})
}

func events(a *app.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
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
			return enc.Encode(rpc.Frame{Sequence: sequence, DurableSequence: durableSeq, StateVersion: frameState, Event: event}) == nil && controller.Flush() == nil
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
		proj, found, err := a.GetThread(ctx, item.threadID)
		if err != nil {
			return false, true
		}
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
