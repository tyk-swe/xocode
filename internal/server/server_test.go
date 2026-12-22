package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/rpc"
	"github.com/tyk-swe/xocode/internal/server"
	"github.com/tyk-swe/xocode/internal/testkit/check"
	"github.com/tyk-swe/xocode/internal/tui"
	"github.com/tyk-swe/xocode/internal/workflow"
)

type cwdProvider struct{ *mock.Adapter }

func (p cwdProvider) Probe(ctx context.Context) provider.ProbeResult {
	if _, err := os.Getwd(); err != nil {
		return provider.ProbeResult{InstanceID: p.InstanceID(), Error: err.Error()}
	}
	return p.Adapter.Probe(ctx)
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
	waitEvent(func(event tui.Event) bool {
		return event.ThreadID == created.Thread.ID && event.Projection != nil && len(event.Projection.ProviderTurns) > 0 && event.Projection.ProviderTurns[0].Status == domain.ProviderTurnRunning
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
			if run != "" || event.Projection == nil || len(event.Projection.RuntimeRequests) == 0 {
				continue
			}
			run = event.Projection.Thread.WorkflowOrigin.RunID
			detach()
			if err := <-result; !errors.Is(err, context.Canceled) {
				t.Fatalf("expected detach, got %v", err)
			}
			accept := domain.ApprovalAccept
			_, err := observer.Submit(ctx, domain.RuntimeRequestRespondCommand{
				BaseCommand: domain.NewBaseCommand(event.ThreadID, domain.CmdRuntimeRequestRespond),
				RequestID:   event.Projection.RuntimeRequests[0].ID, Decision: &accept,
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
