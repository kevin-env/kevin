package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/run/api"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/run/watch"
	"github.com/kevin-env/kevin/internal/step"
)

// stepStateOf returns the session state of the step id.
func stepStateOf(r *run, id config.StepID) session.State {
	for _, s := range r.store.Snapshot().Steps {
		if s.ID() == id {
			return s.State
		}
	}
	return ""
}

func TestRerunMarkSkipped(t *testing.T) {
	r, _ := configuredRun(t, `env: {a: uses: "echo:echo", b: uses: "echo:echo"}`)
	a, b := envID("a"), envID("b")
	r.store.SetStep(a, session.Ready, "")
	r.store.SetStep(b, session.Ready, "")
	before := map[config.StepID]session.State{a: session.Ready, b: session.Ready}
	r.store.SetStep(b, session.Failed, "")

	r.markSkipped([]config.StepID{a, b}, nil, before)

	assert.Equal(t, session.Skipped, stepStateOf(r, a), "an unreached node is skipped")
	assert.Equal(t, session.Failed, stepStateOf(r, b), "a node that changed state during the walk is left alone")
}

func TestRerunSkipPreservesRunning(t *testing.T) {
	r, _ := configuredRun(t, `env: {a: uses: "echo:echo"}`)
	id := envID("a")
	r.store.SetStep(id, session.Running, "")
	r.markSkipped([]config.StepID{id}, nil, map[config.StepID]session.State{id: session.Running})
	assert.Equal(t, session.Running, stepStateOf(r, id))
}

func TestStartupWhileRerunInFlight(t *testing.T) {
	r, plugin := configuredRun(t, `engine: max_parallel: 1
 env: {a: uses: "echo:echo", b: uses: "echo:echo"}`)
	entered := make(chan string, 2)
	initialRelease, rerunRelease := make(chan struct{}), make(chan struct{})
	var initialOnce, rerunOnce sync.Once
	defer initialOnce.Do(func() { close(initialRelease) })
	defer rerunOnce.Do(func() { close(rerunRelease) })
	var mu sync.Mutex
	calls := 0
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		entered <- req.Step
		if first {
			<-initialRelease
		} else {
			<-rerunRelease
		}
		return step.Result{}, nil
	}).Maybe()
	done := make(chan error, 1)
	go func() { done <- r.up(t.Context()) }()
	first := <-entered
	target := "a"
	if first == target {
		target = "b"
	}
	rerunDone := make(chan error, 1)
	go func() { rerunDone <- r.RerunStep(t.Context(), target, false) }()
	<-entered
	initialOnce.Do(func() { close(initialRelease) })
	err := <-done
	rerunOnce.Do(func() { close(rerunRelease) })
	require.ErrorIs(t, err, session.ErrStepBusy)
	require.NoError(t, <-rerunDone)
}

func TestStartupSkipPreservesRerun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, plugin := configuredRun(t, `env: {a: uses: "echo:echo", b: {uses: "echo:echo", needs: ["a"]}, slow: uses: "echo:echo"}`)
		slowStarted, release := make(chan struct{}), make(chan struct{})
		failed := make(chan struct{}, 1)
		var once sync.Once
		defer once.Do(func() { close(release) })
		r.store.OnChange(func(event session.Event) {
			if s, ok := event.(session.Step); ok && s.Name == "a" && s.State == session.Failed {
				select {
				case failed <- struct{}{}:
				default:
				}
			}
		})
		var mu sync.Mutex
		aCalls := 0
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
			switch req.Step {
			case "slow":
				close(slowStarted)
				<-release
			case "a":
				mu.Lock()
				aCalls++
				first := aCalls == 1
				mu.Unlock()
				if first {
					return step.Result{}, assert.AnError
				}
			}
			return step.Result{Outputs: output.Map{"v": {String: req.Step}}}, nil
		}).Maybe()
		done := make(chan error, 1)
		go func() { done <- r.up(t.Context()) }()
		<-slowStarted
		<-failed
		synctest.Wait()
		require.NoError(t, r.RerunStep(t.Context(), "a", false))
		require.NoError(t, r.RerunStep(t.Context(), "b", false))
		once.Do(func() { close(release) })
		require.Error(t, <-done)
		for _, s := range r.store.Snapshot().Steps {
			if s.Name == "b" {
				assert.Equal(t, session.Ready, s.State)
			}
		}
		assert.Equal(t, output.Map{"v": {String: "b"}}, r.state.Current()[envID("b")])
	})
}

func TestRetryAfterInterruptedCall(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, assert.AnError} {
		t.Run(cause.Error(), func(t *testing.T) {
			r, plugin := configuredRun(t, `env: {a: uses: "echo:echo", b: {uses: "echo:echo", needs: ["a"]}}`)
			complete(r, config.ScopeEnv, map[string]output.Map{"a": {}, "b": {}})
			plugin.EXPECT().Up(mock.Anything, mock.MatchedBy(func(req step.UpRequest) bool { return req.Step == "a" }), mock.Anything).Return(step.Result{}, cause).Once()
			plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, nil).Times(2)
			require.Error(t, r.RerunStep(t.Context(), "a", false))
			require.NoError(t, r.RerunStep(t.Context(), "a", false))
			require.NoError(t, r.RerunStep(t.Context(), "b", false))
		})
	}
}

func TestRetryWhileRemoteWorkContinues(t *testing.T) {
	r, plugin := configuredRun(t, `env: {a: uses: "echo:echo"}`)
	remoteDone := make(chan struct{})
	release := make(chan struct{})
	defer func() { close(release); <-remoteDone }()
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, _ step.UpRequest, _ step.Events) (step.Result, error) {
		go func() { <-release; close(remoteDone) }()
		return step.Result{}, context.DeadlineExceeded
	}).Once()
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, nil).Once()
	plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	require.Error(t, r.RerunStep(t.Context(), "a", false))
	require.NoError(t, r.RerunStep(t.Context(), "a", false))
	r.runtime = &reapRuntime{}
	require.NoError(t, r.drainAndShutdown(t.Context(), nil, false))
	select {
	case <-remoteDone:
		t.Fatal("remote work ended before retry and cleanup")
	default:
	}
}

func TestRerunMissingDependency(t *testing.T) {
	r, plugin := configuredRun(t, `env: {a: uses: "echo:echo", b: {uses: "echo:echo", needs: ["a"]}}`)
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, context.DeadlineExceeded).Once()
	require.Error(t, r.RerunStep(t.Context(), "a", false))
	require.ErrorContains(t, r.RerunStep(t.Context(), "b", false), "dependency outputs unavailable")
}

func TestCascadeMissingDependency(t *testing.T) {
	r, plugin := configuredRun(t, `env: {a: uses: "echo:echo", c: uses: "echo:echo", b: {uses: "echo:echo", needs: ["a", "c"]}}`)
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, nil).Once()
	err := r.RerunStep(t.Context(), "a", true)
	require.ErrorIs(t, err, session.ErrMissingDependency)
}

func TestRerunKeepsResultOfSkippedCascade(t *testing.T) {
	r, plugin := configuredRun(t, `env: {a: uses: "echo:echo", c: uses: "echo:echo", b: {uses: "echo:echo", needs: ["a", "c"]}}`)
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, nil).Once()
	got, err := r.Rerun(t.Context(), api.RerunRequest{Step: "a", Cascade: true})
	require.ErrorIs(t, err, session.ErrMissingDependency)
	assert.Equal(t, "a", got.Step)
	assert.NotEmpty(t, got.Changed, "the target ran")
}

func TestRerunReportsMissingDependency(t *testing.T) {
	r, _ := configuredRun(t, `env: {a: uses: "echo:echo", b: {uses: "echo:echo", needs: ["a"]}}`)
	r.store.SetStep(envID("b"), session.Failed, "previous failure")
	_, err := r.Rerun(t.Context(), api.RerunRequest{Step: "b"})
	require.ErrorIs(t, err, session.ErrMissingDependency)
}

func TestRerunCanceledBeforeWalk(t *testing.T) {
	r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := r.RerunStep(ctx, "a", false)
	require.ErrorIs(t, err, context.Canceled)
}

func TestRerunReplacesSystemValues(t *testing.T) {
	r, plugin := configuredRun(t, `env: {a: uses: "echo:echo", b: {uses: "echo:echo", needs: ["a"]}}`)
	complete(r, config.ScopeEnv, map[string]output.Map{"a": {}})
	r.state.SetSystem(envID("a"), output.Map{"expose_web": {String: "old"}})
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, nil).Once()
	require.NoError(t, r.RerunStep(t.Context(), "a", false))
	in := r.inputsFor(envID("b"), r.state.Current())
	assert.Empty(t, in.System)
}

func TestRerunInvalidates(t *testing.T) {
	r, plugin := configuredRun(t, `setup: db: uses: "echo:echo"
env: {app: {uses: "echo:echo", needs: ["setup.db"]}, web: {uses: "echo:echo", needs: ["app"]}, other: uses: "echo:echo"}`)
	r.caps = lifecycleCaps()
	plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, nil)
	ensured := 0
	plugin.EXPECT().Ensure(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
		ensured++
		if ensured > 1 {
			return step.Result{}, assert.AnError
		}
		return step.Result{Outputs: output.Map{"k": {String: "v"}}}, nil
	}).Times(2)
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, nil).Times(3)
	require.NoError(t, r.up(t.Context()))
	db := config.StepID{Scope: config.ScopeSetup, Name: "db"}

	require.Error(t, r.RerunStep(t.Context(), "setup.db", false))

	assert.Equal(t, map[config.StepID]output.Map{envID("other"): nil}, r.state.Current(),
		"the failed attempt invalidated its own result and its consumers'")
	assert.Equal(t, output.Map{"k": {String: "v"}}, r.state.Evidence()[db], "Down still sees what came up")
	require.ErrorIs(t, r.RerunStep(t.Context(), "app", false), session.ErrMissingDependency)
	require.ErrorIs(t, r.RerunStep(t.Context(), "web", false), session.ErrMissingDependency)
}

func TestShutdownCancelsRerun(t *testing.T) {
	plugin := newMockstepPlugin(t)
	routes := newMockrouteTable(t)
	r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
	r.runtime = stubRuntime{}
	r.caps = map[string]launcher.Info{"echo": {Steps: []launcher.StepInfo{{Name: "echo", Down: true}}}}
	started, release := make(chan struct{}), make(chan struct{})
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, _ step.UpRequest, _ step.Events) (step.Result, error) {
		close(started)
		<-release
		return step.Result{Outputs: output.Map{"id": {String: "new"}}}, ctx.Err()
	})
	routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
	routes.EXPECT().ClearStep("env.a").Return().Twice()
	down := make(chan step.DownRequest, 1)
	plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.DownRequest, _ step.Events) error {
		down <- req
		return nil
	})
	rerunDone := make(chan error, 1)
	go func() { rerunDone <- r.RerunStep(t.Context(), "a", false) }()
	<-started
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- r.drainAndShutdown(t.Context(), nil, false) }()

	require.Eventually(t, func() bool {
		return errors.Is(r.RerunStep(t.Context(), "missing", false), session.ErrShuttingDown)
	}, time.Second, time.Millisecond)
	select {
	case <-down:
		t.Fatal("Down ran before the rerun returned")
	default:
	}
	close(release)

	require.ErrorIs(t, <-rerunDone, context.Canceled)
	require.NoError(t, <-shutdownDone)
	assert.Nil(t, (<-down).Outputs)
}

func TestWatchShutdownCancelsRerun(t *testing.T) {
	plugin := newMockstepPlugin(t)
	routes := newMockrouteTable(t)
	r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
	started := make(chan struct{})
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, _ step.UpRequest, _ step.Events) (step.Result, error) {
		close(started)
		<-ctx.Done()
		return step.Result{}, ctx.Err()
	})
	routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
	routes.EXPECT().ClearStep("env.a").Return()
	ctx, cancel := context.WithCancel(t.Context())
	events := make(chan watch.Event)
	done := make(chan struct{})
	go func() { r.watchLoop(ctx, events); close(done) }()
	events <- watch.Event{Step: "a", Path: "test"}
	<-started

	r.reruns.stop()
	cancel()
	<-done
}

func TestRerunRefusesAnOverlappingRerun(t *testing.T) {
	r, plugin := configuredRun(t, `env: {a: uses: "echo:echo", b: uses: "echo:echo"}`)
	started, release := make(chan struct{}), make(chan struct{})
	plugin.EXPECT().Up(mock.Anything, mock.MatchedBy(func(req step.UpRequest) bool { return req.Step == "a" }), mock.Anything).RunAndReturn(
		func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
			close(started)
			<-release
			return step.Result{}, nil
		}).Once()
	done := make(chan error, 1)
	go func() { done <- r.RerunStep(t.Context(), "a", false) }()
	<-started

	err := r.RerunStep(t.Context(), "b", false)
	require.ErrorIs(t, err, session.ErrStepBusy)
	close(release)
	require.NoError(t, <-done)

	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, nil).Once()
	require.NoError(t, r.RerunStep(t.Context(), "b", false), "a rerun is accepted once the first returns")
}

func TestRerunGateStopCancels(t *testing.T) {
	var gate rerunGate
	ctx, release, err := gate.admit(t.Context())
	require.NoError(t, err)
	stopped := make(chan struct{})
	go func() { gate.stop(); close(stopped) }()

	<-ctx.Done()
	select {
	case <-stopped:
		t.Fatal("stop returned before the rerun released")
	default:
	}
	release()
	<-stopped
}

func TestRerunGateConcurrent(t *testing.T) {
	var gate rerunGate
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 100 {
		wg.Go(func() {
			<-start
			_, release, err := gate.admit(t.Context())
			if err == nil {
				release()
			} else {
				assert.ErrorIs(t, err, session.ErrShuttingDown)
			}
		})
	}
	close(start)
	gate.stop()
	wg.Wait()
	_, _, err := gate.admit(t.Context())
	require.ErrorIs(t, err, session.ErrShuttingDown)
}
