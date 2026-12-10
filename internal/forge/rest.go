package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	restTimeout      = 30 * time.Second
	maxResponseBytes = 32 << 20
)

var ErrUnsupported = errors.New("not supported by this host")

func unsupported(kind Kind, what string) error {
	return fmt.Errorf("%s does not support %s: %w", kind.Name(), what, ErrUnsupported)
}

type restAPI struct {
	http      *http.Client
	base      string
	authorize func(*http.Request)
	kind      Kind
}

type restResponse struct {
	body   []byte
	header http.Header
}

func getJSON[T any](ctx context.Context, api restAPI, path string) (T, error) {
	var out T
	_, err := api.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func (a restAPI) do(ctx context.Context, method, path string, in, out any) (restResponse, error) {
	return a.send(ctx, method, path, "application/json", in, out)
}

func (a restAPI) send(ctx context.Context, method, path, contentType string, in, out any) (restResponse, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return restResponse{}, err
		}
		body = bytes.NewReader(raw)
	}
	runCtx, cancel := context.WithTimeout(ctx, restTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(runCtx, method, a.base+path, body)
	if err != nil {
		return restResponse{}, err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", contentType)
	}
	a.authorize(req)
	resp, err := a.http.Do(req)
	if err != nil {
		return restResponse{}, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return restResponse{}, fmt.Errorf("%s %s: %w", method, path, err)
	}
	if len(raw) > maxResponseBytes {
		return restResponse{}, fmt.Errorf("%s %s: response is larger than %d MiB", method, path, maxResponseBytes>>20)
	}
	if resp.StatusCode >= 300 {
		return restResponse{}, fmt.Errorf("%s %s: %s API returned %s: %s", method, path, a.kind.Name(), resp.Status, errorDetail(raw))
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return restResponse{}, fmt.Errorf("%s %s: parse response: %w", method, path, err)
		}
	}
	return restResponse{body: raw, header: resp.Header}, nil
}

func errorDetail(raw []byte) string {
	var shaped struct {
		Message  any    `json:"message"`
		Error    any    `json:"error"`
		Detail   string `json:"error_description"`
		Messages any    `json:"errorMessages"`
		Errors   any    `json:"errors"`
	}
	if json.Unmarshal(raw, &shaped) == nil {
		for _, v := range []any{shaped.Message, shaped.Error, shaped.Detail, shaped.Messages, shaped.Errors} {
			if s := flattenMessage(v); s != "" {
				return s
			}
		}
	}
	text := strings.TrimSpace(string(raw))
	if len(text) > 300 {
		text = text[:300] + "..."
	}
	return text
}

func flattenMessage(v any) string {
	switch m := v.(type) {
	case string:
		return m
	case map[string]any:
		if s, ok := m["message"].(string); ok {
			return s
		}
		if len(m) == 0 {
			return ""
		}
		raw, _ := json.Marshal(m)
		return string(raw)
	case []any:
		parts := make([]string, 0, len(m))
		for _, item := range m {
			if s := flattenMessage(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "; ")
	default:
		return ""
	}
}
