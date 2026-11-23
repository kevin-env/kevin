package engine

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/proxy"
	"github.com/kevin-env/kevin/internal/run/api"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/run/watch"
	"github.com/kevin-env/kevin/internal/step"
)

func TestShutdownDrainsRerun(t *testing.T) {
	for _, completed := range []bool{false, true} {
		name := "interrupted"
		if completed {
			name = "completed"
		}
		t.Run(name, func(t *testing.T) {
			plugin := newMockstepPlugin(t)
			routes := newMockrouteTable(t)
			r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
			r.runtime = stubRuntime{}
			r.caps = map[string]launcher.Info{"echo": {Steps: []launcher.StepInfo{{Name: "echo", Down: true}}}}
			outputs := output.Map{"id": {String: "new"}}
			if completed {
				r.state.Complete(map[string]output.Map{"a": {"id": {String: "old"}}})
			}
			started, release := make(chan struct{}), make(chan struct{})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, _ step.UpRequest, _ step.Events) (step.Result, error) {
				close(started)
				<-release
				return step.Result{Outputs: outputs}, ctx.Err()
			})
			routes.EXPECT().SetEgress("a", []string(nil)).Return()
			if completed {
				routes.EXPECT().SetRoutes("a", mock.Anything).Return()
			} else {
				routes.EXPECT().SetRoutes("a", []proxy.Route(nil)).Return()
			}
			routes.EXPECT().ClearStep("a").Return().Once()
			down := make(chan step.DownRequest, 1)
			plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.DownRequest, _ step.Events) error {
				down <- req
				return nil
			})
			rerunDone := make(chan error, 1)
			go func() { rerunDone <- r.RerunStep(ctx, "a", false) }()
			<-started
			r.reruns.stop()
			shutdownDone := make(chan error, 1)
			go func() { shutdownDone <- r.drainAndShutdown(t.Context(), nil, false) }()
			require.NoError(t, ctx.Err())
			err := r.RerunStep(t.Context(), "missing", false)
			require.ErrorIs(t, err, session.ErrShuttingDown)
			select {
			case <-down:
				t.Fatal("Down ran before rerun returned")
			default:
			}
			if !completed {
				cancel()
			}
			close(release)
			if completed {
				require.NoError(t, <-rerunDone)
			} else {
				require.ErrorIs(t, <-rerunDone, context.Canceled)
			}
			require.NoError(t, <-shutdownDone)
			req := <-down
			if completed {
				assert.Equal(t, outputs, req.Outputs)
			} else {
				assert.Nil(t, req.Outputs)
			}
		})
	}
}

func TestShutdownDrainTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, keep := range []bool{false, true} {
			r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))
			rt := &reapRuntime{}
			r.runtime = rt
			release, err := r.reruns.admit()
			require.NoError(t, err)
			deadline, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
			err = r.drainAndShutdown(deadline, newMocktrafficRelay(t), keep)
			cancel()
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorContains(t, err, "cleanup incomplete")
			assert.False(t, rt.networkRem)
			_, err = r.Rerun(t.Context(), api.RerunRequest{Step: "a"})
			require.ErrorIs(t, err, session.ErrShuttingDown)
			release()
			<-r.reruns.stop()
		}
	})
}

func TestRerunCanceledBeforeWalk(t *testing.T) {
	r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := r.RerunStep(ctx, "a", false)
	require.ErrorIs(t, err, context.Canceled)
}

func TestShutdownKeepDrains(t *testing.T) {
	r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))
	release, err := r.reruns.admit()
	require.NoError(t, err)
	r.reruns.stop()
	done := make(chan error, 1)
	go func() { done <- r.drainAndShutdown(t.Context(), nil, true) }()
	select {
	case err := <-done:
		t.Fatalf("keep returned before rerun drained: %v", err)
	default:
	}
	release()
	require.NoError(t, <-done)
}

func TestWatchShutdownDrains(t *testing.T) {
	plugin := newMockstepPlugin(t)
	routes := newMockrouteTable(t)
	r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
	started, release := make(chan struct{}), make(chan struct{})
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, _ step.UpRequest, _ step.Events) (step.Result, error) {
		close(started)
		<-release
		return step.Result{}, ctx.Err()
	})
	routes.EXPECT().SetEgress("a", []string(nil)).Return()
	routes.EXPECT().SetRoutes("a", mock.Anything).Return()
	ctx, cancel := context.WithCancel(t.Context())
	events := make(chan watch.Event)
	done := make(chan struct{})
	go func() { r.watchLoop(ctx, events); close(done) }()
	events <- watch.Event{Step: "a", Path: "test"}
	<-started
	drained := r.reruns.stop()
	cancel()
	select {
	case <-drained:
		t.Fatal("watch rerun did not drain")
	default:
	}
	close(release)
	<-done
	<-drained
}

func TestRerunGateConcurrent(t *testing.T) {
	var gate rerunGate
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 100 {
		wg.Go(func() {
			<-start
			release, err := gate.admit()
			if err == nil {
				release()
			} else {
				assert.ErrorIs(t, err, session.ErrShuttingDown)
			}
		})
	}
	close(start)
	done := gate.stop()
	wg.Wait()
	<-done
	_, err := gate.admit()
	require.ErrorIs(t, err, session.ErrShuttingDown)
}
