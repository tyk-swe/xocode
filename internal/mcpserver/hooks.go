package mcpserver

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/workflow"
)

const (
	hookPathPrefix   = "/hooks/"
	maxHookBodyBytes = 1 << 20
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
	tokens  map[hookAddress]string
	targets map[string]hookAddress
}

func newHookStore() *hookStore {
	return &hookStore{tokens: map[hookAddress]string{}, targets: map[string]hookAddress{}}
}

func (h *hookStore) configure(baseURL string) {
	h.mu.Lock()
	h.baseURL = baseURL
	h.mu.Unlock()
}

func (h *hookStore) clear() {
	h.mu.Lock()
	h.baseURL = ""
	clear(h.tokens)
	clear(h.targets)
	h.mu.Unlock()
}

func (h *hookStore) publish(address hookAddress) (workflowHook, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.baseURL == "" {
		return workflowHook{}, false
	}
	token := cmp.Or(h.tokens[address], rand.Text())
	h.tokens[address] = token
	h.targets[token] = address
	path := hookPathPrefix + token
	return workflowHook{Workflow: address.workflow, Name: address.name, Path: path, URL: h.baseURL + path}, true
}

func (h *hookStore) target(token string) (hookAddress, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	address, ok := h.targets[token]
	return address, ok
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
	address, known := e.hooks.target(r.PathValue("token"))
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
	run, err := e.backend.Workflows.StartInBackground(r.Context(), def, project.ID, project.WorkspaceRoot, hookInput(r, body))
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
