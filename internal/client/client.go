package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/workflow"
)

var ErrStopped = errors.New("xocode server is not running")

type Client struct {
	home     string
	http     *http.Client
	mu       sync.RWMutex
	endpoint rpc.Endpoint
}

func Dial(ctx context.Context, home string) (*Client, error) {
	c := &Client{
		home: home,
		http: &http.Client{
			Transport:     &http.Transport{IdleConnTimeout: 30 * time.Second},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if err := c.connect(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Client) connect(ctx context.Context) error {
	data, err := os.ReadFile(rpc.RunPath(c.home, "server.json"))
	if errors.Is(err, os.ErrNotExist) {
		return ErrStopped
	}
	if err != nil {
		return err
	}
	var e rpc.Endpoint
	if err := json.Unmarshal(data, &e); err != nil {
		return err
	}
	if e.Port <= 0 {
		return ErrStopped
	}
	ping, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if e.Version != rpc.Version {
		dialer := net.Dialer{Timeout: 2 * time.Second}
		conn, dialErr := dialer.DialContext(ping, "tcp4", fmt.Sprintf("127.0.0.1:%d", e.Port))
		if dialErr != nil {
			var op *net.OpError
			if errors.As(dialErr, &op) && op.Op == "dial" {
				return ErrStopped
			}
			return dialErr
		}
		_ = conn.Close()
		return fmt.Errorf("incompatible xocode server protocol %d (client %d), stop the server with the matching version", e.Version, rpc.Version)
	}
	body, err := c.request(ping, e, "status", nil)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return ErrStopped
		}
		return err
	}
	body.Close()
	c.mu.Lock()
	c.endpoint = e
	c.mu.Unlock()
	return nil
}

func (c *Client) Close() { c.http.CloseIdleConnections() }

func (c *Client) PID() int { c.mu.RLock(); defer c.mu.RUnlock(); return c.endpoint.PID }

func (c *Client) serverToken() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.endpoint.Token
}

func (c *Client) Request(ctx context.Context, path string, data []byte) (io.ReadCloser, error) {
	c.mu.RLock()
	e := c.endpoint
	c.mu.RUnlock()
	return c.request(ctx, e, path, data)
}

func (c *Client) request(ctx context.Context, e rpc.Endpoint, path string, data []byte) (io.ReadCloser, error) {
	res, err := c.requestResponse(ctx, e, path, data)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

func (c *Client) requestResponse(ctx context.Context, e rpc.Endpoint, path string, data []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.URL(path), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+e.Token)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("lost connection to xocode server during %s, check server status before retrying: %w", path, err)
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("xocode server %s: %s", path, res.Status)
	}
	return res, nil
}

func (c *Client) openEventStream(ctx context.Context, path string) (io.ReadCloser, int64, error) {
	c.mu.RLock()
	e := c.endpoint
	c.mu.RUnlock()
	res, err := c.requestResponse(ctx, e, path, nil)
	if err != nil {
		return nil, 0, err
	}
	var stateVer int64
	if raw := res.Header.Get(rpc.StateVersionHeader); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			stateVer = parsed
		}
	}
	return res.Body, stateVer, nil
}

type Event = tui.Event

const (
	EventThreadUpdated = tui.EventThreadUpdated
	EventResync        = tui.EventResync
)

var _ tui.Backend = (*UI)(nil)

type UI struct {
	*Client
	cfg config.Config
}

func (c *Client) TUIBackend(ctx context.Context) (*UI, error) {
	cfg, err := c.Config(ctx)
	return &UI{Client: c, cfg: cfg}, err
}

func (u *UI) DefaultConfig() config.Config { return u.cfg.Clone() }

func (c *Client) Subscribe(ctx context.Context) (<-chan tui.Event, func(), error) {
	return c.SubscribeSince(ctx, 0)
}

func (c *Client) SubscribeSince(ctx context.Context, since int64) (<-chan tui.Event, func(), error) {
	watch, cancel := context.WithCancel(ctx)
	initialPath := "events"
	if since > 0 {
		initialPath = fmt.Sprintf("events?since=%d", since)
	}
	body, stateVer, err := c.openEventStream(watch, initialPath)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	token := c.serverToken()
	cursor := since
	if since == 0 {
		stateVer = 0
	}
	updateCursor := func(ev tui.Event, seq int64, frameState int64) {
		if ev.Type == tui.EventResync {
			if seq >= 0 {
				cursor = seq
			}
			if frameState > 0 {
				stateVer = frameState
			}
			return
		}
		if seq > cursor {
			cursor = seq
		}
	}
	out := make(chan tui.Event, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(out)
		for {
			readEvents(watch, body, out, updateCursor)
			if watch.Err() != nil {
				return
			}
			select {
			case out <- tui.Event{Type: tui.EventNotice, Message: "Server disconnected, reconnecting"}:
			case <-watch.Done():
				return
			}
			for {
				select {
				case <-watch.Done():
					return
				case <-time.After(500 * time.Millisecond):
				}
				if c.connect(watch) != nil {
					continue
				}
				nextToken := c.serverToken()
				reconnectPath := "events"
				if nextToken == token && cursor > 0 {
					if stateVer > 0 {
						reconnectPath = fmt.Sprintf("events?since=%d&state=%d", cursor, stateVer)
					} else {
						reconnectPath = fmt.Sprintf("events?since=%d", cursor)
					}
				}
				next, nextStateVer, err := c.openEventStream(watch, reconnectPath)
				if err == nil {
					if nextToken != token {
						token = nextToken
						cursor = 0
						stateVer = 0
					} else if stateVer == 0 && cursor > 0 {
						stateVer = nextStateVer
					}
					body = next
					break
				}
			}
		}
	}()
	return out, func() { cancel(); <-done }, nil
}

func readEvents(ctx context.Context, body io.ReadCloser, out chan<- tui.Event, onFrame func(tui.Event, int64, int64)) {
	defer body.Close()
	decoder := json.NewDecoder(body)
	for expected := uint64(1); ; expected++ {
		var frame rpc.Frame
		if decoder.Decode(&frame) != nil || frame.Sequence != expected {
			return
		}
		ev := frame.Event
		if ev.DurableSequence == 0 && frame.DurableSequence > 0 {
			ev.DurableSequence = frame.DurableSequence
		}
		if onFrame != nil {
			onFrame(ev, frame.DurableSequence, frame.StateVersion)
		}
		select {
		case <-ctx.Done():
			return
		case out <- ev:
		}
	}
}

func absolute(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return path
	}
	if strings.HasPrefix(trimmed, "file://") {
		if u, err := url.Parse(trimmed); err == nil && u.Scheme == "file" && (u.Host == "" || strings.EqualFold(u.Host, "localhost")) && u.Path != "" {
			trimmed = filepath.FromSlash(u.Path)
		}
	}
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") || (os.PathSeparator != '/' && strings.HasPrefix(trimmed, "~"+string(os.PathSeparator))) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if trimmed == "~" {
				trimmed = home
			} else {
				trimmed = filepath.Join(home, trimmed[2:])
			}
		}
	}
	if filepath.IsAbs(trimmed) {
		return filepath.Clean(trimmed)
	}
	if resolved, err := filepath.Abs(trimmed); err == nil {
		return resolved
	}
	return path
}

func absolutePaths(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = absolute(p)
	}
	return out
}

func projectQuery(value string) string {
	trimmed := strings.TrimSpace(value)
	explicitPath := filepath.IsAbs(trimmed) ||
		trimmed == "." || trimmed == ".." || trimmed == "~" ||
		strings.HasPrefix(trimmed, "./") || strings.HasPrefix(trimmed, "../") ||
		strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, "file://") ||
		(os.PathSeparator != '/' && (strings.HasPrefix(trimmed, "."+string(os.PathSeparator)) ||
			strings.HasPrefix(trimmed, ".."+string(os.PathSeparator)) ||
			strings.HasPrefix(trimmed, "~"+string(os.PathSeparator))))
	if explicitPath {
		return absolute(trimmed)
	}
	if fi, err := os.Stat(trimmed); err == nil && fi.IsDir() {
		return absolute(trimmed)
	}
	return value
}

func workflowName(value string) string {
	if workflow.IsYAMLFile(value) {
		return absolute(value)
	}
	return value
}

func projectQueries(values []string) []string {
	queries := make([]string, len(values))
	for i, v := range values {
		queries[i] = projectQuery(v)
	}
	return queries
}
