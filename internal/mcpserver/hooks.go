package mcpserver

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

const (
	hookPathPrefix       = "/hooks/"
	maxHookBodyBytes     = 1 << 20
	maxHookRunsPerMinute = 60
	hookRateWindow       = time.Minute
)

type hookAddress struct {
	project  domain.ProjectID
	workflow string
	name     string
}

type workflowHook struct {
	Workflow string `json:"workflow"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	URL      string `json:"url"`
}

type hookStore struct {
	mu      sync.Mutex
	baseURL string
	store   *store.WorkflowStore
	clock   func() time.Time
	tokens  map[hookAddress]string
	targets map[string]hookAddress
	hits    map[hookAddress][]time.Time
}

func newHookStore(clock func() time.Time) *hookStore {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &hookStore{
		clock:   clock,
		tokens:  map[hookAddress]string{},
		targets: map[string]hookAddress{},
		hits:    map[hookAddress][]time.Time{},
	}
}

func (h *hookStore) configure(baseURL string, wfStore *store.WorkflowStore) {
	h.mu.Lock()
	h.baseURL = baseURL
	h.store = wfStore
	h.mu.Unlock()
}

func (h *hookStore) clear() {
	h.mu.Lock()
	h.baseURL = ""
	h.store = nil
	clear(h.tokens)
	clear(h.targets)
	clear(h.hits)
	h.mu.Unlock()
}

func (h *hookStore) publish(address hookAddress) (workflowHook, bool) {
	h.mu.Lock()
	baseURL := h.baseURL
	wfStore := h.store
	now := h.clock()
	h.mu.Unlock()
	if baseURL == "" {
		return workflowHook{}, false
	}

	var token string
	if wfStore != nil {
		var err error
		token, err = wfStore.GetOrCreateHookToken(context.Background(), address.project, address.workflow, address.name, rand.Text(), now)
		if err != nil {
			return workflowHook{}, false
		}
	} else {
		h.mu.Lock()
		token = cmp.Or(h.tokens[address], rand.Text())
		h.tokens[address] = token
		h.targets[token] = address
		h.mu.Unlock()
	}

	path := hookPathPrefix + token
	return workflowHook{Workflow: address.workflow, Name: address.name, Path: path, URL: baseURL + path}, true
}

func (h *hookStore) target(ctx context.Context, token string) (hookAddress, bool) {
	h.mu.Lock()
	wfStore := h.store
	if wfStore == nil {
		address, ok := h.targets[token]
		h.mu.Unlock()
		return address, ok
	}
	h.mu.Unlock()

	rec, ok, err := wfStore.LookupHookByToken(ctx, token)
	if err != nil || !ok {
		return hookAddress{}, false
	}
	return hookAddress{project: rec.ProjectID, workflow: rec.WorkflowName, name: rec.HookName}, true
}

func (h *hookStore) allow(address hookAddress) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock()
	cutoff := now.Add(-hookRateWindow)
	prev := h.hits[address]
	kept := prev[:0]
	for _, ts := range prev {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= maxHookRunsPerMinute {
		h.hits[address] = kept
		return false
	}
	h.hits[address] = append(kept, now)
	return true
}

type hookEndpoint struct {
	backend Backend
	hooks   *hookStore
}

type hookReply struct {
	RunID domain.WorkflowRunID `json:"runId,omitempty"`
	Error string               `json:"error,omitempty"`
}

func (e hookEndpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status, reply := e.deliver(w, r)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(reply)
}

func (e hookEndpoint) deliver(w http.ResponseWriter, r *http.Request) (int, hookReply) {
	address, known := e.hooks.target(r.Context(), r.PathValue("token"))
	if !known {
		return http.StatusNotFound, hookReply{Error: "hook not found"}
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxHookBodyBytes))
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		return http.StatusRequestEntityTooLarge, hookReply{Error: "the request body is larger than 1 MiB"}
	}
	if err != nil {
		return http.StatusBadRequest, hookReply{Error: "read the request body: " + err.Error()}
	}
	project, def, found, err := e.find(r.Context(), address)
	if err != nil {
		return http.StatusInternalServerError, hookReply{Error: err.Error()}
	}
	if !found {
		return http.StatusNotFound, hookReply{Error: "hook not found"}
	}
	if !e.hooks.allow(address) {
		return http.StatusTooManyRequests, hookReply{Error: fmt.Sprintf("hook rate limit exceeded (%d runs per minute)", maxHookRunsPerMinute)}
	}
	dedupeKey := hookDedupeKey(address.name, r.Header)
	run, err := e.backend.Workflows.StartInBackground(r.Context(), def, project.ID, project.WorkspaceRoot, hookInput(r, body), dedupeKey)
	switch {
	case errors.Is(err, workflow.ErrInvalidInput):
		return http.StatusBadRequest, hookReply{Error: err.Error()}
	case errors.Is(err, workflow.ErrConcurrencyLimit):
		return http.StatusTooManyRequests, hookReply{Error: err.Error()}
	case err != nil:
		return http.StatusInternalServerError, hookReply{Error: err.Error()}
	}
	return http.StatusAccepted, hookReply{RunID: run.ID}
}

func hookDedupeKey(hookName string, header http.Header) string {
	for _, key := range []string{"X-GitHub-Delivery", "X-GitLab-Event-UUID", "X-Webhook-Id", "X-Request-Id", "Idempotency-Key"} {
		if id := strings.TrimSpace(header.Get(key)); id != "" {
			return fmt.Sprintf("hook:%s:%s", hookName, id)
		}
	}
	return ""
}

func (e hookEndpoint) find(ctx context.Context, address hookAddress) (domain.Project, workflow.Definition, bool, error) {
	project, ok, err := e.backend.Store.Projects().Get(ctx, address.project, false)
	if err != nil || !ok {
		return domain.Project{}, workflow.Definition{}, false, err
	}
	def, found, err := workflow.FindByName(e.backend.homeDir(), project.WorkspaceRoot, address.workflow)
	if err != nil || !found || !slices.Contains(def.Hooks, address.name) {
		return domain.Project{}, workflow.Definition{}, false, err
	}
	return project, def, true, nil
}

func hookInput(r *http.Request, body []byte) map[string]any {
	headers := make(map[string]string, len(r.Header))
	for name, values := range r.Header {
		headers[strings.ToLower(name)] = strings.Join(values, ", ")
	}
	return map[string]any{"headers": headers, "query": r.URL.RawQuery, "body": string(body)}
}

func (s *Server) PublishHook(project domain.ProjectID, name, hook string) (string, bool) {
	link, ok := s.hooks.publish(hookAddress{project: project, workflow: name, name: hook})
	return link.URL, ok
}
