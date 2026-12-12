package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/tui"
)

type Server struct {
	App    *app.App
	done   chan struct{}
	cancel context.CancelFunc
	err    error
}

func (s *Server) Wait() error { <-s.done; return s.err }

func (s *Server) Close() error { s.cancel(); return s.Wait() }

func Start(parent context.Context, home string, opts ...app.Option) (*Server, error) {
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
	if err := s.listen(ctx, path, lock); err != nil {
		cancel()
		return nil, errors.Join(err, a.Close(context.Background()), lock.Unlock())
	}
	return s, nil
}

func (s *Server) listen(ctx context.Context, path string, lock *flock.Flock) error {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	endpoint := rpc.Endpoint{Port: listener.Addr().(*net.TCPAddr).Port, Token: rand.Text(), PID: os.Getpid(), Version: rpc.Version}

	mux := http.NewServeMux()
	routes(mux, s.App, ctx)
	mux.HandleFunc("POST /status", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK); s.cancel() })
	mux.HandleFunc("POST /events", events(s.App.TUIBackend()))
	handler := http.StripPrefix(fmt.Sprintf("/v%d", rpc.Version), mux)
	var active sync.WaitGroup
	h := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       time.Minute,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+endpoint.Token)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			active.Add(1)
			defer active.Done()
			handler.ServeHTTP(w, r)
		}),
	}
	if err := publish(path, endpoint); err != nil {
		_ = listener.Close()
		return err
	}
	go func() {
		defer close(s.done)
		stopped := make(chan error, 1)
		go func() { stopped <- h.Serve(listener) }()
		select {
		case <-ctx.Done():
		case err := <-stopped:
			s.err = err
			s.cancel()
		}
		shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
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
			if errors.Is(err, checkpoint.ErrCheckpointNotFound) {
				result.Code = "checkpoint_missing"
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(result); err != nil && r.Context().Err() == nil {
			log.Print("response interrupted for ", method)
		}
	})
}

func events(b tui.Backend) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ch, unsubscribe, err := b.Subscribe(r.Context())
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer unsubscribe()
		w.Header().Set("Content-Type", "application/x-ndjson")
		enc := json.NewEncoder(w)
		controller := http.NewResponseController(w)
		var sequence uint64
		write := func(event tui.Event) bool {
			sequence++
			_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
			return enc.Encode(rpc.Frame{Sequence: sequence, Event: event}) == nil && controller.Flush() == nil
		}
		if !write(tui.Event{Type: tui.EventResync}) {
			return
		}
		for event := range ch {
			if !write(event) {
				return
			}
		}
	}
}

func diffOptions(stat bool) []checkpoint.DiffOption {
	if stat {
		return []checkpoint.DiffOption{checkpoint.WithStatOnly(true)}
	}
	return nil
}
