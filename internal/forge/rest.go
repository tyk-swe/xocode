package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	restTimeout             = 30 * time.Second
	maxResponseBytes        = 32 << 20
	defaultRateLimitBackoff = 60 * time.Second
)

var ErrUnsupported = errors.New("not supported by this host")

type RateLimitError struct {
	Kind       Kind
	Host       string
	RetryAfter time.Duration
	ResetAt    time.Time
	Message    string
}

func (e *RateLimitError) Error() string {
	return e.Message
}

type HTTPStatusError struct {
	Kind       Kind
	Method     string
	Path       string
	StatusCode int
	Status     string
	Detail     string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("%s %s: %s API returned %s: %s", e.Method, e.Path, e.Kind.Name(), e.Status, e.Detail)
}

type rateLimiter struct {
	mu    sync.Mutex
	until map[string]time.Time
	now   func() time.Time
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{
		until: map[string]time.Time{},
		now:   func() time.Time { return time.Now().UTC() },
	}
}

func (l *rateLimiter) check(kind Kind, host string) *RateLimitError {
	if l == nil || host == "" {
		return nil
	}
	key := strings.ToLower(host)
	now := l.now()
	l.mu.Lock()
	resetAt, ok := l.until[key]
	if ok && !now.Before(resetAt) {
		delete(l.until, key)
		ok = false
	}
	l.mu.Unlock()
	if !ok {
		return nil
	}
	wait := resetAt.Sub(now)
	return &RateLimitError{
		Kind:       kind,
		Host:       host,
		RetryAfter: wait,
		ResetAt:    resetAt,
		Message:    fmt.Sprintf("%s API rate-limited on %s; retry after %s", kind.Name(), host, wait.Round(time.Second)),
	}
}

func (l *rateLimiter) record(host string, resetAt time.Time) {
	if l == nil || host == "" {
		return
	}
	key := strings.ToLower(host)
	l.mu.Lock()
	if prev, ok := l.until[key]; !ok || resetAt.After(prev) {
		l.until[key] = resetAt
	}
	l.mu.Unlock()
}

func parseRetryAfter(header string, now time.Time) time.Duration {
	raw := strings.TrimSpace(header)
	if raw == "" {
		return defaultRateLimitBackoff
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return defaultRateLimitBackoff
		}
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(raw); err == nil {
		if d := at.Sub(now); d > 0 {
			return d
		}
	}
	return defaultRateLimitBackoff
}

func unsupported(kind Kind, what string) error {
	return fmt.Errorf("%s does not support %s: %w", kind.Name(), what, ErrUnsupported)
}

type restAPI struct {
	http          *http.Client
	base          string
	authorize     func(*http.Request)
	kind          Kind
	limiter       *rateLimiter
	trustedOrigin string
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
	if a.trustedOrigin != "" {
		runCtx = withTrustedOrigin(runCtx, a.trustedOrigin)
	}
	req, err := http.NewRequestWithContext(runCtx, method, a.base+path, body)
	if err != nil {
		return restResponse{}, err
	}
	if method == http.MethodGet {
		if rl := a.limiter.check(a.kind, req.URL.Host); rl != nil {
			return restResponse{}, rl
		}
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
	if resp.StatusCode == http.StatusTooManyRequests {
		now := time.Now().UTC()
		if a.limiter != nil && a.limiter.now != nil {
			now = a.limiter.now()
		}
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), now)
		resetAt := now.Add(retryAfter)
		a.limiter.record(req.URL.Host, resetAt)
		return restResponse{}, &RateLimitError{
			Kind:       a.kind,
			Host:       req.URL.Host,
			RetryAfter: retryAfter,
			ResetAt:    resetAt,
			Message:    fmt.Sprintf("%s %s: %s API returned %s: %s", method, path, a.kind.Name(), resp.Status, errorDetail(raw)),
		}
	}
	if resp.StatusCode >= 300 {
		return restResponse{}, &HTTPStatusError{
			Kind:       a.kind,
			Method:     method,
			Path:       path,
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Detail:     errorDetail(raw),
		}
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
