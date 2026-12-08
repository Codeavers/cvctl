package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeavers/cvctl/internal/agent"
	"github.com/codeavers/cvctl/internal/contract"
	"github.com/codeavers/cvctl/internal/deploy"
	"github.com/codeavers/cvctl/internal/hostcfg"
	"github.com/codeavers/cvctl/internal/instance"
	"github.com/codeavers/cvctl/internal/notify"
	"github.com/codeavers/cvctl/internal/output"
	"github.com/codeavers/cvctl/internal/state"
	"github.com/codeavers/cvctl/internal/sys"
	"github.com/codeavers/cvctl/internal/sys/systest"
)

type fakeDeployer struct {
	mu       sync.Mutex
	calls    []string
	onDeploy func(ctx context.Context, inst string, want state.Desired) (deploy.Result, error)
}

func (f *fakeDeployer) Deploy(ctx context.Context, inst string, want state.Desired, opts deploy.Options) (deploy.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, inst+":"+want.InfraCommit)
	if f.onDeploy != nil {
		return f.onDeploy(ctx, inst, want)
	}
	return deploy.Result{Status: state.StatusOK, ID: "test-deploy"}, nil
}

type fakeSource struct {
	desired state.Desired
	err     error
}

func (f *fakeSource) Desired(ctx context.Context, d *instance.Decisions) (state.Desired, error) {
	if f.err != nil {
		return state.Desired{}, f.err
	}
	return f.desired, nil
}

type fakeNotifier struct {
	mu       sync.Mutex
	attempts int
	messages []notify.Message
	onSend   func(notify.Message) error
}

func (f *fakeNotifier) Send(ctx context.Context, msg notify.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	if f.onSend != nil {
		if err := f.onSend(msg); err != nil {
			return err
		}
	}
	f.messages = append(f.messages, msg)
	return nil
}

func TestAgentDeploysOnChange(t *testing.T) {
	fsys := systest.NewFS()
	store := state.NewStore(fsys, "/var/lib/cvctl")
	dep := &fakeDeployer{}
	notif := &fakeNotifier{}
	var out bytes.Buffer

	now := time.Now()
	st := &state.State{
		Instance: "demo-dev",
		Status:   state.StatusOK,
		Current: &state.Desired{
			InfraCommit: "commit-1",
		},
		UpdatedAt: now,
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	cfg := agent.Config{
		Interval: time.Minute,
		Store:    store,
		Deployer: dep,
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			return &fakeSource{
				desired: state.Desired{InfraCommit: "commit-2"},
			}
		},
		Notify: notif,
		Out:    &out,
		Once:   true,
	}

	ctx := context.Background()
	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	dep.mu.Lock()
	calls := dep.calls
	dep.mu.Unlock()

	if len(calls) != 1 || calls[0] != "demo-dev:commit-2" {
		t.Fatalf("expected deploy of demo-dev:commit-2, got %v", calls)
	}

	logStr := out.String()
	if !strings.Contains(logStr, `"action":"deploy"`) {
		t.Fatalf("expected log to contain action:deploy, got:\n%s", logStr)
	}
	var logEntry agent.DecisionLog
	if err := json.Unmarshal([]byte(strings.TrimSpace(logStr)), &logEntry); err != nil {
		t.Fatalf("unmarshal decision log line: %v", err)
	}
	if logEntry.Action != "deploy" || logEntry.Instance != "demo-dev" {
		t.Fatalf("unexpected log entry: %+v", logEntry)
	}
}

func TestAgentSkipsPausedAndFailedHash(t *testing.T) {
	fsys := systest.NewFS()
	store := state.NewStore(fsys, "/var/lib/cvctl")
	dep := &fakeDeployer{}
	notif := &fakeNotifier{}
	var out bytes.Buffer

	wantPaused := state.Desired{InfraCommit: "commit-paused"}
	stPaused := &state.State{
		Instance:       "paused-app",
		Status:         state.StatusPaused,
		Current:        &wantPaused,
		PausedWantHash: wantPaused.Hash(),
		PausedReason:   "manual pause",
		UpdatedAt:      time.Now(),
	}
	if err := store.Save(stPaused); err != nil {
		t.Fatal(err)
	}

	wantFailed := state.Desired{InfraCommit: "commit-failed"}
	stFailed := &state.State{
		Instance:   "failed-app",
		Status:     state.StatusFailed,
		Current:    &state.Desired{InfraCommit: "commit-old"},
		FailedHash: wantFailed.Hash(),
		UpdatedAt:  time.Now(),
	}
	if err := store.Save(stFailed); err != nil {
		t.Fatal(err)
	}

	cfg := agent.Config{
		Interval: time.Minute,
		Store:    store,
		Deployer: dep,
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			if d.Instance == "paused-app" {
				return &fakeSource{desired: wantPaused}
			}
			return &fakeSource{desired: wantFailed}
		},
		Notify: notif,
		Out:    &out,
		Once:   true,
	}

	ctx := context.Background()
	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	dep.mu.Lock()
	calls := dep.calls
	dep.mu.Unlock()

	if len(calls) != 0 {
		t.Fatalf("expected 0 deploy calls, got %v", calls)
	}

	logStr := out.String()
	lines := strings.Split(strings.TrimSpace(logStr), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected at least 2 log lines, got: %s", logStr)
	}
	for _, l := range lines {
		var entry agent.DecisionLog
		if err := json.Unmarshal([]byte(l), &entry); err != nil {
			t.Fatalf("unmarshal line %q: %v", l, err)
		}
		if entry.Action != "skip" {
			t.Fatalf("expected action:skip, got %+v", entry)
		}
	}
}

func TestAgentRetriesBlocked(t *testing.T) {
	fsys := systest.NewFS()
	store := state.NewStore(fsys, "/var/lib/cvctl")
	dep := &fakeDeployer{}
	notif := &fakeNotifier{}
	var out bytes.Buffer

	want := state.Desired{InfraCommit: "commit-blocked"}
	stBlocked := &state.State{
		Instance:  "blocked-app",
		Status:    state.StatusBlocked,
		Blocked:   []string{"SECRET_KEY"},
		Current:   &want,
		UpdatedAt: time.Now(),
	}
	if err := store.Save(stBlocked); err != nil {
		t.Fatal(err)
	}

	cfg := agent.Config{
		Interval: time.Minute,
		Store:    store,
		Deployer: dep,
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			return &fakeSource{desired: want}
		},
		Notify: notif,
		Out:    &out,
		Once:   true,
	}

	ctx := context.Background()
	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	dep.mu.Lock()
	calls := dep.calls
	dep.mu.Unlock()

	if len(calls) != 1 || calls[0] != "blocked-app:commit-blocked" {
		t.Fatalf("expected deploy call for blocked instance, got %v", calls)
	}

	logStr := out.String()
	if !strings.Contains(logStr, `"action":"deploy"`) {
		t.Fatalf("expected action:deploy in log, got: %s", logStr)
	}
}

func TestAgentOneInstanceErrorDoesNotStopOthers(t *testing.T) {
	fsys := systest.NewFS()
	store := state.NewStore(fsys, "/var/lib/cvctl")
	dep := &fakeDeployer{}
	notif := &fakeNotifier{}
	var out bytes.Buffer

	st1 := &state.State{
		Instance:  "bad-app",
		Status:    state.StatusOK,
		Current:   &state.Desired{InfraCommit: "commit-1"},
		UpdatedAt: time.Now(),
	}
	st2 := &state.State{
		Instance:  "good-app",
		Status:    state.StatusOK,
		Current:   &state.Desired{InfraCommit: "commit-old"},
		UpdatedAt: time.Now(),
	}
	if err := store.Save(st1); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(st2); err != nil {
		t.Fatal(err)
	}

	cfg := agent.Config{
		Interval: time.Minute,
		Store:    store,
		Deployer: dep,
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			if inst == "bad-app" {
				return nil, nil, errors.New("cannot read cvctl.env")
			}
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			return &fakeSource{desired: state.Desired{InfraCommit: "commit-new"}}
		},
		Notify: notif,
		Out:    &out,
		Once:   true,
	}

	cfg.Interval = 5 * time.Millisecond
	cfg.Once = false

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()

	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	dep.mu.Lock()
	calls := dep.calls
	dep.mu.Unlock()

	if len(calls) < 2 {
		t.Fatalf("expected at least 2 ticks to run for good-app, got %v", calls)
	}

	notif.mu.Lock()
	notifCount := len(notif.messages)
	notif.mu.Unlock()
	if notifCount != 1 {
		t.Fatalf("expected deduplication: notification count should be 1 across ticks, got %d", notifCount)
	}
}

func TestAgentPanicRecoveryPerInstance(t *testing.T) {
	fsys := systest.NewFS()
	store := state.NewStore(fsys, "/var/lib/cvctl")
	dep := &fakeDeployer{}
	notif := &fakeNotifier{}
	var out bytes.Buffer

	st1 := &state.State{
		Instance:  "panic-app",
		Status:    state.StatusOK,
		Current:   &state.Desired{InfraCommit: "commit-1"},
		UpdatedAt: time.Now(),
	}
	st2 := &state.State{
		Instance:  "good-app",
		Status:    state.StatusOK,
		Current:   &state.Desired{InfraCommit: "commit-old"},
		UpdatedAt: time.Now(),
	}
	if err := store.Save(st1); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(st2); err != nil {
		t.Fatal(err)
	}

	cfg := agent.Config{
		Interval: time.Minute,
		Store:    store,
		Deployer: dep,
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			if inst == "panic-app" {
				panic("database exploded")
			}
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			return &fakeSource{desired: state.Desired{InfraCommit: "commit-new"}}
		},
		Notify: notif,
		Out:    &out,
		Once:   true,
	}

	ctx := context.Background()
	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	dep.mu.Lock()
	calls := dep.calls
	dep.mu.Unlock()

	if len(calls) != 1 || calls[0] != "good-app:commit-new" {
		t.Fatalf("expected good-app to deploy despite panic in panic-app, got %v", calls)
	}

	logStr := out.String()
	if !strings.Contains(logStr, `"action":"error"`) || !strings.Contains(logStr, `"reason":"panic: database exploded"`) {
		t.Fatalf("expected log to contain panic reason, got: %s", logStr)
	}

	notif.mu.Lock()
	msgs := notif.messages
	notif.mu.Unlock()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Text, "panic: database exploded") {
		t.Fatalf("expected notification for panic, got: %v", msgs)
	}
}

func TestAgentDeployErrorHandledAndDeduped(t *testing.T) {
	fsys := systest.NewFS()
	store := state.NewStore(fsys, "/var/lib/cvctl")
	dep := &fakeDeployer{
		onDeploy: func(ctx context.Context, inst string, want state.Desired) (deploy.Result, error) {
			return deploy.Result{}, errors.New("compose up failed: container died")
		},
	}
	notif := &fakeNotifier{}
	var out bytes.Buffer

	st := &state.State{
		Instance:  "fail-app",
		Status:    state.StatusOK,
		Current:   &state.Desired{InfraCommit: "commit-1"},
		UpdatedAt: time.Now(),
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	cfg := agent.Config{
		Interval: time.Minute,
		Store:    store,
		Deployer: dep,
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			return &fakeSource{desired: state.Desired{InfraCommit: "commit-2"}}
		},
		Notify: notif,
		Out:    &out,
		Once:   true,
	}

	ctx := context.Background()
	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	logStr := out.String()
	if !strings.Contains(logStr, `"action":"error"`) || !strings.Contains(logStr, "compose up failed: container died") {
		t.Fatalf("expected deploy error in log, got: %s", logStr)
	}

	notif.mu.Lock()
	msgs := notif.messages
	notif.mu.Unlock()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Text, "compose up failed: container died") {
		t.Fatalf("expected 1 notification for deploy error, got: %v", msgs)
	}

	// Verify success logs Result status
	out.Reset()
	dep.onDeploy = func(ctx context.Context, inst string, want state.Desired) (deploy.Result, error) {
		return deploy.Result{Status: state.StatusOK, ID: "deploy-123"}, nil
	}
	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	logStr = out.String()
	if !strings.Contains(logStr, `"action":"deploy"`) || !strings.Contains(logStr, `"reason":"OK"`) {
		t.Fatalf("expected action:deploy with reason:OK, got: %s", logStr)
	}
}

func TestAgentDeployCancelledOnContextDone(t *testing.T) {
	fsys := systest.NewFS()
	store := state.NewStore(fsys, "/var/lib/cvctl")
	notif := &fakeNotifier{}
	var out bytes.Buffer

	st1 := &state.State{
		Instance:  "app-1",
		Status:    state.StatusOK,
		Current:   &state.Desired{InfraCommit: "commit-1"},
		UpdatedAt: time.Now(),
	}
	st2 := &state.State{
		Instance:  "app-2",
		Status:    state.StatusOK,
		Current:   &state.Desired{InfraCommit: "commit-1"},
		UpdatedAt: time.Now(),
	}
	if err := store.Save(st1); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(st2); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var deployCtxErr error
	dep := &fakeDeployer{
		onDeploy: func(dCtx context.Context, inst string, want state.Desired) (deploy.Result, error) {
			if inst == "app-1" {
				cancel()
				deployCtxErr = dCtx.Err()
			}
			return deploy.Result{Status: state.StatusOK}, nil
		},
	}

	cfg := agent.Config{
		Interval: time.Minute,
		Store:    store,
		Deployer: dep,
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			return &fakeSource{desired: state.Desired{InfraCommit: "commit-2"}}
		},
		Notify: notif,
		Out:    &out,
		Once:   false,
	}

	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	if !errors.Is(deployCtxErr, context.Canceled) {
		t.Fatalf("expected the deploy context to be cancelled with the parent, got: %v", deployCtxErr)
	}

	dep.mu.Lock()
	calls := dep.calls
	dep.mu.Unlock()

	if len(calls) != 1 || calls[0] != "app-1:commit-2" {
		t.Fatalf("expected only app-1 to deploy and loop to stop before app-2, got %v", calls)
	}
}

type fakeStoreWithLoadErr struct {
	agent.Store
	loadErr error
}

func (s *fakeStoreWithLoadErr) Load(inst string) (*state.State, error) {
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	return s.Store.Load(inst)
}

func TestAgentStateLoadErrorDeduped(t *testing.T) {
	fsys := systest.NewFS()
	baseStore := state.NewStore(fsys, "/var/lib/cvctl")
	st := &state.State{
		Instance:  "bad-load-app",
		Status:    state.StatusOK,
		Current:   &state.Desired{InfraCommit: "commit-1"},
		UpdatedAt: time.Now(),
	}
	if err := baseStore.Save(st); err != nil {
		t.Fatal(err)
	}

	store := &fakeStoreWithLoadErr{
		Store:   baseStore,
		loadErr: errors.New("cannot decode state JSON"),
	}

	dep := &fakeDeployer{}
	notif := &fakeNotifier{}
	var out bytes.Buffer

	cfg := agent.Config{
		Interval: 5 * time.Millisecond,
		Store:    store,
		Deployer: dep,
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			return &fakeSource{desired: state.Desired{InfraCommit: "commit-2"}}
		},
		Notify: notif,
		Out:    &out,
		Once:   false,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()

	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	logStr := out.String()
	if !strings.Contains(logStr, `"action":"error"`) || !strings.Contains(logStr, "cannot load state: cannot decode state JSON") {
		t.Fatalf("expected state load error in log, got: %s", logStr)
	}

	notif.mu.Lock()
	count := len(notif.messages)
	notif.mu.Unlock()

	if count != 1 {
		t.Fatalf("expected state load error to be notified exactly once across ticks, got %d", count)
	}
}

func agentHost(t *testing.T, kv ...string) *hostcfg.Config {
	t.Helper()
	h := hostcfg.NewConfig()
	for i := 0; i < len(kv); i += 2 {
		if err := h.Set(kv[i], kv[i+1]); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func seedOK(t *testing.T, store *state.Store, insts ...string) {
	t.Helper()
	for _, inst := range insts {
		if err := store.Save(&state.State{Instance: inst, Status: state.StatusOK, Current: &state.Desired{InfraCommit: "commit-1"}}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAgentDeployTimeoutDoesNotStopNextInstance(t *testing.T) {
	store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
	seedOK(t, store, "app-a", "app-b")
	var out bytes.Buffer
	notif := &fakeNotifier{}
	dep := &fakeDeployer{
		onDeploy: func(ctx context.Context, inst string, want state.Desired) (deploy.Result, error) {
			if inst == "app-a" {
				<-ctx.Done()
				return deploy.Result{}, errors.New("killed")
			}
			return deploy.Result{Status: state.StatusOK}, nil
		},
	}
	cfg := agent.Config{
		Store: store, Deployer: dep, Notify: notif, Out: &out, Once: true,
		Host: agentHost(t, "TIMEOUT_DEPLOY", "50ms"),
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			return &fakeSource{desired: state.Desired{InfraCommit: "commit-2"}}
		},
	}
	if err := agent.Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(dep.calls) != 2 || dep.calls[1] != "app-b:commit-2" {
		t.Fatalf("app-b must deploy after app-a timed out, got %v", dep.calls)
	}
	if !strings.Contains(out.String(), "E_TIMEOUT: deploy timed out after 50ms") {
		t.Fatalf("expected E_TIMEOUT naming the deploy step, got:\n%s", out.String())
	}
	if len(notif.messages) != 1 || !strings.Contains(notif.messages[0].Text, "E_TIMEOUT") {
		t.Fatalf("expected one E_TIMEOUT notification, got %+v", notif.messages)
	}
}

type blockingSource struct{}

func (blockingSource) Desired(ctx context.Context, d *instance.Decisions) (state.Desired, error) {
	<-ctx.Done()
	return state.Desired{}, errors.New("killed")
}

func TestAgentShutdownDuringFetchSendsNoError(t *testing.T) {
	store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
	seedOK(t, store, "app-a")
	var out bytes.Buffer
	notif := &fakeNotifier{}
	ctx, cancel := context.WithCancel(context.Background())
	cfg := agent.Config{
		Store: store, Deployer: &fakeDeployer{}, Notify: notif, Out: &out, Once: true,
		Host: agentHost(t, "TIMEOUT_FETCH", "1m"),
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			time.AfterFunc(10*time.Millisecond, cancel)
			return blockingSource{}
		},
	}
	if err := agent.Run(ctx, cfg); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(notif.messages) != 0 {
		t.Fatalf("messages = %+v", notif.messages)
	}
	if strings.Contains(out.String(), `"action":"error"`) {
		t.Fatalf("log = %s", out.String())
	}
}

func TestAgentShutdownKeepsUnrelatedErrors(t *testing.T) {
	store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
	seedOK(t, store, "app-a")
	var out bytes.Buffer
	notif := &fakeNotifier{}
	ctx, cancel := context.WithCancel(context.Background())
	cfg := agent.Config{
		Store: store, Deployer: &fakeDeployer{}, Notify: notif, Out: &out, Once: true,
		Host: agentHost(t, "TIMEOUT_FETCH", "1m"),
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			cancel()
			return nil, nil, errors.New("bad contract")
		},
		Sources: func(d *instance.Decisions) deploy.Source { return blockingSource{} },
	}
	if err := agent.Run(ctx, cfg); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(notif.messages) != 1 || !strings.Contains(notif.messages[0].Text, "bad contract") {
		t.Fatalf("messages = %+v", notif.messages)
	}
}

func TestAgentFetchTimeout(t *testing.T) {
	store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
	seedOK(t, store, "app-a")
	var out bytes.Buffer
	dep := &fakeDeployer{}
	cfg := agent.Config{
		Store: store, Deployer: dep, Out: &out, Once: true,
		Host: agentHost(t, "TIMEOUT_FETCH", "50ms"),
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source { return blockingSource{} },
	}
	if err := agent.Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(dep.calls) != 0 {
		t.Fatalf("no deploy expected, got %v", dep.calls)
	}
	if !strings.Contains(out.String(), "E_TIMEOUT: fetch timed out after 50ms") {
		t.Fatalf("expected E_TIMEOUT naming the fetch step, got:\n%s", out.String())
	}
}

func TestAgentRecoversDeployingOnStartup(t *testing.T) {
	oldLock := sys.LockFile
	t.Cleanup(func() { sys.LockFile = oldLock })
	sys.LockFile = systest.NewFakeLocker().LockFile
	store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
	cur := state.Desired{InfraCommit: "commit-1"}
	if err := store.Save(&state.State{Instance: "with-current", Status: state.StatusDeploying, Current: &cur}); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&state.State{Instance: "fresh", Status: state.StatusDeploying, PriorStatus: state.StatusBlocked}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cfg := agent.Config{
		Store: store, Deployer: &fakeDeployer{}, Out: &out, Once: true,
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return nil, nil, errors.New("skip")
		},
	}
	if err := agent.Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	for inst, want := range map[string]state.Status{"with-current": state.StatusOK, "fresh": state.StatusBlocked} {
		st, err := store.Load(inst)
		if err != nil {
			t.Fatal(err)
		}
		if st.Status != want {
			t.Fatalf("%s: status %s, want %s", inst, st.Status, want)
		}
		hist, err := store.History(inst, 5)
		if err != nil || len(hist) != 1 || hist[0].Kind != "interrupted" {
			t.Fatalf("%s: expected one interrupted history entry, got %v (%v)", inst, hist, err)
		}
	}
}

func TestAgentDeployLockedIsSkippedWithoutNotification(t *testing.T) {
	store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
	seedOK(t, store, "demo-dev")
	notif := &fakeNotifier{}
	var out bytes.Buffer
	dep := &fakeDeployer{
		onDeploy: func(ctx context.Context, inst string, want state.Desired) (deploy.Result, error) {
			return deploy.Result{}, &output.Error{
				Code:    "E_INSTANCE_LOCKED",
				Message: `instance "demo-dev" is locked`,
				Hint:    "another cvctl operation is running on demo-dev; retry later",
			}
		},
	}
	cfg := agent.Config{
		Store: store, Deployer: dep, Notify: notif, Out: &out, Once: true,
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			return &fakeSource{desired: state.Desired{InfraCommit: "commit-2"}}
		},
	}
	if err := agent.Run(context.Background(), cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}
	if len(notif.messages) != 0 {
		t.Fatalf("expected 0 notifications for locked instance, got %+v", notif.messages)
	}
	var entry agent.DecisionLog
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &entry); err != nil {
		t.Fatalf("unmarshal decision log: %v (raw: %q)", err, out.String())
	}
	if entry.Instance != "demo-dev" || entry.Action != "skip" || !strings.Contains(strings.ToLower(entry.Reason), "locked") {
		t.Fatalf("expected skip decision with reason containing locked, got %+v", entry)
	}
}

type cancelSource struct {
	cancel context.CancelFunc
}

func (c cancelSource) Desired(ctx context.Context, d *instance.Decisions) (state.Desired, error) {
	c.cancel()
	return state.Desired{}, ctx.Err()
}

func TestAgentLockedInstanceNotifiesOnceAfterLockNoticeAfter(t *testing.T) {
	store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
	seedOK(t, store, "demo-dev")
	notif := &fakeNotifier{}
	var out syncBuffer

	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tickTimes := []time.Time{
		t0,
		t0.Add(agent.LockNoticeAfter - time.Second),
		t0.Add(agent.LockNoticeAfter),
		t0.Add(agent.LockNoticeAfter + time.Minute),
	}
	lockedErr := &output.Error{
		Code:    "E_INSTANCE_LOCKED",
		Message: `instance "demo-dev" is locked`,
		Hint:    "another cvctl operation is running on demo-dev; retry later",
	}

	var mu sync.Mutex
	now := t0
	tick := 0
	var countsAfterTick []int

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dep := &fakeDeployer{
		onDeploy: func(ctx context.Context, inst string, want state.Desired) (deploy.Result, error) {
			return deploy.Result{}, lockedErr
		},
	}

	cfg := agent.Config{
		Interval: time.Millisecond,
		Store:    store,
		Deployer: dep,
		Notify:   notif,
		Out:      &out,
		Once:     false,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			mu.Lock()
			defer mu.Unlock()
			if tick > 0 {
				notif.mu.Lock()
				countsAfterTick = append(countsAfterTick, len(notif.messages))
				notif.mu.Unlock()
			}
			if tick >= len(tickTimes) {
				return cancelSource{cancel: cancel}
			}
			now = tickTimes[tick]
			tick++
			return &fakeSource{desired: state.Desired{InfraCommit: "commit-2"}}
		},
	}

	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	wantCounts := []int{0, 0, 1, 1}
	if len(countsAfterTick) != len(wantCounts) {
		t.Fatalf("expected %d ticks recorded, got %v", len(wantCounts), countsAfterTick)
	}
	for i, want := range wantCounts {
		if countsAfterTick[i] != want {
			t.Fatalf("after tick %d: notification count = %d, want %d (all: %v)\nlog:\n%s", i, countsAfterTick[i], want, countsAfterTick, out.String())
		}
	}

	notif.mu.Lock()
	msgs := notif.messages
	notif.mu.Unlock()
	if len(msgs) != 1 || msgs[0].Level != "error" || msgs[0].Text != lockedErr.Error() {
		t.Fatalf("expected 1 error notification with text %q, got %+v", lockedErr.Error(), msgs)
	}
}

func TestAgentLockedFirstSeenResetsAfterDeploy(t *testing.T) {
	store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
	seedOK(t, store, "demo-dev")
	notif := &fakeNotifier{}
	var out syncBuffer

	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tickTimes := []time.Time{
		t0,
		t0.Add(time.Minute),
		t0.Add(agent.LockNoticeAfter),
	}
	lockedErr := &output.Error{
		Code:    "E_INSTANCE_LOCKED",
		Message: `instance "demo-dev" is locked`,
		Hint:    "another cvctl operation is running on demo-dev; retry later",
	}

	var mu sync.Mutex
	now := t0
	tick := 0

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dep := &fakeDeployer{
		onDeploy: func(ctx context.Context, inst string, want state.Desired) (deploy.Result, error) {
			mu.Lock()
			curTick := tick - 1
			mu.Unlock()
			if curTick == 1 {
				return deploy.Result{Status: state.StatusOK, ID: "deploy-ok"}, nil
			}
			return deploy.Result{}, lockedErr
		},
	}

	cfg := agent.Config{
		Interval: time.Millisecond,
		Store:    store,
		Deployer: dep,
		Notify:   notif,
		Out:      &out,
		Once:     false,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			mu.Lock()
			defer mu.Unlock()
			if tick >= len(tickTimes) {
				return cancelSource{cancel: cancel}
			}
			now = tickTimes[tick]
			tick++
			return &fakeSource{desired: state.Desired{InfraCommit: "commit-2"}}
		},
	}

	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	notif.mu.Lock()
	msgs := notif.messages
	notif.mu.Unlock()
	if len(msgs) != 0 {
		t.Fatalf("expected 0 notifications when lock first-seen resets after successful deploy, got %+v", msgs)
	}
	if strings.Contains(out.String(), `"action":"error"`) {
		t.Fatalf("expected no error decision in log, got:\n%s", out.String())
	}
}

func TestAgentTransientRegistryErrorNotifiesOnceAfterFetchErrorNoticeAfter(t *testing.T) {
	store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
	seedOK(t, store, "demo-dev")
	notif := &fakeNotifier{}
	var out syncBuffer

	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tickTimes := []time.Time{
		t0,
		t0.Add(agent.FetchErrorNoticeAfter - time.Second),
		t0.Add(agent.FetchErrorNoticeAfter),
		t0.Add(agent.FetchErrorNoticeAfter + time.Minute),
	}
	regErr := &output.Error{
		Code:    "E_REGISTRY_RESOLVE",
		Message: "cannot reach registry ghcr.io",
		Hint:    "check registry connectivity and credentials",
	}

	var mu sync.Mutex
	now := t0
	tick := 0
	var countsAfterTick []int
	var loggedOnTick0 bool

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := agent.Config{
		Interval: time.Millisecond,
		Store:    store,
		Deployer: &fakeDeployer{},
		Notify:   notif,
		Out:      &out,
		Once:     false,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			mu.Lock()
			defer mu.Unlock()
			if tick == 1 {
				loggedOnTick0 = strings.Contains(out.String(), "E_REGISTRY_RESOLVE: cannot reach registry ghcr.io")
			}
			if tick > 0 {
				notif.mu.Lock()
				countsAfterTick = append(countsAfterTick, len(notif.messages))
				notif.mu.Unlock()
			}
			if tick >= len(tickTimes) {
				return cancelSource{cancel: cancel}
			}
			now = tickTimes[tick]
			tick++
			return &fakeSource{err: regErr}
		},
	}

	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	if !loggedOnTick0 {
		t.Fatalf("expected error logged to journal on tick 0, got:\n%s", out.String())
	}
	wantCounts := []int{0, 0, 1, 1}
	if len(countsAfterTick) != len(wantCounts) {
		t.Fatalf("expected %d ticks recorded, got %v", len(wantCounts), countsAfterTick)
	}
	for i, want := range wantCounts {
		if countsAfterTick[i] != want {
			t.Fatalf("after tick %d: notification count = %d, want %d (all: %v)\nlog:\n%s", i, countsAfterTick[i], want, countsAfterTick, out.String())
		}
	}

	notif.mu.Lock()
	msgs := notif.messages
	notif.mu.Unlock()
	if len(msgs) != 1 || msgs[0].Level != "error" || msgs[0].Title != "registry ghcr.io unreachable" || msgs[0].Text != regErr.Error() {
		t.Fatalf("unexpected notifications: %+v", msgs)
	}
}

func TestAgentTransientRegistryErrorCoalescesAcrossInstances(t *testing.T) {
	store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
	seedOK(t, store, "app-a")
	seedOK(t, store, "app-b")
	notif := &fakeNotifier{}
	var out syncBuffer

	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tickTimes := []time.Time{
		t0,
		t0.Add(agent.FetchErrorNoticeAfter),
		t0.Add(agent.FetchErrorNoticeAfter + time.Minute),
	}
	errA := &output.Error{
		Code:    "E_REGISTRY_RESOLVE",
		Message: "cannot reach registry ghcr.io",
		Hint:    "check registry connectivity and credentials",
	}
	errB := &output.Error{
		Code:    "E_INFRA_ARTIFACT",
		Message: "HTTP 503 resolving ghcr.io/org/infra:dev",
		Hint:    "check the artifact reference and registry credentials",
	}

	var mu sync.Mutex
	now := t0
	tick := 0

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := agent.Config{
		Interval: time.Millisecond,
		Store:    store,
		Deployer: &fakeDeployer{},
		Notify:   notif,
		Out:      &out,
		Once:     false,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			mu.Lock()
			defer mu.Unlock()
			if d.Instance == "app-a" {
				if tick >= len(tickTimes) {
					return cancelSource{cancel: cancel}
				}
				now = tickTimes[tick]
				tick++
				return &fakeSource{err: errA}
			}
			return &fakeSource{err: errB}
		},
	}

	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	notif.mu.Lock()
	msgs := notif.messages
	notif.mu.Unlock()
	if len(msgs) != 1 || msgs[0].Title != "registry ghcr.io unreachable" {
		t.Fatalf("expected exactly 1 coalesced notification for ghcr.io, got %+v", msgs)
	}
}

func TestAgentTransientRegistryErrorResetsOnCleanTick(t *testing.T) {
	store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
	seedOK(t, store, "demo-dev")
	notif := &fakeNotifier{}
	var out syncBuffer

	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tickTimes := []time.Time{
		t0,
		t0.Add(time.Minute),
		t0.Add(agent.FetchErrorNoticeAfter),
	}
	regErr := &output.Error{
		Code:    "E_REGISTRY_RESOLVE",
		Message: "cannot reach registry ghcr.io",
		Hint:    "check registry connectivity and credentials",
	}

	var mu sync.Mutex
	now := t0
	tick := 0

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := agent.Config{
		Interval: time.Millisecond,
		Store:    store,
		Deployer: &fakeDeployer{},
		Notify:   notif,
		Out:      &out,
		Once:     false,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			mu.Lock()
			defer mu.Unlock()
			if tick >= len(tickTimes) {
				return cancelSource{cancel: cancel}
			}
			curTick := tick
			now = tickTimes[tick]
			tick++
			if curTick == 1 {
				return &fakeSource{desired: state.Desired{InfraCommit: "commit-1"}}
			}
			return &fakeSource{err: regErr}
		},
	}

	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	notif.mu.Lock()
	msgs := notif.messages
	notif.mu.Unlock()
	if len(msgs) != 0 {
		t.Fatalf("expected 0 notifications when registry outage resets on clean tick, got %+v", msgs)
	}
}

func TestAgentPermanentFetchErrorsNotifyImmediately(t *testing.T) {
	cases := []struct {
		name string
		err  *output.Error
	}{
		{
			name: "registry 401",
			err:  &output.Error{Code: "E_REGISTRY_RESOLVE", Message: "HTTP 401 resolving ghcr.io/org/app:dev", Hint: "check token"},
		},
		{
			name: "registry 403",
			err:  &output.Error{Code: "E_REGISTRY_RESOLVE", Message: "HTTP 403 resolving ghcr.io/org/app:dev", Hint: "check token"},
		},
		{
			name: "registry 404",
			err:  &output.Error{Code: "E_REGISTRY_RESOLVE", Message: "HTTP 404 resolving ghcr.io/org/app:dev", Hint: "verify tag"},
		},
		{
			name: "registry syntax",
			err:  &output.Error{Code: "E_REGISTRY_RESOLVE", Message: "cannot reach registry ghcr.io", Hint: "check image and tag syntax"},
		},
		{
			name: "artifact 401",
			err:  &output.Error{Code: "E_INFRA_ARTIFACT", Message: "HTTP 401 resolving ghcr.io/org/infra:dev", Hint: "check credentials"},
		},
		{
			name: "artifact manifest 401",
			err:  &output.Error{Code: "E_INFRA_ARTIFACT", Message: "HTTP 401 reading manifest ghcr.io/org/infra", Hint: "check credentials"},
		},
		{
			name: "artifact manifest decode",
			err:  &output.Error{Code: "E_INFRA_ARTIFACT", Message: "reading manifest ghcr.io/org/infra: json: cannot unmarshal string into Go struct field Manifest.schemaVersion of type int64", Hint: "check the artifact reference"},
		},
		{
			name: "artifact image decode",
			err:  &output.Error{Code: "E_INFRA_ARTIFACT", Message: "reading artifact ghcr.io/org/infra: unexpected end of JSON input", Hint: "check the artifact reference"},
		},
		{
			name: "artifact not contract",
			err:  &output.Error{Code: "E_INFRA_ARTIFACT", Message: "artifact is not a cvctl contract", Hint: "publish it with cvctl publish"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
			seedOK(t, store, "demo-dev")
			notif := &fakeNotifier{}
			var out syncBuffer

			cfg := agent.Config{
				Store: store, Deployer: &fakeDeployer{}, Notify: notif, Out: &out, Once: true,
				Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
					return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
				},
				Sources: func(d *instance.Decisions) deploy.Source {
					return &fakeSource{err: tc.err}
				},
			}
			if err := agent.Run(context.Background(), cfg); err != nil {
				t.Fatalf("agent.Run failed: %v", err)
			}
			if len(notif.messages) != 1 || notif.messages[0].Level != "error" || notif.messages[0].Text != tc.err.Error() {
				t.Fatalf("expected 1 immediate error notification, got %+v", notif.messages)
			}
		})
	}
}

func TestAgentFetchTimeoutNotifiesOnceAfterFetchErrorNoticeAfter(t *testing.T) {
	t.Run("notifies once after threshold", func(t *testing.T) {
		store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
		seedOK(t, store, "demo-dev")
		notif := &fakeNotifier{}
		var out syncBuffer

		t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		tickTimes := []time.Time{
			t0,
			t0.Add(agent.FetchErrorNoticeAfter - time.Second),
			t0.Add(agent.FetchErrorNoticeAfter),
			t0.Add(agent.FetchErrorNoticeAfter + time.Minute),
		}
		timeoutErr := &output.Error{
			Code:    "E_TIMEOUT",
			Message: "fetch timed out after 50ms",
			Hint:    "increase CVCTL_TIMEOUT_FETCH in /etc/cvctl/host.env",
		}

		var mu sync.Mutex
		now := t0
		tick := 0
		var countsAfterTick []int
		var loggedOnTick0 bool

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cfg := agent.Config{
			Interval: time.Millisecond,
			Store:    store,
			Deployer: &fakeDeployer{},
			Notify:   notif,
			Out:      &out,
			Once:     false,
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
			Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
				return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
			},
			Sources: func(d *instance.Decisions) deploy.Source {
				mu.Lock()
				defer mu.Unlock()
				if tick == 1 {
					loggedOnTick0 = strings.Contains(out.String(), "E_TIMEOUT: fetch timed out after 50ms")
				}
				if tick > 0 {
					notif.mu.Lock()
					countsAfterTick = append(countsAfterTick, len(notif.messages))
					notif.mu.Unlock()
				}
				if tick >= len(tickTimes) {
					return cancelSource{cancel: cancel}
				}
				now = tickTimes[tick]
				tick++
				return &fakeSource{err: timeoutErr}
			},
		}

		if err := agent.Run(ctx, cfg); err != nil {
			t.Fatalf("agent.Run failed: %v", err)
		}

		if !loggedOnTick0 {
			t.Fatalf("expected timeout logged to journal on tick 0, got:\n%s", out.String())
		}
		wantCounts := []int{0, 0, 1, 1}
		if len(countsAfterTick) != len(wantCounts) {
			t.Fatalf("expected %d ticks recorded, got %v", len(wantCounts), countsAfterTick)
		}
		for i, want := range wantCounts {
			if countsAfterTick[i] != want {
				t.Fatalf("after tick %d: notification count = %d, want %d (all: %v)", i, countsAfterTick[i], want, countsAfterTick)
			}
		}

		notif.mu.Lock()
		msgs := notif.messages
		notif.mu.Unlock()
		if len(msgs) != 1 || msgs[0].Level != "error" || msgs[0].Title != "demo-dev agent error" || msgs[0].Text != timeoutErr.Error() {
			t.Fatalf("unexpected notifications: %+v", msgs)
		}
	})

	t.Run("recovery resets timer", func(t *testing.T) {
		store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
		seedOK(t, store, "demo-dev")
		notif := &fakeNotifier{}
		var out syncBuffer

		t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		tickTimes := []time.Time{
			t0,
			t0.Add(time.Minute),
			t0.Add(agent.FetchErrorNoticeAfter),
		}
		timeoutErr := &output.Error{
			Code:    "E_TIMEOUT",
			Message: "fetch timed out after 50ms",
		}

		var mu sync.Mutex
		now := t0
		tick := 0

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cfg := agent.Config{
			Interval: time.Millisecond,
			Store:    store,
			Deployer: &fakeDeployer{},
			Notify:   notif,
			Out:      &out,
			Once:     false,
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
			Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
				return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
			},
			Sources: func(d *instance.Decisions) deploy.Source {
				mu.Lock()
				defer mu.Unlock()
				if tick >= len(tickTimes) {
					return cancelSource{cancel: cancel}
				}
				curTick := tick
				now = tickTimes[tick]
				tick++
				if curTick == 1 {
					return &fakeSource{desired: state.Desired{InfraCommit: "commit-1"}}
				}
				return &fakeSource{err: timeoutErr}
			},
		}

		if err := agent.Run(ctx, cfg); err != nil {
			t.Fatalf("agent.Run failed: %v", err)
		}

		notif.mu.Lock()
		msgs := notif.messages
		notif.mu.Unlock()
		if len(msgs) != 0 {
			t.Fatalf("expected 0 notifications when fetch timeout resets after clean tick, got %+v", msgs)
		}
	})
}

func TestAgentTransientRegistryErrorRetriesNotifyAfterSendFailure(t *testing.T) {
	store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
	seedOK(t, store, "app-a")
	seedOK(t, store, "app-b")

	sendCalls := 0
	notif := &fakeNotifier{
		onSend: func(notify.Message) error {
			sendCalls++
			if sendCalls == 1 {
				return errors.New("telegram unreachable")
			}
			return nil
		},
	}
	var out syncBuffer

	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tickTimes := []time.Time{
		t0,
		t0.Add(agent.FetchErrorNoticeAfter),
		t0.Add(agent.FetchErrorNoticeAfter + time.Minute),
		t0.Add(agent.FetchErrorNoticeAfter + 2*time.Minute),
	}
	regErr := &output.Error{
		Code:    "E_REGISTRY_RESOLVE",
		Message: "cannot reach registry ghcr.io",
		Hint:    "check registry connectivity and credentials",
	}

	var mu sync.Mutex
	now := t0
	tick := 0
	type tickStat struct {
		attempts  int
		delivered int
	}
	var statsAfterTick []tickStat

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := agent.Config{
		Interval: time.Millisecond,
		Store:    store,
		Deployer: &fakeDeployer{},
		Notify:   notif,
		Out:      &out,
		Once:     false,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			mu.Lock()
			defer mu.Unlock()
			if d.Instance == "app-a" {
				if tick > 0 {
					notif.mu.Lock()
					statsAfterTick = append(statsAfterTick, tickStat{
						attempts:  notif.attempts,
						delivered: len(notif.messages),
					})
					notif.mu.Unlock()
				}
				if tick >= len(tickTimes) {
					return cancelSource{cancel: cancel}
				}
				now = tickTimes[tick]
				tick++
			}
			return &fakeSource{err: regErr}
		},
	}

	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	wantStats := []tickStat{
		{attempts: 0, delivered: 0},
		{attempts: 1, delivered: 0},
		{attempts: 2, delivered: 1},
		{attempts: 2, delivered: 1},
	}
	if len(statsAfterTick) != len(wantStats) {
		t.Fatalf("expected %d ticks recorded, got %+v", len(wantStats), statsAfterTick)
	}
	for i, want := range wantStats {
		if statsAfterTick[i] != want {
			t.Fatalf("after tick %d: got %+v, want %+v (all: %+v)", i, statsAfterTick[i], want, statsAfterTick)
		}
	}
}

func TestAgentTransientFetchLayerAndManifestErrorsCoalesceByHost(t *testing.T) {
	store := state.NewStore(systest.NewFS(), "/var/lib/cvctl")
	seedOK(t, store, "app-a")
	seedOK(t, store, "app-b")
	seedOK(t, store, "app-c")
	notif := &fakeNotifier{}
	var out syncBuffer

	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tickTimes := []time.Time{
		t0,
		t0.Add(agent.FetchErrorNoticeAfter),
		t0.Add(agent.FetchErrorNoticeAfter + time.Minute),
	}
	errByInst := map[string]*output.Error{
		"app-a": {
			Code:    "E_INFRA_ARTIFACT",
			Message: "HTTP 503 pulling layer compose.yml of ghcr.io/org/infra",
			Hint:    "check registry connectivity",
		},
		"app-b": {
			Code:    "E_INFRA_ARTIFACT",
			Message: "HTTP 503 reading manifest ghcr.io/org/infra",
			Hint:    "check the artifact reference",
		},
		"app-c": {
			Code:    "E_INFRA_ARTIFACT",
			Message: "reading layer compose.yml of ghcr.io/org/infra: unexpected EOF",
			Hint:    "check registry connectivity",
		},
	}

	var mu sync.Mutex
	now := t0
	tick := 0

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := agent.Config{
		Interval: time.Millisecond,
		Store:    store,
		Deployer: &fakeDeployer{},
		Notify:   notif,
		Out:      &out,
		Once:     false,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		Load: func(inst string) (*instance.Decisions, *contract.Project, error) {
			return &instance.Decisions{Instance: inst, Env: "dev"}, &contract.Project{}, nil
		},
		Sources: func(d *instance.Decisions) deploy.Source {
			mu.Lock()
			defer mu.Unlock()
			if d.Instance == "app-a" {
				if tick >= len(tickTimes) {
					return cancelSource{cancel: cancel}
				}
				now = tickTimes[tick]
				tick++
			}
			return &fakeSource{err: errByInst[d.Instance]}
		},
	}

	if err := agent.Run(ctx, cfg); err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}

	notif.mu.Lock()
	msgs := notif.messages
	notif.mu.Unlock()
	if len(msgs) != 1 || msgs[0].Title != "registry ghcr.io unreachable" {
		t.Fatalf("expected exactly 1 coalesced notification for ghcr.io, got %+v", msgs)
	}
}
