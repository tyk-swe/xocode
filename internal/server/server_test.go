package server_test

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"modernc.org/sqlite"

	"github.com/tyk-swe/xocode/internal/acpregistry"
	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/server"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/testkit/check"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/usererr"
	"github.com/tyk-swe/xocode/internal/workflow"
)

type cwdProvider struct{ *mock.Adapter }

func (p cwdProvider) Probe(ctx context.Context) provider.ProbeResult {
	if _, err := os.Getwd(); err != nil {
		return provider.ProbeResult{InstanceID: p.InstanceID(), Error: err.Error()}
	}
	return p.Adapter.Probe(ctx)
}

func reservePort(tb testing.TB) int {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	check.NoError(tb, err, "reserve port")
	port := ln.Addr().(*net.TCPAddr).Port
	check.NoError(tb, ln.Close(), "close port probe")
	return port
}

func serverBaseURL(ep rpc.Endpoint) string {
	return ep.EffectiveScheme() + "://" + ep.DialAddr()
}

func TestMain(m *testing.M) {
	if len(os.Args) != 4 || os.Args[1] != "--home" || os.Args[3] != "serve" {
		os.Exit(m.Run())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	adapter := cwdProvider{mock.New(mock.WithInstanceID("cwd"))}
	s, err := server.Start(ctx, os.Args[2], app.WithExtraAdapters(adapter))
	if err != nil {
		log.Fatal(err)
	}
	if err := s.Wait(); err != nil {
		log.Fatal(err)
	}
}

func TestStartOutlastsClientStatusProbe(t *testing.T) {
	home := t.TempDir()
	probe := flock.New(rpc.RunPath(home, "server.lock"))
	if err := os.MkdirAll(filepath.Dir(probe.Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := probe.RLock(); err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	time.AfterFunc(100*time.Millisecond, func() { released <- probe.Unlock() })

	srv, err := server.Start(t.Context(), home, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
	if err != nil {
		t.Fatalf("start during a status probe: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	if err := <-released; err != nil {
		t.Fatal(err)
	}
}

func TestBackgroundProviderProbeSurvivesLaunchDirectoryRemoval(t *testing.T) {
	home, launch := t.TempDir(), t.TempDir()
	relativeHome, err := filepath.Rel(launch, home)
	check.NoError(t, err, "relative home")
	t.Chdir(launch)
	c, err := client.Ensure(t.Context(), relativeHome)
	check.NoError(t, err, "start background server")
	defer c.Close()
	defer func() { check.NoError(t, c.Stop(t.Context()), "stop background server") }()

	check.NoError(t, os.Chdir(home), "leave launch directory")
	check.NoError(t, os.Remove(launch), "remove launch directory")
	probe, err := c.ProbeProvider(t.Context(), "cwd")
	check.NoError(t, err, "probe provider")
	if !probe.Available {
		t.Fatalf("provider unavailable after launch directory removal: %s", probe.Error)
	}
}

func TestClientsResyncAfterServerRestartWithoutReplayingTheTurn(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	home := t.TempDir()
	adapter := mock.New(mock.WithDefaultScript(mock.TurnScript{WaitForInterrupt: true}))
	start := func() *server.Server {
		s, err := server.Start(ctx, home, app.WithExtraAdapters(adapter), app.WithDisableCheckpoints(true))
		check.NoError(t, err, "start")
		t.Cleanup(func() { check.NoError(t, s.Close(), "close") })
		return s
	}
	start()
	if duplicate, err := server.Start(ctx, home); !errors.Is(err, app.ErrHomeInUse) {
		if duplicate != nil {
			_ = duplicate.Close()
		}
		t.Fatalf("expected one server per home, got %v", err)
	}
	observer, err := client.Dial(ctx, home)
	check.NoError(t, err, "connect observer")
	defer observer.Close()
	events, unsubscribe, err := observer.Subscribe(ctx)
	check.NoError(t, err, "subscribe")
	defer unsubscribe()
	waitEvent := func(want func(tui.Event) bool) {
		t.Helper()
		for {
			select {
			case event, ok := <-events:
				if !ok {
					t.Fatal("subscription closed")
				}
				if want(event) {
					return
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	resync := func(event tui.Event) bool { return event.Type == tui.EventResync }
	waitEvent(resync)
	writer, err := client.Dial(ctx, home)
	check.NoError(t, err, "connect writer")
	project, _, err := writer.EnsureProject(ctx, t.TempDir())
	check.NoError(t, err, "add project")
	waitEvent(resync)
	snapshot, err := observer.LoadSnapshot(ctx)
	check.NoError(t, err, "refresh projects")
	if len(snapshot.Projects) != 1 || snapshot.Projects[0].ID != project.ID {
		t.Fatal("new project unavailable on observer")
	}
	created, err := writer.CreateThread(ctx, app.CreateThreadInput{
		ProjectID: project.ID, InitialMessage: "work", ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
	})
	check.NoError(t, err, "create thread")
	writer.Close()
	proj := created
	waitEvent(func(event tui.Event) bool {
		if event.ThreadID != created.Thread.ID {
			return false
		}
		for _, de := range event.DomainEvents {
			check.NoError(t, orchestrator.ApplyEvent(&proj, de), "apply live event")
		}
		return len(proj.ProviderTurns) > 0 && proj.ProviderTurns[0].Status == domain.ProviderTurnRunning
	})
	check.NoError(t, observer.Stop(ctx), "stop")
	if _, err := client.Dial(ctx, home); !errors.Is(err, client.ErrStopped) {
		t.Fatalf("expected stopped server, got %v", err)
	}
	start()
	waitEvent(resync)
	after, found, err := observer.GetThread(ctx, created.Thread.ID)
	check.NoError(t, err, "load recovered thread")
	if !found || len(after.Runs) != 1 || after.Runs[0].Status != domain.RunStatusInterrupted || len(adapter.StartCalls()) != 1 {
		t.Fatalf("unexpected recovery: %+v", after.Runs)
	}
}

func TestServerKeepsHomesIndependent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	open := func() *client.Client {
		home := t.TempDir()
		s, err := server.Start(ctx, home)
		check.NoError(t, err, "start")
		t.Cleanup(func() { check.NoError(t, s.Close(), "close") })
		c, err := client.Dial(ctx, home)
		check.NoError(t, err, "connect")
		t.Cleanup(c.Close)
		return c
	}
	a, b := open(), open()
	_, _, err := a.EnsureProject(ctx, t.TempDir())
	check.NoError(t, err, "add project")
	projects, err := b.ListProjects(ctx)
	check.NoError(t, err, "list projects")
	if len(projects) != 0 {
		t.Fatal("home saw another home's project")
	}
	check.NoError(t, a.Stop(ctx), "stop first home")
	_, _, err = b.EnsureProject(ctx, t.TempDir())
	check.NoError(t, err, "second server should still accept work")
}

func TestWorkflowCanBeApprovedAfterStartingClientDisconnects(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	home, repo := t.TempDir(), t.TempDir()
	adapter := mock.New(mock.WithInstanceID("mock"), mock.WithDefaultScript(mock.TurnScript{
		Approval:   &mock.ApprovalScript{Kind: domain.RequestKindCommand, Prompt: "Run tests?"},
		TextDeltas: []string{"All tests passed."},
	}))
	s, err := server.Start(ctx, home, app.WithExtraAdapters(adapter), app.WithDisableCheckpoints(true))
	check.NoError(t, err, "start")
	defer s.Close()
	file := filepath.Join(repo, "review.yaml")
	check.NoError(t, os.WriteFile(file, []byte(`name: review
steps:
  - id: check
    type: agent
    provider: mock
    model: mock-1
    prompt: Run tests
`), 0600), "write workflow")
	observer, err := client.Dial(ctx, home)
	check.NoError(t, err, "connect observer")
	defer observer.Close()
	stream, unsubscribe, err := observer.Subscribe(ctx)
	check.NoError(t, err, "subscribe")
	defer unsubscribe()
	project, _, err := observer.EnsureProject(ctx, repo)
	check.NoError(t, err, "project")
	launcher, err := client.Dial(ctx, home)
	check.NoError(t, err, "connect launcher")
	wait, detach := context.WithCancel(ctx)
	defer detach()
	result := make(chan error, 1)
	go func() {
		_, err := launcher.StartWorkflow(wait, project.ID, file, nil, "")
		launcher.Close()
		result <- err
	}()
	var run domain.WorkflowRunID
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case event, ok := <-stream:
			if !ok {
				t.Fatal("stream closed")
			}
			if event.Workflow != nil && event.Workflow.Run.ID == run && run != "" && domain.IsWorkflowRunTerminal(event.Workflow.Run.Status) {
				if event.Workflow.Run.Status != domain.WorkflowRunCompleted || len(adapter.StartCalls()) != 1 {
					t.Fatalf("unexpected workflow result: %+v", event.Workflow)
				}
				return
			}
			if run != "" || event.Shell == nil || event.Shell.PendingRuntimeRequest == nil || event.Shell.WorkflowOrigin == nil {
				continue
			}
			run = event.Shell.WorkflowOrigin.RunID
			detach()
			if err := <-result; !errors.Is(err, context.Canceled) {
				t.Fatalf("expected detach, got %v", err)
			}
			accept := domain.ApprovalAccept
			_, err := observer.Submit(ctx, domain.RuntimeRequestRespondCommand{
				BaseCommand: domain.NewBaseCommand(event.ThreadID, domain.CmdRuntimeRequestRespond),
				RequestID:   event.Shell.PendingRuntimeRequest.ID, Decision: &accept,
			})
			check.NoError(t, err, "approve in other client")
		}
	}
}

func TestConcurrentClientsShareOneProject(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	home, repo := t.TempDir(), t.TempDir()
	srv, err := server.Start(ctx, home)
	check.NoError(t, err, "start")
	defer srv.Close()
	c, err := client.Dial(ctx, home)
	check.NoError(t, err, "connect")
	defer c.Close()
	type result struct {
		project domain.Project
		created bool
		err     error
	}
	ready := make(chan struct{})
	results := make(chan result, 12)
	for range cap(results) {
		go func() {
			<-ready
			p, created, err := c.EnsureProject(ctx, repo)
			results <- result{p, created, err}
		}()
	}
	close(ready)
	ids := map[domain.ProjectID]bool{}
	var creations int
	for range cap(results) {
		r := <-results
		check.NoError(t, r.err, "ensure project")
		ids[r.project.ID] = true
		if r.created {
			creations++
		}
	}
	if len(ids) != 1 || creations != 1 {
		t.Fatalf("got %d projects and %d successful creations", len(ids), creations)
	}
}

func TestProjectResolutionIgnoresServerWorkingDirectory(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	serverDir := t.TempDir()
	serverSubdir := filepath.Join(serverDir, "backend")
	titledDir := t.TempDir()
	clientDir := t.TempDir()
	clientSubdir := filepath.Join(clientDir, "localproj")
	for _, dir := range []string{serverSubdir, clientSubdir} {
		check.NoError(t, os.MkdirAll(dir, 0o755), "mkdir")
	}

	t.Chdir(serverDir)
	srv, err := server.Start(ctx, home, app.WithDisableCheckpoints(true))
	check.NoError(t, err, "start")
	t.Cleanup(func() { check.NoError(t, srv.Close(), "close") })

	serverLocal, _, err := srv.App.RegisterProject(ctx, serverSubdir, "server-local")
	check.NoError(t, err, "register server-local")
	titled, _, err := srv.App.RegisterProject(ctx, titledDir, "backend")
	check.NoError(t, err, "register backend")
	clientLocal, _, err := srv.App.RegisterProject(ctx, clientSubdir, "client-local")
	check.NoError(t, err, "register client-local")
	slashTitled, _, err := srv.App.RegisterProject(ctx, t.TempDir(), "team/backend")
	check.NoError(t, err, "register team/backend")

	directResolved, err := srv.App.ResolveProject(ctx, "backend")
	check.NoError(t, err, "server resolve by title while cwd contains backend")
	if directResolved.ID != titled.ID {
		t.Fatalf("server ResolveProject(%q) matched cwd dir %s instead of titled %s", "backend", directResolved.ID, titled.ID)
	}
	if _, err := srv.App.ResolveProject(ctx, "~/backend"); err == nil {
		t.Fatalf("server ResolveProject must not resolve unexpanded ~/ paths against server cwd")
	}

	c, err := client.Dial(ctx, home)
	check.NoError(t, err, "dial")
	defer c.Close()

	resolvedURI, err := c.ResolveProject(ctx, "file://"+filepath.ToSlash(serverSubdir))
	check.NoError(t, err, "resolve file:// URI")
	if resolvedURI.ID != serverLocal.ID {
		t.Fatalf("resolved file:// URI to %+v, want %s", resolvedURI, serverLocal.ID)
	}

	t.Chdir(clientDir)
	resolved, err := c.ResolveProject(ctx, "backend")
	check.NoError(t, err, "resolve by title from client cwd")
	if resolved.ID != titled.ID {
		t.Fatalf("resolved %q to %+v (serverLocal=%s), want titled project %s", "backend", resolved, serverLocal.ID, titled.ID)
	}

	resolvedSlashTitle, err := c.ResolveProject(ctx, "team/backend")
	check.NoError(t, err, "resolve slash-containing title")
	if resolvedSlashTitle.ID != slashTitled.ID {
		t.Fatalf("resolved %q to %+v, want %s", "team/backend", resolvedSlashTitle, slashTitled.ID)
	}

	resolvedRel, err := c.ResolveProject(ctx, "./localproj")
	check.NoError(t, err, "resolve explicit relative path")
	if resolvedRel.ID != clientLocal.ID {
		t.Fatalf("resolved ./localproj to %+v, want %s", resolvedRel, clientLocal.ID)
	}
}

func TestStaleServerJSONProtocolMismatchTreatedAsStoppedUnlessLive(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	home := t.TempDir()
	check.NoError(t, os.MkdirAll(filepath.Dir(rpc.RunPath(home, "server.json")), 0o700), "mkdir run")

	deadListener, err := net.Listen("tcp4", "127.0.0.1:0")
	check.NoError(t, err, "listen dead")
	deadPort := deadListener.Addr().(*net.TCPAddr).Port
	check.NoError(t, deadListener.Close(), "close dead")

	writeEndpoint := func(port int) {
		raw, err := json.Marshal(rpc.Endpoint{
			Version: rpc.Version + 99,
			PID:     999999,
			Port:    port,
			Token:   "stale-token",
		})
		check.NoError(t, err, "marshal endpoint")
		check.NoError(t, os.WriteFile(rpc.RunPath(home, "server.json"), raw, 0o600), "write server.json")
	}

	writeEndpoint(deadPort)
	if _, err := client.Dial(ctx, home); !errors.Is(err, client.ErrStopped) {
		t.Fatalf("expected ErrStopped for dead incompatible server.json, got %v", err)
	}

	liveListener, err := net.Listen("tcp4", "127.0.0.1:0")
	check.NoError(t, err, "listen live")
	defer liveListener.Close()
	go func() {
		for {
			conn, err := liveListener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	writeEndpoint(liveListener.Addr().(*net.TCPAddr).Port)
	_, err = client.Dial(ctx, home)
	if err == nil || errors.Is(err, client.ErrStopped) || !strings.Contains(err.Error(), "incompatible xocode server protocol") {
		t.Fatalf("expected incompatible protocol error for live listener, got %v", err)
	}
}

func TestEventStreamSinceCursorResumesWithoutUnnecessaryResync(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	home := t.TempDir()
	adapter := mock.New()
	srv, err := server.Start(ctx, home, app.WithExtraAdapters(adapter), app.WithDisableCheckpoints(true))
	check.NoError(t, err, "start")
	defer srv.Close()

	c, err := client.Dial(ctx, home)
	check.NoError(t, err, "dial")
	defer c.Close()

	proj, _, err := c.EnsureProject(ctx, t.TempDir())
	check.NoError(t, err, "ensure project")
	threadA, err := c.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "Thread A",
		InitialMessage: strings.Repeat("existing transcript", 2048),
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
	})
	check.NoError(t, err, "create thread A")
	check.NoError(t, c.WaitThread(ctx, threadA.Thread.ID), "finish A")
	threadB, err := c.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "Thread B",
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
	})
	check.NoError(t, err, "create thread B")

	snap, err := c.LoadSnapshot(ctx)
	check.NoError(t, err, "load snapshot")
	if snap.SnapshotSequence <= 0 {
		t.Fatalf("expected positive snapshot sequence, got %d", snap.SnapshotSequence)
	}

	atTip, unsubTip, err := c.SubscribeSince(ctx, snap.SnapshotSequence)
	check.NoError(t, err, "subscribe at tip")
	defer unsubTip()

	_, err = c.Submit(ctx, domain.ThreadMetadataUpdateCommand{
		BaseCommand: domain.NewBaseCommand(threadA.Thread.ID, domain.CmdThreadMetadataUpdate),
		Title:       new("A v1"),
	})
	check.NoError(t, err, "rename A v1")
	_, err = c.Submit(ctx, domain.ThreadMetadataUpdateCommand{
		BaseCommand: domain.NewBaseCommand(threadB.Thread.ID, domain.CmdThreadMetadataUpdate),
		Title:       new("B v1"),
	})
	check.NoError(t, err, "rename B v1")
	_, err = c.Submit(ctx, domain.ThreadMetadataUpdateCommand{
		BaseCommand: domain.NewBaseCommand(threadA.Thread.ID, domain.CmdThreadMetadataUpdate),
		Title:       new("A v2"),
	})
	check.NoError(t, err, "rename A v2")

	select {
	case ev := <-atTip:
		if ev.Type != tui.EventThreadUpdated || ev.ThreadID != threadA.Thread.ID {
			t.Fatalf("expected live EventThreadUpdated without resync, got %+v", ev)
		}
		raw, err := json.Marshal(ev)
		check.NoError(t, err, "encode live rename")
		if ev.Shell == nil || ev.Shell.Title != "A v1" || strings.Contains(string(raw), "existing transcript") {
			t.Fatalf("rename lost the title or duplicated the transcript (%d bytes)", len(raw))
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	unsubTip()

	replayed, unsubReplay, err := c.SubscribeSince(ctx, snap.SnapshotSequence)
	check.NoError(t, err, "subscribe behind tip")
	defer unsubReplay()

	var first, second tui.Event
	select {
	case first = <-replayed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case second = <-replayed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if first.Type != tui.EventThreadUpdated || first.ThreadID != threadB.Thread.ID {
		t.Fatalf("expected interleaved replay to emit thread B first in ascending sequence order, got %+v", first)
	}
	if second.Type != tui.EventThreadUpdated || second.ThreadID != threadA.Thread.ID || second.Projection == nil || second.Projection.Thread.Title != "A v2" {
		t.Fatalf("expected interleaved replay to emit thread A second with final state, got %+v", second)
	}
	if first.DurableSequence >= second.DurableSequence {
		t.Fatalf("expected strictly ascending replay sequences, got %d then %d", first.DurableSequence, second.DurableSequence)
	}
	unsubReplay()

	ahead, unsubAhead, err := c.SubscribeSince(ctx, snap.SnapshotSequence+1000)
	check.NoError(t, err, "subscribe ahead of tip")
	defer unsubAhead()

	select {
	case ev := <-ahead:
		if ev.Type != tui.EventResync || ev.DurableSequence != second.DurableSequence {
			t.Fatalf("expected EventResync resetting cursor to %d, got %+v", second.DurableSequence, ev)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	unsubAhead()

	oldState := srv.App.StateVersion()
	_, _, err = c.EnsureProject(ctx, t.TempDir())
	check.NoError(t, err, "add second project")
	if srv.App.StateVersion() == oldState {
		t.Fatalf("expected StateVersion to advance after project creation")
	}

	staleStateBody, err := c.Request(ctx, fmt.Sprintf("events?since=%d&state=%d", second.DurableSequence, oldState), nil)
	check.NoError(t, err, "request events with stale state version")
	defer staleStateBody.Close()
	var frame rpc.Frame
	check.NoError(t, json.NewDecoder(staleStateBody).Decode(&frame), "decode stale state frame")
	if frame.Event.Type != tui.EventResync {
		t.Fatalf("expected EventResync when project/workflow state changed since %s, got %+v", strconv.FormatInt(oldState, 10), frame.Event)
	}
}

func TestScratchInboxAndHookLifetimesAcrossClients(t *testing.T) {
	t.Parallel()
	ctx, home := t.Context(), t.TempDir()
	start := func() *server.Server {
		srv, err := server.Start(ctx, home, app.WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))))
		check.NoError(t, err, "start")
		return srv
	}
	connect := func() *client.Client {
		c, err := client.Dial(ctx, home)
		check.NoError(t, err, "dial")
		t.Cleanup(c.Close)
		return c
	}
	srv := start()
	a, b := connect(), connect()
	dirs := map[string]bool{}
	var id domain.ThreadID
	for range 2 {
		p, err := a.CreateThread(ctx, app.CreateThreadInput{Scratch: true, Title: "draft", ModelSelection: domain.ModelSelection{InstanceID: "mock"}})
		check.NoError(t, err, "create scratch")
		id = p.Thread.ID
		project, err := b.ResolveProject(ctx, string(p.Thread.ProjectID))
		check.NoError(t, err, "scratch project")
		dir := project.WorkspaceRoot
		stat, err := os.Stat(dir)
		check.NoError(t, err, "scratch root")
		if dirs[dir] || !project.Scratch || filepath.Dir(dir) != filepath.Join(home, "scratch") || p.Thread.WorktreePath != "" || stat.Mode().Perm()&0077 != 0 {
			t.Fatalf("scratch not private or isolated: %+v", project)
		}
		dirs[dir] = true
	}
	projects, err := b.ListProjects(ctx)
	if err != nil || len(projects) != 0 {
		t.Fatalf("scratch projects leaked: %+v %v", projects, err)
	}
	_, err = a.ChangeInbox(ctx, domain.ThreadInboxInput{ThreadID: id, Action: domain.CmdThreadMarkUnread})
	check.NoError(t, err, "unread")
	_, err = b.ChangeInbox(ctx, domain.ThreadInboxInput{ThreadID: id, Action: domain.CmdThreadSnoozeSet, Until: "15m"})
	check.NoError(t, err, "snooze")
	repo := t.TempDir()
	defs := filepath.Join(repo, ".xocode", "workflows")
	check.NoError(t, os.MkdirAll(defs, 0700), "create workflows")
	check.NoError(t, os.WriteFile(filepath.Join(defs, "test.yaml"), []byte("name: test\nhooks: [ci]\nsteps:\n  - id: run\n    type: shell\n    cmd: echo test\n"), 0600), "write hook")
	project, _, err := a.EnsureProject(ctx, repo)
	check.NoError(t, err, "register")
	hook := func(c *client.Client, reveal bool) string {
		hooks, err := c.WorkflowHooks(ctx, workflow.HookRequest{ProjectID: project.ID, Reveal: reveal})
		if err != nil || len(hooks) != 1 {
			t.Fatalf("discover hooks %v %d", err, len(hooks))
		}
		return hooks[0].URL
	}
	private := hook(a, true)
	if private == "" || hook(b, false) != "" || hook(b, true) != private {
		t.Fatal("hook was exposed or did not survive reconnect")
	}
	check.NoError(t, srv.Close(), "stop")
	restarted := start()
	defer restarted.Close()
	c := connect()
	if hook(c, true) == private {
		t.Fatal("hook URL survived restart")
	}
	proj, found, err := c.GetThread(ctx, id)
	if err != nil || !found || !proj.Thread.ExplicitUnread || proj.Thread.SnoozedUntil == nil || !proj.Thread.SnoozedUntil.After(time.Now()) {
		t.Fatalf("inbox state lost: %+v %v", proj.Thread, err)
	}
	_, err = c.ChangeInbox(ctx, domain.ThreadInboxInput{ThreadID: id, Action: domain.CmdThreadReadMark})
	check.NoError(t, err, "mark read")
	_, err = c.ChangeInbox(ctx, domain.ThreadInboxInput{ThreadID: id, Action: domain.CmdThreadSnoozeSet})
	check.NoError(t, err, "unsnooze")
	shells, err := connect().ListThreads(ctx, app.ThreadFilter{ThreadID: id})
	if err != nil || len(shells) != 1 || shells[0].LastReadAt == nil || shells[0].ExplicitUnread || shells[0].SnoozedUntil != nil {
		t.Fatalf("another client saw stale inbox %+v %v", shells, err)
	}
	_, err = c.DeleteThread(ctx, id, false)
	check.NoError(t, err, "delete scratch")
	for dir := range dirs {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("scratch workspace lost: %v", err)
		}
	}
}

func TestLiveStreamingOmitsHistoryAndMatchesServerState(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	const sentinel = "PRIOR_TRANSCRIPT_SENTINEL_"
	adapter := mock.New()
	adapter.EnqueueScript(mock.TurnScript{
		TextDeltas: []string{strings.Repeat(sentinel, 64)},
	})
	adapter.EnqueueScript(mock.TurnScript{
		ToolCalls: []mock.ToolCallScript{
			{
				Type:         domain.TurnItemFileRead,
				FileName:     "main.go",
				OutputChunks: []string{"package main\n", "func main() {}\n"},
			},
			{
				Command:      "go test ./...",
				OutputChunks: []string{"ok 1\n", "ok 2\n", "ok 3\n"},
			},
		},
		TextDeltas: []string{"Second ", "turn ", "complete."},
	})

	home := t.TempDir()
	srv, err := server.Start(ctx, home, app.WithExtraAdapters(adapter), app.WithDisableCheckpoints(true))
	check.NoError(t, err, "start")
	defer srv.Close()

	writer, err := client.Dial(ctx, home)
	check.NoError(t, err, "dial writer")
	defer writer.Close()

	project, _, err := writer.EnsureProject(ctx, t.TempDir())
	check.NoError(t, err, "ensure project")

	created, err := writer.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      project.ID,
		Title:          "Long history thread",
		InitialMessage: strings.Repeat(sentinel, 64),
		ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID(), Model: "mock-1"},
	})
	check.NoError(t, err, "create thread")
	check.NoError(t, writer.WaitThread(ctx, created.Thread.ID), "wait turn 1")

	initialProj, found, err := writer.GetThread(ctx, created.Thread.ID)
	check.NoError(t, err, "get initial thread")
	if !found {
		t.Fatal("initial thread not found")
	}
	snap, err := writer.LoadSnapshot(ctx)
	check.NoError(t, err, "load snapshot")

	openRaw := func() (io.ReadCloser, *bufio.Scanner) {
		c, err := client.Dial(ctx, home)
		check.NoError(t, err, "dial subscriber")
		t.Cleanup(c.Close)
		body, err := c.Request(ctx, fmt.Sprintf("events?since=%d", snap.SnapshotSequence), nil)
		check.NoError(t, err, "open events")
		t.Cleanup(func() { _ = body.Close() })
		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		return body, scanner
	}

	_, activeScan := openRaw()
	_, bgScan := openRaw()

	type subResult struct {
		proj   domain.ThreadProjection
		shell  domain.ThreadShell
		frames int
		err    error
	}

	readSub := func(scanner *bufio.Scanner, applyDelta bool) <-chan subResult {
		resCh := make(chan subResult, 1)
		go func() {
			proj := orchestrator.CloneProjection(initialProj)
			var shell domain.ThreadShell
			var frames int
			var sawTurn2Start bool
			for scanner.Scan() {
				line := scanner.Bytes()
				var frame rpc.Frame
				if err := json.Unmarshal(line, &frame); err != nil {
					resCh <- subResult{err: fmt.Errorf("unmarshal frame: %w", err)}
					return
				}
				ev := frame.Event
				if ev.Type != tui.EventThreadUpdated || ev.ThreadID != created.Thread.ID {
					continue
				}
				frames++
				if ev.Projection != nil {
					resCh <- subResult{err: fmt.Errorf("live frame %d unexpectedly included Projection", frames)}
					return
				}
				if ev.Shell == nil || len(ev.DomainEvents) == 0 {
					resCh <- subResult{err: fmt.Errorf("live frame %d missing Shell or DomainEvents: %+v", frames, ev)}
					return
				}
				if strings.Contains(string(line), `"Projection":`) {
					resCh <- subResult{err: fmt.Errorf("live frame %d serialized Projection field", frames)}
					return
				}
				if strings.Contains(string(line), sentinel) {
					resCh <- subResult{err: fmt.Errorf("live frame %d re-serialized prior transcript sentinel (%d bytes)", frames, len(line))}
					return
				}
				shell = *ev.Shell
				if applyDelta {
					for _, de := range ev.DomainEvents {
						if err := orchestrator.ApplyEvent(&proj, de); err != nil {
							resCh <- subResult{err: fmt.Errorf("apply event %s: %w", de.Type, err)}
							return
						}
					}
				}
				if shell.Status == domain.ShellStatusRunning || shell.Status == domain.ShellStatusStarting || shell.Status == domain.ShellStatusPreparing {
					sawTurn2Start = true
				}
				if sawTurn2Start && shell.Status == domain.ShellStatusCompleted {
					resCh <- subResult{proj: proj, shell: shell, frames: frames}
					return
				}
			}
			if err := scanner.Err(); err != nil {
				resCh <- subResult{err: err}
				return
			}
			resCh <- subResult{err: fmt.Errorf("stream ended before completion")}
		}()
		return resCh
	}

	activeCh := readSub(activeScan, true)
	bgCh := readSub(bgScan, false)

	_, err = writer.SendPrompt(ctx, app.MessageInput{
		ThreadID: created.Thread.ID,
		Text:     "Run second turn",
	})
	check.NoError(t, err, "send second message")
	check.NoError(t, writer.WaitThread(ctx, created.Thread.ID), "wait turn 2")

	activeRes := <-activeCh
	check.NoError(t, activeRes.err, "active subscriber")
	bgRes := <-bgCh
	check.NoError(t, bgRes.err, "background subscriber")

	if activeRes.frames < 2 || bgRes.frames < 2 {
		t.Fatalf("expected multiple live frames, got active=%d bg=%d", activeRes.frames, bgRes.frames)
	}

	serverProj, found, err := writer.GetThread(ctx, created.Thread.ID)
	check.NoError(t, err, "get final server thread")
	if !found {
		t.Fatal("final thread not found")
	}

	activeRaw, err := json.Marshal(activeRes.proj)
	check.NoError(t, err, "marshal active proj")
	serverRaw, err := json.Marshal(serverProj)
	check.NoError(t, err, "marshal server proj")
	if string(activeRaw) != string(serverRaw) {
		t.Fatalf("active incremental projection diverged from server GetThread state")
	}

	wantShell := domain.BuildThreadShell(serverProj)
	if !reflect.DeepEqual(bgRes.shell, wantShell) {
		t.Fatalf("background shell diverged from server shell:\ngot:  %+v\nwant: %+v", bgRes.shell, wantShell)
	}
	if !reflect.DeepEqual(activeRes.shell, bgRes.shell) {
		t.Fatalf("active and background shells diverged")
	}
}

type countingReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.n.Add(int64(n))
	}
	return n, err
}

func BenchmarkStreamToolOutputSubscribers(b *testing.B) {
	chunks := slices.Repeat([]string{"building\n", "passed\n"}, 125)
	tools := slices.Repeat([]mock.ToolCallScript{{
		Type: domain.TurnItemFileRead, FileName: "app.go", OutputChunks: []string{strings.Repeat("package main\n", 64)},
	}}, 32)
	adapter := mock.New(mock.WithDefaultScript(mock.TurnScript{
		ToolCalls:  append(tools, mock.ToolCallScript{Command: "make check", OutputChunks: chunks}),
		TextDeltas: []string{"All checks passed."},
	}))

	ctx, cancel := context.WithCancel(b.Context())
	defer cancel()
	home := b.TempDir()
	srv, err := server.Start(ctx, home, app.WithExtraAdapters(adapter), app.WithDisableCheckpoints(true))
	check.NoError(b, err, "start")
	defer func() { _ = srv.Close() }()

	writer, err := client.Dial(ctx, home)
	check.NoError(b, err, "dial writer")
	defer writer.Close()
	project, _, err := writer.EnsureProject(ctx, b.TempDir())
	check.NoError(b, err, "ensure project")

	const subscriberCount = 2
	var totalBytes atomic.Int64
	var totalFrames atomic.Int64
	type subStream struct {
		doneCh  chan domain.ThreadID
		errCh   chan error
		closeFn func()
	}
	streams := make([]subStream, subscriberCount)
	for i := range streams {
		c, err := client.Dial(ctx, home)
		check.NoError(b, err, "dial subscriber")
		defer c.Close()
		body, err := c.Request(ctx, "events", nil)
		check.NoError(b, err, "open events stream")
		dec := json.NewDecoder(countingReader{r: body, n: &totalBytes})
		var initial rpc.Frame
		check.NoError(b, dec.Decode(&initial), "decode initial resync")

		doneCh := make(chan domain.ThreadID, 16)
		errCh := make(chan error, 1)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			var completed domain.ThreadID
			for {
				var frame rpc.Frame
				if err := dec.Decode(&frame); err != nil {
					if ctx.Err() == nil {
						errCh <- err
					}
					return
				}
				totalFrames.Add(1)
				if frame.Event.Shell != nil && frame.Event.Shell.Status == domain.ShellStatusCompleted && frame.Event.ThreadID != completed {
					completed = frame.Event.ThreadID
					doneCh <- completed
				}
			}
		}()
		streams[i] = subStream{
			doneCh: doneCh,
			errCh:  errCh,
			closeFn: func() {
				_ = body.Close()
				wg.Wait()
			},
		}
		defer streams[i].closeFn()
	}

	totalBytes.Store(0)
	totalFrames.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		thread, err := writer.CreateThread(ctx, app.CreateThreadInput{
			ProjectID:      project.ID,
			Title:          "Build",
			InitialMessage: "Run checks",
			ModelSelection: domain.ModelSelection{InstanceID: adapter.InstanceID()},
		})
		check.NoError(b, err, "create thread")

		for _, sub := range streams {
			for {
				select {
				case id := <-sub.doneCh:
					if id == thread.Thread.ID {
						goto nextSub
					}
				case err := <-sub.errCh:
					check.NoError(b, err, "decode stream frame")
				}
			}
		nextSub:
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(totalBytes.Load())/float64(b.N), "ndjson-B/op")
	b.ReportMetric(float64(totalFrames.Load())/float64(b.N), "frames/op")
}

func TestSubscribeAutoRelaunchesStoppedLocalServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	home := t.TempDir()

	c, err := client.Ensure(ctx, home)
	check.NoError(t, err, "initial ensure")
	defer c.Close()
	defer func() {
		if live, err := client.Dial(context.Background(), home); err == nil {
			_ = live.Stop(context.Background())
			live.Close()
		}
	}()

	initialPID := c.PID()
	events, unsub, err := c.Subscribe(ctx)
	check.NoError(t, err, "subscribe")
	defer unsub()

	select {
	case ev := <-events:
		if ev.Type != tui.EventResync {
			t.Fatalf("expected initial resync, got %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	check.NoError(t, c.Stop(ctx), "stop server")

	var sawReconnecting, sawConnected, sawResync bool
	for !(sawReconnecting && sawConnected && sawResync) {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("event stream closed unexpectedly")
			}
			switch ev.Type {
			case tui.EventConnectionStatus:
				if ev.ConnectionState == tui.ConnectionReconnecting {
					sawReconnecting = true
				}
				if ev.ConnectionState == tui.ConnectionConnected {
					sawConnected = true
				}
			case tui.EventResync:
				sawResync = true
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for auto-relaunch recovery (reconnecting=%v connected=%v resync=%v)", sawReconnecting, sawConnected, sawResync)
		}
	}
	if c.PID() == 0 || c.PID() == initialPID {
		t.Fatalf("expected new server PID after auto-relaunch, initial=%d current=%d", initialPID, c.PID())
	}
}

func TestServerACPRegistryAndDoctorRPCs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test binary requires unix")
	}
	t.Parallel()

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := "#!/bin/sh\nIFS= read -r _\nprintf '%s\\n' '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1,\"agentInfo\":{\"name\":\"rpc-demo\",\"version\":\"1.0.0\"}}}'\nIFS= read -r _\nprintf '%s\\n' '{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"sessionId\":\"ses_1\"}}'\n"
	check.NoError(t, tw.WriteHeader(&tar.Header{Name: "bin/rpc-demo", Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}), "tar header")
	_, err := tw.Write([]byte(body))
	check.NoError(t, err, "tar body")
	check.NoError(t, tw.Close(), "close tar")
	check.NoError(t, gz.Close(), "close gz")
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	platform := acpregistry.HostPlatform()

	var regSrv *httptest.Server
	regSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/registry.json":
			_ = json.NewEncoder(w).Encode(acpregistry.Index{
				Version: "1",
				Agents: []acpregistry.Agent{{
					ID:          "rpc-demo",
					Name:        "RPC Demo",
					Version:     "1.0.0",
					Description: "Installed over RPC",
					Distribution: acpregistry.Distribution{
						Binary: map[acpregistry.Platform]acpregistry.BinaryTarget{
							platform: {
								Archive: regSrv.URL + "/rpc-demo.tar.gz",
								SHA256:  hex.EncodeToString(sum[:]),
								Cmd:     "./bin/rpc-demo",
							},
						},
					},
				}},
			})
		case "/rpc-demo.tar.gz":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer regSrv.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	home := t.TempDir()
	srv, err := server.Start(ctx, home,
		app.WithDisableCheckpoints(true),
		app.WithACPRegistryClient(acpregistry.Client{HTTP: regSrv.Client(), IndexURL: regSrv.URL + "/registry.json"}),
	)
	check.NoError(t, err, "start server")
	defer func() { check.NoError(t, srv.Close(), "close server") }()

	c, err := client.Dial(ctx, home)
	check.NoError(t, err, "dial server")
	defer c.Close()

	ui, err := c.TUIBackend(ctx)
	check.NoError(t, err, "tui backend")

	agents, err := ui.ListACPRegistryAgents(ctx)
	check.NoError(t, err, "list acp registry agents")
	if len(agents) != 1 || agents[0].ID != "rpc-demo" || agents[0].InstallsAs != acpregistry.KindBinary || agents[0].Configured {
		t.Fatalf("unexpected registry agents: %+v", agents)
	}

	probe, err := ui.InstallACPRegistryAgent(ctx, "rpc-demo")
	check.NoError(t, err, "install acp registry agent")
	if probe.InstanceID != "rpc-demo" || !probe.Available {
		t.Fatalf("expected available probe after RPC install, got %+v", probe)
	}

	providers, err := ui.ListProviders(ctx)
	check.NoError(t, err, "list providers after install")
	found := false
	for _, p := range providers {
		if p.InstanceID == "rpc-demo" && p.Available {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected rpc-demo immediately available in ListProviders without restart, got %+v", providers)
	}

	report, err := ui.Doctor(ctx, false)
	check.NoError(t, err, "doctor")
	if !strings.EqualFold(report.IntegrityCheck, "ok") || report.Fix.Applied {
		t.Fatalf("unexpected doctor report: %+v", report)
	}
	fixed, err := ui.Doctor(ctx, true)
	check.NoError(t, err, "doctor --fix")
	if !fixed.Fix.Applied || !fixed.Fix.Vacuumed {
		t.Fatalf("expected doctor fix applied and vacuumed, got %+v", fixed.Fix)
	}
}

func TestRPCRelocateProjectAndWorkspaceMissingErrorCode(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()

	home := t.TempDir()
	oldRoot := t.TempDir()
	newRoot := t.TempDir()
	adapter := mock.New(mock.WithInstanceID("mock"))

	srv, err := server.Start(ctx, home, app.WithExtraAdapters(adapter), app.WithDisableCheckpoints(true))
	check.NoError(t, err, "start server")
	defer func() { check.NoError(t, srv.Close(), "close server") }()

	c, err := client.Dial(ctx, home)
	check.NoError(t, err, "dial server")
	defer c.Close()

	proj, created, err := c.RegisterProject(ctx, oldRoot, "MovedApp")
	check.NoError(t, err, "register project")
	if !created {
		t.Fatal("expected new project created")
	}

	check.NoError(t, os.RemoveAll(oldRoot), "remove old root")

	shown, err := c.ShowProject(ctx, proj.ID)
	check.NoError(t, err, "show project with missing folder")
	if shown.WorkspaceHealth != app.WorkspaceHealthMissing || shown.MissingWorkspacePath != proj.WorkspaceRoot {
		t.Fatalf("unexpected workspace health: %+v", shown)
	}

	_, err = c.RelocateProject(ctx, orchestrator.RelocateProjectInput{
		ProjectID:        proj.ID,
		NewWorkspaceRoot: filepath.Join(t.TempDir(), "nonexistent"),
	})
	if !errors.Is(err, orchestrator.ErrInvalidRelocateTarget) {
		t.Fatalf("relocate to missing dir err = %v, want ErrInvalidRelocateTarget via invalid_relocate_target RPC code", err)
	}

	_, err = c.RelocateProject(ctx, orchestrator.RelocateProjectInput{
		ProjectID:                    proj.ID,
		NewWorkspaceRoot:             newRoot,
		ExpectedMissingWorkspaceRoot: filepath.Join(t.TempDir(), "other"),
	})
	if !errors.Is(err, orchestrator.ErrProjectRelocateConflict) {
		t.Fatalf("relocate conflict err = %v, want ErrProjectRelocateConflict via RPC", err)
	}

	relocated, err := c.RelocateProject(ctx, orchestrator.RelocateProjectInput{
		ProjectID:                    proj.ID,
		NewWorkspaceRoot:             newRoot,
		ExpectedMissingWorkspaceRoot: proj.WorkspaceRoot,
	})
	check.NoError(t, err, "relocate project via RPC")
	if relocated.WorkspaceHealth != app.WorkspaceHealthReachable {
		t.Fatalf("expected reachable after relocate, got %+v", relocated)
	}
	if relocated.Project.WorkspaceRoot != newRoot {
		canonNew, _ := filepath.EvalSymlinks(newRoot)
		if relocated.Project.WorkspaceRoot != canonNew {
			t.Fatalf("relocated WorkspaceRoot = %q, want %q", relocated.Project.WorkspaceRoot, newRoot)
		}
	}
}

func TestServerRPCMapsSharedCheckoutBusyError(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	home := t.TempDir()
	repo := filepath.Join(t.TempDir(), "shared-repo")
	check.NoError(t, os.MkdirAll(repo, 0o755), "mkdir repo")
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	git("init")
	git("config", "user.name", "Server Test")
	git("config", "user.email", "server@test.local")
	check.NoError(t, os.WriteFile(filepath.Join(repo, "main.txt"), []byte("v1\n"), 0o644), "write main.txt")
	git("add", ".")
	git("commit", "-m", "initial")
	git("branch", "feature-branch")

	adapter := mock.New(
		mock.WithInstanceID("mock"),
		mock.WithDefaultScript(mock.TurnScript{WaitForInterrupt: true}),
	)

	srv, err := server.Start(ctx, home, app.WithExtraAdapters(adapter), app.WithDisableCheckpoints(true))
	check.NoError(t, err, "start server")
	defer func() { check.NoError(t, srv.Close(), "close server") }()

	c, err := client.Dial(ctx, home)
	check.NoError(t, err, "dial server")
	defer c.Close()

	proj, _, err := c.RegisterProject(ctx, repo, "SharedRepo")
	check.NoError(t, err, "register project")

	holder, err := c.CreateThread(ctx, app.CreateThreadInput{
		ProjectID:      proj.ID,
		Title:          "Build API",
		InitialMessage: "keep running",
		ModelSelection: domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
	})
	check.NoError(t, err, "create holder thread")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tp, found, err := c.GetThread(ctx, holder.Thread.ID)
		check.NoError(t, err, "get holder thread")
		if found && len(tp.ProviderTurns) > 0 && tp.ProviderTurns[0].Status == domain.ProviderTurnRunning {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	_, err = c.RunStackedGitAction(ctx, forge.StackedGitRequest{
		Target: domain.WorkspaceTarget{ProjectID: proj.ID},
		Action: forge.StackedActionCommit,
	})
	if err == nil {
		t.Fatal("expected RunStackedGitAction to fail with shared checkout busy error")
	}
	if !errors.Is(err, orchestrator.ErrSharedCheckoutBusy) {
		t.Fatalf("RunStackedGitAction err = %v, want errors.Is(_, ErrSharedCheckoutBusy)", err)
	}
	if !errors.Is(err, orchestrator.ErrActiveRunInProgress) {
		t.Fatalf("RunStackedGitAction err = %v, want errors.Is(_, ErrActiveRunInProgress)", err)
	}

	cliMsg := usererr.Format(usererr.CLI, err)
	if !strings.Contains(cliMsg, `"Build API"`) || !strings.Contains(cliMsg, "xocode thread stop") || strings.Contains(cliMsg, "orchestrator:") {
		t.Fatalf("unexpected CLI formatted error: %q", cliMsg)
	}
	tuiMsg := usererr.Format(usererr.TUI, err)
	if !strings.Contains(tuiMsg, `"Build API"`) || !strings.Contains(tuiMsg, "/stop") || strings.Contains(tuiMsg, "orchestrator:") {
		t.Fatalf("unexpected TUI formatted error: %q", tuiMsg)
	}
}

func registerServerQueryAuthorizer(tb testing.TB, st *store.Store, onAction func(sqlite.AuthorizerActionCode, string, string) sqlite.AuthorizerReturnCode) {
	tb.Helper()
	ctx := context.Background()
	conn, err := st.DB().Conn(ctx)
	if err != nil {
		tb.Fatalf("borrow sqlite conn: %v", err)
	}
	if err := conn.Raw(func(driverConn any) error {
		reg, ok := driverConn.(sqlite.AuthorizerRegisterer)
		if !ok {
			return fmt.Errorf("driver does not implement AuthorizerRegisterer")
		}
		return reg.RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, arg1, arg2, _, _ string) sqlite.AuthorizerReturnCode {
			return onAction(action, arg1, arg2)
		})
	}); err != nil {
		_ = conn.Close()
		tb.Fatalf("register sqlite authorizer: %v", err)
	}
	if err := conn.Close(); err != nil {
		tb.Fatalf("return sqlite conn: %v", err)
	}
	tb.Cleanup(func() {
		c, err := st.DB().Conn(context.Background())
		if err != nil {
			return
		}
		_ = c.Raw(func(driverConn any) error {
			if reg, ok := driverConn.(sqlite.AuthorizerRegisterer); ok {
				return reg.RegisterAuthorizer(nil)
			}
			return nil
		})
		_ = c.Close()
	})
}

func seedReplayThreads(
	tb testing.TB,
	ctx context.Context,
	st *store.Store,
	projectID domain.ProjectID,
	count int,
	deletedIndex int,
	missingProjectionIndex int,
) (since int64, orderedIDs []domain.ThreadID, titles map[domain.ThreadID]string) {
	tb.Helper()
	now := time.Now().UTC().Truncate(time.Second)

	anchorID := domain.NewThreadID()
	anchorEv, err := domain.NewDomainEvent(domain.EventThreadCreated, anchorID, map[string]string{"title": "anchor"}, now)
	check.NoError(tb, err, "new anchor event")
	storedAnchor, err := st.Events().Append(ctx, nil, []domain.DomainEvent{anchorEv})
	check.NoError(tb, err, "append anchor event")
	since = storedAnchor[0].Sequence

	orderedIDs = make([]domain.ThreadID, 0, count)
	titles = make(map[domain.ThreadID]string, count)
	events := make([]domain.DomainEvent, 0, count)
	projections := make([]domain.ThreadProjection, 0, count)

	for i := range count {
		tid := domain.NewThreadID()
		orderedIDs = append(orderedIDs, tid)
		title := fmt.Sprintf("Replay Thread %03d", i)
		titles[tid] = title

		evType := domain.EventThreadMetadataUpdated
		if i == deletedIndex {
			evType = domain.EventThreadDeleted
		}
		ev, err := domain.NewDomainEvent(evType, tid, map[string]string{"title": title}, now.Add(time.Duration(i+1)*time.Millisecond))
		check.NoError(tb, err, "new replay event")
		events = append(events, ev)

		if i == missingProjectionIndex {
			continue
		}
		projections = append(projections, domain.ThreadProjection{
			Thread: domain.AppThread{
				ID:                 tid,
				ProjectID:          projectID,
				Title:              title,
				ProviderInstanceID: "mock",
				ModelSelection:     domain.ModelSelection{InstanceID: "mock", Model: "mock-1"},
				RuntimeMode:        domain.RuntimeModeApprovalRequired,
				InteractionMode:    domain.InteractionModeDefault,
				Lineage:            domain.ThreadLineage{RootThreadID: tid},
				CreatedAt:          now,
				UpdatedAt:          now.Add(time.Duration(i+1) * time.Millisecond),
			},
			Messages: []domain.ConversationMessage{
				{
					ID:        domain.NewMessageID(),
					ThreadID:  tid,
					Role:      domain.MessageRole("user"),
					Text:      strings.Repeat("message payload ", 32),
					CreatedAt: now,
					UpdatedAt: now,
				},
			},
			UpdatedAt: now.Add(time.Duration(i+1) * time.Millisecond),
		})
	}

	err = st.WithTx(ctx, func(tx *store.Tx) error {
		stored, err := tx.Events().Append(ctx, nil, events)
		if err != nil {
			return err
		}
		seqByID := make(map[domain.ThreadID]int64, len(stored))
		for _, se := range stored {
			seqByID[se.Event.ThreadID] = se.Sequence
		}
		for _, proj := range projections {
			if err := tx.Projections().UpsertWithSearchSync(ctx, proj, seqByID[proj.Thread.ID], store.SearchSyncPlan{Mode: store.SearchSyncSkip}); err != nil {
				return err
			}
		}
		return nil
	})
	check.NoError(tb, err, "seed replay threads")
	return since, orderedIDs, titles
}

func TestEventReplayBatchesProjectionReads(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	home := t.TempDir()
	srv, err := server.Start(ctx, home, app.WithExtraAdapters(mock.New()), app.WithDisableCheckpoints(true))
	check.NoError(t, err, "start")
	defer srv.Close()

	c, err := client.Dial(ctx, home)
	check.NoError(t, err, "dial")
	defer c.Close()

	project, _, err := c.EnsureProject(ctx, t.TempDir())
	check.NoError(t, err, "ensure project")

	const (
		totalThreads   = 150
		deletedIdx     = 42
		missingProjIdx = 117
	)
	since, orderedIDs, titles := seedReplayThreads(t, ctx, srv.App.Store(), project.ID, totalThreads, deletedIdx, missingProjIdx)

	var projectionReads atomic.Int64
	var denyProjectionRead atomic.Bool
	registerServerQueryAuthorizer(t, srv.App.Store(), func(action sqlite.AuthorizerActionCode, arg1, arg2 string) sqlite.AuthorizerReturnCode {
		if action == sqlite.AuthRead && arg1 == "thread_projections" && arg2 == "projection_json" {
			projectionReads.Add(1)
			if denyProjectionRead.Load() {
				return sqlite.AuthorizerDeny
			}
		}
		return sqlite.AuthorizerOK
	})

	replayed, unsub, err := c.SubscribeSince(ctx, since)
	check.NoError(t, err, "subscribe since")
	defer unsub()

	var prevSeq int64
	for i, wantID := range orderedIDs {
		var ev tui.Event
		select {
		case ev = <-replayed:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for replayed event %d: %v", i, ctx.Err())
		}
		if ev.ThreadID != wantID {
			t.Fatalf("event %d ThreadID = %s, want %s", i, ev.ThreadID, wantID)
		}
		if ev.DurableSequence <= prevSeq {
			t.Fatalf("event %d DurableSequence = %d, want > %d", i, ev.DurableSequence, prevSeq)
		}
		prevSeq = ev.DurableSequence
		if i == deletedIdx || i == missingProjIdx {
			if ev.Type != tui.EventThreadDeleted {
				t.Fatalf("event %d Type = %q, want %q", i, ev.Type, tui.EventThreadDeleted)
			}
			continue
		}
		if ev.Type != tui.EventThreadUpdated {
			t.Fatalf("event %d Type = %q, want %q", i, ev.Type, tui.EventThreadUpdated)
		}
		if ev.Projection == nil || ev.Projection.Thread.Title != titles[wantID] {
			t.Fatalf("event %d missing or mismatched projection: %+v", i, ev.Projection)
		}
		if ev.Shell == nil || ev.Shell.Title != titles[wantID] {
			t.Fatalf("event %d missing or mismatched shell: %+v", i, ev.Shell)
		}
	}
	unsub()

	if got := projectionReads.Load(); got != 1 {
		t.Fatalf("thread_projections.projection_json reads during replay = %d, want 1 batched query", got)
	}

	denyProjectionRead.Store(true)
	defer denyProjectionRead.Store(false)

	fallback, unsubFallback, err := c.SubscribeSince(ctx, since)
	check.NoError(t, err, "subscribe since with store error")
	defer unsubFallback()

	select {
	case ev := <-fallback:
		if ev.Type != tui.EventResync {
			t.Fatalf("expected EventResync on projection batch read error, got %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func BenchmarkEventReplay200Threads(b *testing.B) {
	ctx, cancel := context.WithCancel(b.Context())
	defer cancel()

	home := b.TempDir()
	srv, err := server.Start(ctx, home, app.WithExtraAdapters(mock.New()), app.WithDisableCheckpoints(true))
	check.NoError(b, err, "start")
	defer func() { _ = srv.Close() }()

	c, err := client.Dial(ctx, home)
	check.NoError(b, err, "dial")
	defer c.Close()

	project, _, err := c.EnsureProject(ctx, b.TempDir())
	check.NoError(b, err, "ensure project")

	const threadCount = 200
	since, _, _ := seedReplayThreads(b, ctx, srv.App.Store(), project.ID, threadCount, -1, -1)
	stateVer := srv.App.StateVersion()
	path := fmt.Sprintf("events?since=%d&state=%d", since, stateVer)

	var projectionReads atomic.Int64
	registerServerQueryAuthorizer(b, srv.App.Store(), func(action sqlite.AuthorizerActionCode, arg1, arg2 string) sqlite.AuthorizerReturnCode {
		if action == sqlite.AuthRead && arg1 == "thread_projections" && arg2 == "projection_json" {
			projectionReads.Add(1)
		}
		return sqlite.AuthorizerOK
	})

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		body, err := c.Request(ctx, path, nil)
		check.NoError(b, err, "request events")
		dec := json.NewDecoder(body)
		for range threadCount {
			var frame rpc.Frame
			check.NoError(b, dec.Decode(&frame), "decode frame")
			if frame.Event.Type != tui.EventThreadUpdated {
				b.Fatalf("unexpected event type %q", frame.Event.Type)
			}
		}
		_ = body.Close()
	}
	b.StopTimer()
	b.ReportMetric(float64(projectionReads.Load())/float64(b.N), "projection_reads/op")
}
