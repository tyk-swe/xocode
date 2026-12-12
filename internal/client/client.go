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
	"os"
	"path/filepath"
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
	if e.Version != rpc.Version {
		return fmt.Errorf("incompatible xocode server protocol %d (client %d), stop the server with the matching version", e.Version, rpc.Version)
	}
	ping, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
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

func (c *Client) Request(ctx context.Context, path string, data []byte) (io.ReadCloser, error) {
	c.mu.RLock()
	e := c.endpoint
	c.mu.RUnlock()
	return c.request(ctx, e, path, data)
}

func (c *Client) request(ctx context.Context, e rpc.Endpoint, path string, data []byte) (io.ReadCloser, error) {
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
	return res.Body, nil
}

type Event = tui.Event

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
	watch, cancel := context.WithCancel(ctx)
	body, err := c.Request(watch, "events", nil)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	out := make(chan tui.Event, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(out)
		for {
			readEvents(watch, body, out)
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
				next, err := c.Request(watch, "events", nil)
				if err == nil {
					body = next
					break
				}
			}
		}
	}()
	return out, func() { cancel(); <-done }, nil
}

func readEvents(ctx context.Context, body io.ReadCloser, out chan<- tui.Event) {
	defer body.Close()
	decoder := json.NewDecoder(body)
	for expected := uint64(1); ; expected++ {
		var frame rpc.Frame
		if decoder.Decode(&frame) != nil || frame.Sequence != expected {
			return
		}
		select {
		case <-ctx.Done():
			return
		case out <- frame.Event:
		}
	}
}

func absolute(path string) string {
	if path == "" || filepath.IsAbs(path) || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "file://") {
		return path
	}
	if resolved, err := filepath.Abs(path); err == nil {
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
	if fi, err := os.Stat(value); err == nil && fi.IsDir() {
		return absolute(value)
	}
	return value
}

func workflowName(value string) string {
	if workflow.IsYAMLFile(value) {
		return absolute(value)
	}
	return value
}
