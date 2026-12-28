package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/pki/ca"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/proxy"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/statedir"
	"github.com/kevin-env/kevin/internal/step"
	"github.com/kevin-env/kevin/internal/uerr"
)

func TestPlanUp(t *testing.T) {
	t.Run("builds the Up request from the step", func(t *testing.T) {
		r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))
		step, _ := r.graph.step(envID("a"))
		step.With = json.RawMessage(`{"image":"nginx"}`)
		step.Timeout = config.Timeout(5 * time.Second)
		addEnvStep(r, "a", step)

		plan, err := r.planUpInputs(t.Context(), envID("a"), nodeInputs{})

		require.NoError(t, err)
		assert.Equal(t, "a", plan.req.Step)
		assert.Equal(t, "echo", plan.req.Type)
		assert.JSONEq(t, `{"image":"nginx"}`, string(plan.req.Config))
		assert.Equal(t, 5*time.Second, plan.timeout)
		assert.Same(t, r.plugins["echo"], plan.client)
	})

	t.Run("a with block that does not render fails the step", func(t *testing.T) {
		r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))
		step, _ := r.graph.step(envID("a"))
		step.With = json.RawMessage(`{"image":"${needs.missing.out.x}"}`)
		addEnvStep(r, "a", step)

		_, err := r.planUpInputs(t.Context(), envID("a"), nodeInputs{})

		require.Error(t, err)
		assert.Equal(t, session.Failed, r.store.Snapshot().Steps[0].State)
	})
}

func TestDispatchStep(t *testing.T) {
	for _, scope := range []config.Scope{config.ScopeSetup, config.ScopeEnv} {
		t.Run(scope.String(), func(t *testing.T) {
			plugin := newMockstepPlugin(t)
			request := step.UpRequest{Step: "a"}
			result := step.Result{Outputs: output.Map{"value": {String: "ok"}}}
			if scope == config.ScopeSetup {
				plugin.EXPECT().Ensure(mock.Anything, request, mock.Anything).Return(result, nil).Once()
			} else {
				plugin.EXPECT().Up(mock.Anything, request, mock.Anything).Return(result, nil).Once()
			}
			got, err := dispatchStep(t.Context(), upPlan{id: config.StepID{Scope: scope}, client: plugin, req: request}, nil)
			require.NoError(t, err)
			assert.Equal(t, result, got)
		})
	}
}

func TestUpNodeScopes(t *testing.T) {
	plugin := newMockstepPlugin(t)
	routes := newMockrouteTable(t)
	routes.EXPECT().SetEgress("setup.a", mock.Anything).Return()
	routes.EXPECT().SetRoutes("setup.a", mock.Anything).Return()
	routes.EXPECT().SetEgress("env.a", mock.Anything).Return()
	routes.EXPECT().SetRoutes("env.a", mock.Anything).Return()
	r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
	ref := config.StepRef{Plugin: "echo", Step: "echo"}
	r.cfg.Setup = map[string]config.Step{"a": {Uses: ref}}
	r.graph = graphOf(t, r.cfg)
	setup := config.StepID{Scope: config.ScopeSetup, Name: "a"}
	env := config.StepID{Scope: config.ScopeEnv, Name: "a"}
	container := step.Container{Name: "c"}

	plugin.EXPECT().Ensure(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
			assert.Equal(t, config.ScopeSetup, req.Env.Scope)
			return step.Result{Outputs: output.Map{"v": {String: "setup"}}, Containers: []step.Container{container}}, nil
		}).Once()
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
			assert.Equal(t, config.ScopeEnv, req.Env.Scope)
			return step.Result{Outputs: output.Map{"v": {String: "env"}}}, nil
		}).Once()

	// Only the node's own id picks the scope.
	setupOut, err := r.upNode(t.Context(), setup, nil)
	require.NoError(t, err)
	envOut, err := r.upNode(t.Context(), env, nil)
	require.NoError(t, err)

	assert.Equal(t, "setup", setupOut["v"].String)
	assert.Equal(t, "env", envOut["v"].String)
	assert.Equal(t, output.Map{"v": {String: "setup"}}, r.state.Current()[setup])
	assert.Equal(t, output.Map{"v": {String: "env"}}, r.state.Current()[env])
	assert.Equal(t, []step.Container{container}, r.state.Containers(setup))
	assert.Empty(t, r.state.Containers(env))
}

func TestCallUpOrdering(t *testing.T) {
	plugin := newMockstepPlugin(t)
	routes := newMockrouteTable(t)
	r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
	r.caps = preparingCaps(nil)
	var calls []string
	plugin.EXPECT().Prepare(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, step.UpRequest) (step.PrepareResult, error) {
		calls = append(calls, "prepare")
		return step.PrepareResult{EgressAllow: []string{"example.com"}}, nil
	})
	routes.EXPECT().SetEgress("env.a", []string{"example.com"}).Run(func(string, []string) { calls = append(calls, "egress") })
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
		calls = append(calls, "up")
		return step.Result{}, nil
	})
	_, err := r.callUp(t.Context(), upPlan{id: config.StepID{Scope: config.ScopeEnv, Name: "a"}, ref: echoRef, client: plugin}, time.Now())
	require.NoError(t, err)
	assert.Equal(t, []string{"prepare", "egress", "up"}, calls)
}

func TestCallUp(t *testing.T) {
	t.Run("an Up that outlives its timeout reports ErrStepTimeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			plugin := newMockstepPlugin(t)
			routes := newMockrouteTable(t)
			r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
			routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
			plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
				func(ctx context.Context, _ step.UpRequest, _ step.Events) (step.Result, error) {
					<-ctx.Done()
					return step.Result{}, ctx.Err()
				})

			_, err := r.callUp(t.Context(), upPlan{id: config.StepID{Scope: config.ScopeEnv, Name: "a"}, client: plugin, req: step.UpRequest{}, timeout: time.Millisecond}, time.Now())

			require.ErrorIs(t, err, session.ErrStepTimeout)
			assert.Equal(t, session.Failed, r.store.Snapshot().Steps[0].State)
			assert.Contains(t, r.state.Evidence(), envID("a"), "Up ran, so shutdown calls Down")
		})
	})

	t.Run("a plugin error fails the step", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, assert.AnError)

		_, err := r.callUp(t.Context(), upPlan{id: config.StepID{Scope: config.ScopeEnv, Name: "a"}, client: plugin, req: step.UpRequest{}}, time.Now())

		require.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, session.Failed, r.store.Snapshot().Steps[0].State)
		assert.Contains(t, r.state.Evidence(), envID("a"), "Up ran, so shutdown calls Down")
	})

	t.Run("a Prepare error fails the step before Up", func(t *testing.T) {
		// The mocks fail the test on a call to Up or to the proxy.
		plugin := newMockstepPlugin(t)
		r := newUpRun(t, plugin, newMockrouteTable(t), newMocktrafficRelay(t))
		r.caps = preparingCaps(nil)
		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, assert.AnError)

		_, err := r.callUp(t.Context(), upPlan{id: config.StepID{Scope: config.ScopeEnv, Name: "a"}, ref: echoRef, client: plugin}, time.Now())

		require.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, session.Failed, r.store.Snapshot().Steps[0].State)
		assert.NotContains(t, r.state.Evidence(), envID("a"), "Up never ran, so shutdown calls no Down")
	})

	t.Run("a failed Prepare preserves an earlier started Up", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		r := newUpRun(t, plugin, newMockrouteTable(t), newMocktrafficRelay(t))
		r.caps = preparingCaps(nil)
		r.state.Started(envID("a"), nil)
		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, assert.AnError)

		_, err := r.callUp(t.Context(), upPlan{id: config.StepID{Scope: config.ScopeEnv, Name: "a"}, ref: echoRef, client: plugin}, time.Now())

		require.ErrorIs(t, err, assert.AnError)
		assert.Contains(t, r.state.Evidence(), envID("a"))
	})

	t.Run("a canceled Prepare that returns success does not start Up", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		r := newUpRun(t, plugin, newMockrouteTable(t), newMocktrafficRelay(t))
		r.caps = preparingCaps(nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).RunAndReturn(
			func(context.Context, step.UpRequest) (step.PrepareResult, error) {
				cancel()
				return step.PrepareResult{EgressAllow: []string{"example.com"}}, nil
			})

		_, err := r.callUp(ctx, upPlan{id: config.StepID{Scope: config.ScopeEnv, Name: "a"}, ref: echoRef, client: plugin}, time.Now())

		require.ErrorIs(t, err, context.Canceled)
		assert.NotContains(t, r.state.Evidence(), envID("a"))
	})

	t.Run("a Prepare that outlives the timeout reports ErrStepTimeout before Up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			plugin := newMockstepPlugin(t)
			r := newUpRun(t, plugin, newMockrouteTable(t), newMocktrafficRelay(t))
			r.caps = preparingCaps(nil)
			plugin.EXPECT().Prepare(mock.Anything, mock.Anything).RunAndReturn(
				func(ctx context.Context, _ step.UpRequest) (step.PrepareResult, error) {
					<-ctx.Done()
					return step.PrepareResult{}, ctx.Err()
				})

			_, err := r.callUp(t.Context(), upPlan{id: config.StepID{Scope: config.ScopeEnv, Name: "a"}, ref: echoRef, client: plugin, timeout: time.Millisecond}, time.Now())

			require.ErrorIs(t, err, session.ErrStepTimeout)
			assert.NotContains(t, r.state.Evidence(), envID("a"), "Up never ran, so shutdown calls no Down")
		})
	})
}

// echoRef is the step type of step "a" in newUpRun.
var echoRef = config.StepRef{Plugin: "echo", Step: "echo"}

// preparingCaps reports the echo step type of newUpRun as one that implements
// Prepare, with schema as its with block schema.
func preparingCaps(schema []byte) map[string]launcher.Info {
	return map[string]launcher.Info{"echo": {Steps: []launcher.StepInfo{{Name: "echo", Prepare: true, Schema: schema}}}}
}

func TestPublish(t *testing.T) {
	t.Run("a result with no routes or faults touches neither proxy nor relay", func(t *testing.T) {
		// The mocks fail the test on any unexpected call.
		routes := newMockrouteTable(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, newMocktrafficRelay(t))
		routes.EXPECT().SetRoutes("env.a", []proxy.Route{}).Return()
		plan := upPlan{id: config.StepID{Scope: config.ScopeEnv, Name: "a"}, ref: config.StepRef{Plugin: "echo", Step: "echo"}}
		result := step.Result{Outputs: output.Map{"url": {String: "http://a"}}}

		out, err := r.publish(t.Context(), plan, result, time.Now())

		require.NoError(t, err)
		assert.Equal(t, output.Map{"url": {String: "http://a"}}, out)
		assert.Equal(t, out, r.state.Current()[envID("a")])
		assert.Equal(t, session.Ready, r.store.Snapshot().Steps[0].State)
	})

	t.Run("details reach the session", func(t *testing.T) {
		routes := newMockrouteTable(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, newMocktrafficRelay(t))
		routes.EXPECT().SetRoutes("env.a", []proxy.Route{}).Return()
		plan := upPlan{id: config.StepID{Scope: config.ScopeEnv, Name: "a"}, ref: config.StepRef{Plugin: "echo", Step: "echo"}}
		result := step.Result{
			Details: []step.Detail{{Label: "url", Value: output.Value{String: "http://a"}}},
		}

		_, err := r.publish(t.Context(), plan, result, time.Now())

		require.NoError(t, err)
		details := r.store.Snapshot().Steps[0].Details
		require.Len(t, details, 1)
		assert.Equal(t, "url", details[0].Label)
		assert.Equal(t, "http://a", details[0].Value)
	})

	t.Run("a relay failure leaves the step not Ready", func(t *testing.T) {
		routes := newMockrouteTable(t)
		rl := newMocktrafficRelay(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, rl)
		routes.EXPECT().SetRoutes("env.a", mock.Anything).Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "env.a", []relay.Intercept{{Host: "fake.example.com", Ports: []int{443}}}).Return(assert.AnError)
		plan := upPlan{id: config.StepID{Scope: config.ScopeEnv, Name: "a"}, ref: config.StepRef{Plugin: "echo", Step: "echo"}}
		result := step.Result{
			Routes: []step.Route{{Host: "fake.example.com", Upstream: step.Upstream{Addr: "127.0.0.1:9090"}, Intercept: &step.Intercept{Ports: []int{443}}}},
		}

		_, err := r.publish(t.Context(), plan, result, time.Now())

		require.ErrorIs(t, err, assert.AnError)
		assert.NotEqual(t, session.Ready, r.store.Snapshot().Steps[0].State)
	})
}

func TestProxyRoute(t *testing.T) {
	tests := []struct {
		name string
		mode step.RouteMode
		want proxy.RouteMode
	}{
		{name: "mitm", mode: step.RouteModeMITM, want: proxy.RouteModeMITM},
		{name: "passthrough", mode: step.RouteModePassthrough, want: proxy.RouteModePassthrough},
		{name: "raw", mode: step.RouteModeRaw, want: proxy.RouteModeRaw},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := proxyRoute(step.Route{Host: "a.test", Mode: tt.mode})

			assert.Equal(t, tt.want, got.Mode)
		})
	}

	t.Run("a relay upstream names the target and the relay", func(t *testing.T) {
		got := proxyRoute(step.Route{Host: "a.test", Upstream: step.Upstream{Relay: &step.RelayTarget{Relay: "r:1080", Target: "svc:80"}}})

		assert.Equal(t, "svc:80", got.Upstream)
		assert.Equal(t, "r:1080", got.Relay)
	})

	t.Run("a direct upstream has no relay", func(t *testing.T) {
		got := proxyRoute(step.Route{Host: "a.test", Upstream: step.Upstream{Addr: "127.0.0.1:80"}})

		assert.Equal(t, "127.0.0.1:80", got.Upstream)
		assert.Empty(t, got.Relay)
	})
}

func TestAddRoutes(t *testing.T) {
	intercepted := step.Result{Routes: []step.Route{{Host: "fake.example.com", Upstream: step.Upstream{Addr: "127.0.0.1:9090"}, Intercept: &step.Intercept{Ports: []int{8443}}}}}

	t.Run("a result with no intercept never calls the relay", func(t *testing.T) {
		routes := newMockrouteTable(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, newMocktrafficRelay(t))
		routes.EXPECT().SetRoutes("env.a", mock.Anything).Return()

		require.NoError(t, r.addRoutes(t.Context(), envID("a"), step.Result{}))
	})

	t.Run("a rerun that drops its intercept releases it", func(t *testing.T) {
		routes := newMockrouteTable(t)
		rl := newMocktrafficRelay(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, rl)
		routes.EXPECT().SetRoutes("env.a", mock.Anything).Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "env.a", []relay.Intercept{{Host: "fake.example.com", Ports: []int{8443}}}).Return(nil).Once()
		rl.EXPECT().SetIntercepts(mock.Anything, "env.a", []relay.Intercept(nil)).Return(nil).Once()

		require.NoError(t, r.addRoutes(t.Context(), envID("a"), intercepted))
		require.NoError(t, r.addRoutes(t.Context(), envID("a"), step.Result{}))
		assert.False(t, r.state.Intercepting(envID("a")))
		require.NoError(t, r.addRoutes(t.Context(), envID("a"), step.Result{}), "a step with nothing left to release asks nothing more of the relay")
	})
}

func TestAddRoutesReleaseFailure(t *testing.T) {
	routes := newMockrouteTable(t)
	rl := newMocktrafficRelay(t)
	r := newUpRun(t, newMockstepPlugin(t), routes, rl)
	r.state.SetIntercepting(envID("a"), true)
	routes.EXPECT().SetRoutes("env.a", mock.Anything).Return()
	rl.EXPECT().SetIntercepts(mock.Anything, "env.a", []relay.Intercept(nil)).Return(assert.AnError)

	err := r.addRoutes(t.Context(), envID("a"), step.Result{})

	require.ErrorIs(t, err, assert.AnError)
	assert.True(t, r.state.Intercepting(envID("a")), "the release did not happen, so clearRoutes must try again")
}

func TestClearRoutes(t *testing.T) {
	t.Run("releases the intercepts of a step that had some", func(t *testing.T) {
		routes := newMockrouteTable(t)
		rl := newMocktrafficRelay(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, rl)
		r.state.SetIntercepting(envID("a"), true)
		routes.EXPECT().ClearStep("env.a").Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "env.a", []relay.Intercept(nil)).Return(nil)

		r.clearRoutes(t.Context(), envID("a"))

		assert.False(t, r.state.Intercepting(envID("a")))
	})

	t.Run("a failed release keeps the step marked for a retry", func(t *testing.T) {
		routes := newMockrouteTable(t)
		rl := newMocktrafficRelay(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, rl)
		r.state.SetIntercepting(envID("a"), true)
		routes.EXPECT().ClearStep("env.a").Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "env.a", []relay.Intercept(nil)).Return(assert.AnError)

		r.clearRoutes(t.Context(), envID("a"))

		assert.True(t, r.state.Intercepting(envID("a")))
	})

	t.Run("a failed release is a warning", func(t *testing.T) {
		routes := newMockrouteTable(t)
		rl := newMocktrafficRelay(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, rl)
		r.state.SetIntercepting(envID("a"), true)
		routes.EXPECT().ClearStep("env.a").Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "env.a", []relay.Intercept(nil)).Return(assert.AnError)

		assert.NotPanics(t, func() { r.clearRoutes(t.Context(), envID("a")) })
	})

	t.Run("a step with no intercepts never calls the relay", func(t *testing.T) {
		routes := newMockrouteTable(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, newMocktrafficRelay(t))
		routes.EXPECT().ClearStep("env.a").Return()

		r.clearRoutes(t.Context(), envID("a"))
	})

	t.Run("Teardown has neither proxy nor relay", func(t *testing.T) {
		r := &run{}

		assert.NotPanics(t, func() { r.clearRoutes(t.Context(), envID("a")) })
	})
}

func TestUpStep(t *testing.T) {
	t.Run("publishes a step's result to the proxy, relay and session", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		rl := newMocktrafficRelay(t)
		r := newUpRun(t, plugin, routes, rl)

		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{
			Outputs: output.Map{"url": {String: "http://a"}},
			Routes: []step.Route{
				{Host: "a.kevin.test", Upstream: step.Upstream{Addr: "127.0.0.1:8080"}, TLS: true},
				{Host: "fake.example.com", Upstream: step.Upstream{Addr: "127.0.0.1:9090"}, Intercept: &step.Intercept{Ports: []int{443}}},
			},
			Faults: []step.Fault{{ID: "f1"}},
		}, nil)
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		routes.EXPECT().SetRoutes("env.a", []proxy.Route{
			{Host: "a.kevin.test", Upstream: "127.0.0.1:8080", TLS: true, Mode: proxy.RouteModeMITM},
			{Host: "fake.example.com", Upstream: "127.0.0.1:9090", Mode: proxy.RouteModeMITM},
		}).Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "env.a", []relay.Intercept{{Host: "fake.example.com", Ports: []int{443}}}).Return(nil)
		rl.EXPECT().ApplyFault(mock.Anything, mock.Anything).Return(nil)

		out, err := r.upNode(t.Context(), envID("a"), nil)

		require.NoError(t, err)
		assert.Equal(t, output.Map{"url": {String: "http://a"}}, out)
		assert.Equal(t, []string{"env.f1"}, r.state.faults[envID("a")])
		assert.Equal(t, session.Ready, r.store.Snapshot().Steps[0].State)
	})
}

// ownershipRun is a run of the env scope that records ownership in a new file,
// at the path it returns.
func ownershipRun(t *testing.T, plugin stepPlugin, routes routeTable) (*run, string) {
	t.Helper()
	r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
	path := filepath.Join(t.TempDir(), ownershipFileName)
	r.ownership = loadOwnership(t.Context(), path)
	return r, path
}

func TestUpStepOwnershipAbsent(t *testing.T) {
	id := config.StepID{Scope: config.ScopeEnv, Name: "a"}
	creating := step.Ownership{Key: "k", State: step.OwnershipStateCreating}
	created := step.Ownership{Key: "k", Identity: []string{"abc"}, State: step.OwnershipStateCreated}
	absent := step.Ownership{Key: "k", State: step.OwnershipStateAbsent}

	t.Run("an absent report removes the entry before a failed Up returns", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r, path := ownershipRun(t, plugin, routes)
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		routes.EXPECT().ClearStep("env.a").Return()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(ctx context.Context, _ step.UpRequest, ev step.Events) (step.Result, error) {
				ev.Ownership(creating)
				ev.Ownership(absent)
				assert.Nil(t, loadOwnership(ctx, path).Entries(id))
				return step.Result{}, assert.AnError
			})

		_, err := r.upNode(t.Context(), envID("a"), nil)

		require.ErrorIs(t, err, assert.AnError)
		assert.Nil(t, loadOwnership(t.Context(), path).Entries(id))
	})

	t.Run("an absent entry in the result removes the held entry", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r, path := ownershipRun(t, plugin, routes)
		require.NoError(t, r.ownership.Update(id, created))
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		routes.EXPECT().SetRoutes("env.a", []proxy.Route{}).Return()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).
			Return(step.Result{Ownership: []step.Ownership{absent}}, nil)

		_, err := r.upNode(t.Context(), envID("a"), nil)

		require.NoError(t, err)
		assert.Nil(t, loadOwnership(t.Context(), path).Entries(id))
	})
}

func TestUpStepOwnership(t *testing.T) {
	id := config.StepID{Scope: config.ScopeEnv, Name: "a"}
	creating := step.Ownership{Key: "k", State: step.OwnershipStateCreating}
	created := step.Ownership{Key: "k", Identity: []string{"abc"}, State: step.OwnershipStateCreated}

	t.Run("an entry is stored before Up returns, and the result replaces it", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r, path := ownershipRun(t, plugin, routes)
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		routes.EXPECT().SetRoutes("env.a", []proxy.Route{}).Return()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(ctx context.Context, _ step.UpRequest, ev step.Events) (step.Result, error) {
				ev.Ownership(creating)
				assert.Equal(t, []step.Ownership{creating}, loadOwnership(ctx, path).Entries(id))
				return step.Result{Ownership: []step.Ownership{created}}, nil
			})

		_, err := r.upNode(t.Context(), envID("a"), nil)

		require.NoError(t, err)
		assert.Equal(t, []step.Ownership{created}, loadOwnership(t.Context(), path).Entries(id))
	})

	t.Run("a failed Up keeps its entry, and the rerun receives it", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r, path := ownershipRun(t, plugin, routes)
		r.caps = preparingCaps(nil)
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		routes.EXPECT().ClearStep("env.a").Return()
		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{OwnershipKeys: []string{"k"}}, nil).Once()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, _ step.UpRequest, ev step.Events) (step.Result, error) {
				ev.Ownership(creating)
				return step.Result{}, assert.AnError
			}).Once()
		_, err := r.upNode(t.Context(), envID("a"), nil)
		require.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, []step.Ownership{creating}, loadOwnership(t.Context(), path).Entries(id))

		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req step.UpRequest) (step.PrepareResult, error) {
				assert.Equal(t, []step.Ownership{creating}, req.Ownership)
				return step.PrepareResult{OwnershipKeys: []string{"k"}}, nil
			}).Once()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
				assert.Equal(t, []step.Ownership{creating}, req.Ownership)
				return step.Result{}, assert.AnError
			}).Once()
		_, err = r.upNode(t.Context(), envID("a"), nil)
		require.ErrorIs(t, err, assert.AnError)
	})

	t.Run("a result that arrives after cancellation is still stored", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r, path := ownershipRun(t, plugin, routes)
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
				cancel()
				return step.Result{Ownership: []step.Ownership{created}}, nil
			})

		_, err := r.callUp(ctx, upPlan{id: id, ref: echoRef, client: plugin}, time.Now())

		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, []step.Ownership{created}, loadOwnership(t.Context(), path).Entries(id))
	})

	db := config.StepID{Scope: config.ScopeSetup, Name: "db"}
	const refused = `env.a: ownership key "k" is already owned by setup.db: engine: ownership conflict`

	t.Run("a key another step declared fails the step before Up", func(t *testing.T) {
		// The mocks fail the test on a call to Up or on an egress change.
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r, _ := ownershipRun(t, plugin, routes)
		r.caps = preparingCaps(nil)
		require.NoError(t, r.ownership.Declare(db, []string{"k"}))
		routes.EXPECT().ClearStep("env.a").Return()
		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{OwnershipKeys: []string{"k"}}, nil)

		_, err := r.upNode(t.Context(), envID("a"), nil)

		require.ErrorIs(t, err, ErrOwnershipConflict)
		failed := r.store.Snapshot().Steps[0]
		assert.Equal(t, session.Failed, failed.State)
		assert.Equal(t, refused, failed.Message)
		assert.NotContains(t, r.state.Evidence(), envID("a"), "Up never ran, so shutdown calls no Down")
	})

	t.Run("a persisted entry of a step that declared nothing does not block", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r, path := ownershipRun(t, plugin, routes)
		require.NoError(t, loadOwnership(t.Context(), path).Update(db, created))
		r.ownership = loadOwnership(t.Context(), path)
		r.caps = preparingCaps(nil)
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		routes.EXPECT().SetRoutes("env.a", []proxy.Route{}).Return()
		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{OwnershipKeys: []string{"k"}}, nil)
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req step.UpRequest, ev step.Events) (step.Result, error) {
				assert.Empty(t, req.Ownership, "another step's evidence is not this step's")
				ev.Ownership(created)
				return step.Result{Ownership: []step.Ownership{created}}, nil
			})

		_, err := r.upNode(t.Context(), envID("a"), nil)

		require.NoError(t, err)
	})

	t.Run("a conflict does not hide that the step timed out", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			plugin := newMockstepPlugin(t)
			routes := newMockrouteTable(t)
			r, _ := ownershipRun(t, plugin, routes)
			require.NoError(t, r.ownership.Declare(db, []string{"k"}))
			routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
			routes.EXPECT().ClearStep("env.a").Return()
			cfgStep, _ := r.graph.step(envID("a"))
			cfgStep.Timeout = config.Timeout(time.Second)
			addEnvStep(r, "a", cfgStep)
			plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
				func(ctx context.Context, _ step.UpRequest, ev step.Events) (step.Result, error) {
					ev.Ownership(creating)
					<-ctx.Done()
					return step.Result{}, assert.AnError
				})

			_, err := r.upNode(t.Context(), envID("a"), nil)

			require.ErrorIs(t, err, ErrOwnershipConflict)
			require.ErrorIs(t, err, session.ErrStepTimeout)
			assert.Equal(t, refused, r.store.Snapshot().Steps[0].Message)
			assert.Contains(t, r.state.Evidence(), envID("a"))
		})
	})

	upErr := uerr.Wrap(assert.AnError, "the tool failed")
	for _, tt := range []struct {
		name          string
		event, result []step.Ownership
		upErr         error
		otherReported bool
		want          []step.Ownership
	}{
		{
			name:  "an undeclared report fails a successful Up, and shutdown calls Down",
			event: []step.Ownership{creating}, want: []step.Ownership{},
		},
		{
			name:   "an undeclared entry in the result fails the step",
			result: []step.Ownership{created}, want: []step.Ownership{},
		},
		{
			name:  "an undeclared report fails with the conflict when Up fails too",
			event: []step.Ownership{creating}, upErr: upErr, want: []step.Ownership{},
		},
		{
			name:  "a key another step reported is not recorded",
			event: []step.Ownership{creating}, result: []step.Ownership{created},
			otherReported: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plugin := newMockstepPlugin(t)
			routes := newMockrouteTable(t)
			r, path := ownershipRun(t, plugin, routes)
			require.NoError(t, r.ownership.Declare(db, []string{"k"}))
			if tt.otherReported {
				require.NoError(t, r.ownership.Update(db, created))
			}
			routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
			routes.EXPECT().ClearStep("env.a").Return()
			plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, _ step.UpRequest, ev step.Events) (step.Result, error) {
					for _, entry := range tt.event {
						ev.Ownership(entry)
					}
					return step.Result{Ownership: tt.result}, tt.upErr
				})

			_, err := r.upNode(t.Context(), envID("a"), nil)

			require.ErrorIs(t, err, ErrOwnershipConflict)
			if tt.upErr != nil {
				require.ErrorIs(t, err, tt.upErr)
			}
			failed := r.store.Snapshot().Steps[0]
			assert.Equal(t, session.Failed, failed.State)
			assert.Equal(t, refused, failed.Message)
			assert.Contains(t, r.state.Evidence(), id)
			assert.ElementsMatch(t, tt.want, loadOwnership(t.Context(), path).Entries(id))
		})
	}
}

func TestUpStepEgress(t *testing.T) {
	t.Run("the egress hosts from Prepare are allowed while Up runs, and after", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		p := newEgressProxy(t)
		r := newUpRun(t, plugin, p, newMocktrafficRelay(t))
		r.caps = preparingCaps([]byte(`#Config: {egress: [...string] | *["registry.example.com"]}`))
		a, _ := r.graph.step(envID("a"))
		a.With = json.RawMessage(`{}`)
		addEnvStep(r, "a", a)
		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req step.UpRequest) (step.PrepareResult, error) {
				assert.JSONEq(t, `{"egress":["registry.example.com"]}`, string(req.Config), "Prepare gets the with block with its defaults")
				return step.PrepareResult{EgressAllow: []string{"registry.example.com"}}, nil
			})
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
				assert.True(t, p.EgressAllowed("registry.example.com"), "the host must be allowed before Up returns")
				return step.Result{}, nil
			})

		_, err := r.upNode(t.Context(), envID("a"), nil)

		require.NoError(t, err)
		assert.True(t, p.EgressAllowed("registry.example.com"), "publishing the result keeps the host")
	})

	t.Run("a rerun replaces the egress hosts and keeps the old routes while Up runs", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		p := newEgressProxy(t)
		r := newUpRun(t, plugin, p, newMocktrafficRelay(t))
		r.caps = preparingCaps(nil)
		route := step.Route{Host: "a.kevin.test", Upstream: step.Upstream{Addr: "127.0.0.1:8080"}}
		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{EgressAllow: []string{"old.example.com"}}, nil).Once()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{Routes: []step.Route{route}}, nil).Once()
		_, err := r.upNode(t.Context(), envID("a"), nil)
		require.NoError(t, err)

		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, nil).Once()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
				assert.False(t, p.EgressAllowed("old.example.com"), "an empty list replaces the old hosts")
				_, routed := p.Lookup("a.kevin.test")
				assert.True(t, routed, "the old routes stay until the rerun publishes")
				return step.Result{Routes: []step.Route{route}}, nil
			}).Once()

		_, err = r.upNode(t.Context(), envID("a"), nil)

		require.NoError(t, err)
	})

	t.Run("a rerun keeps the competing route winner while Up runs", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		p := newEgressProxy(t)
		r := newUpRun(t, plugin, p, newMocktrafficRelay(t))
		r.caps = preparingCaps(nil)
		route := step.Route{Host: "shared.kevin.test", Upstream: step.Upstream{Addr: "a:1"}}
		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, nil).Once()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{Routes: []step.Route{route}}, nil).Once()
		_, err := r.upNode(t.Context(), envID("a"), nil)
		require.NoError(t, err)
		p.SetRoutes("env.b", []proxy.Route{{Host: route.Host, Upstream: "b:1"}})

		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{EgressAllow: []string{"registry.example.com"}}, nil).Once()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
				assert.True(t, p.EgressAllowed("registry.example.com"))
				winner, ok := p.Lookup(route.Host)
				require.True(t, ok)
				assert.Equal(t, "b:1", winner.Upstream)
				return step.Result{Routes: []step.Route{route}}, nil
			}).Once()

		_, err = r.upNode(t.Context(), envID("a"), nil)
		require.NoError(t, err)
		winner, ok := p.Lookup(route.Host)
		require.True(t, ok)
		assert.Equal(t, "a:1", winner.Upstream)
	})

	t.Run("a failed rerun clears only its own egress", func(t *testing.T) {
		for _, failure := range []string{"render", "Prepare"} {
			t.Run(failure, func(t *testing.T) {
				plugin := newMockstepPlugin(t)
				p := newEgressProxy(t, "global.example.com")
				p.SetEgress("env.b", []string{"shared.example.com"})
				r := newUpRun(t, plugin, p, newMocktrafficRelay(t))
				r.caps = preparingCaps(nil)
				plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{
					EgressAllow: []string{"own.example.com", "global.example.com", "shared.example.com"},
				}, nil).Once()
				plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, nil).Once()
				_, err := r.upNode(t.Context(), envID("a"), nil)
				require.NoError(t, err)
				require.True(t, p.EgressAllowed("own.example.com"))

				if failure == "render" {
					a, _ := r.graph.step(envID("a"))
					a.With = json.RawMessage(`{"image":"${needs.missing.out.x}"}`)
					addEnvStep(r, "a", a)
				} else {
					plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, assert.AnError).Once()
				}
				_, err = r.upNode(t.Context(), envID("a"), nil)
				if failure == "Prepare" {
					require.ErrorIs(t, err, assert.AnError)
				} else {
					require.Error(t, err)
				}
				assert.False(t, p.EgressAllowed("own.example.com"))
				assert.True(t, p.EgressAllowed("global.example.com"))
				assert.True(t, p.EgressAllowed("shared.example.com"))
			})
		}
	})
}

func TestUpStepFailures(t *testing.T) {
	t.Run("a relay failure fails the step", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		rl := newMocktrafficRelay(t)
		r := newUpRun(t, plugin, routes, rl)
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{
			Routes: []step.Route{{Host: "fake.example.com", Upstream: step.Upstream{Addr: "127.0.0.1:9090"}, Intercept: &step.Intercept{Ports: []int{443}}}},
		}, nil)
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		routes.EXPECT().SetRoutes("env.a", mock.Anything).Return()
		routes.EXPECT().ClearStep("env.a").Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "env.a", []relay.Intercept{{Host: "fake.example.com", Ports: []int{443}}}).Return(assert.AnError)
		rl.EXPECT().SetIntercepts(mock.Anything, "env.a", []relay.Intercept(nil)).Return(nil)

		_, err := r.upNode(t.Context(), envID("a"), nil)

		require.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, session.Failed, r.store.Snapshot().Steps[0].State)
	})

	t.Run("a with block that does not render clears the step's routes", func(t *testing.T) {
		routes := newMockrouteTable(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, newMocktrafficRelay(t))
		step, _ := r.graph.step(envID("a"))
		step.With = json.RawMessage(`{"image":"${needs.missing.out.x}"}`)
		addEnvStep(r, "a", step)
		routes.EXPECT().ClearStep("env.a").Return()

		_, err := r.upNode(t.Context(), envID("a"), nil)

		require.Error(t, err)
	})

	t.Run("a failed Up publishes nothing", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, assert.AnError)
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		routes.EXPECT().ClearStep("env.a").Return()

		_, err := r.upNode(t.Context(), envID("a"), nil)

		require.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, session.Failed, r.store.Snapshot().Steps[0].State)
	})

	t.Run("a step that is already running reports ErrStepBusy and changes no proxy rule", func(t *testing.T) {
		// The mocks fail the test on any call.
		r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))
		unlock, ok := r.state.TryLock(envID("a"))
		require.True(t, ok)
		defer unlock()

		_, err := r.upNode(t.Context(), envID("a"), nil)

		require.ErrorIs(t, err, session.ErrStepBusy)
		assert.EqualError(t, err, "env.a: session: step is already running")
	})
}

// newEgressProxy returns a real proxy that denies egress, so a test can ask
// what it allows at any moment.
func newEgressProxy(t *testing.T, allow ...string) *proxy.Proxy {
	t.Helper()
	t.Setenv(statedir.UserStateDirEnv, t.TempDir())
	t.Setenv(statedir.ProjectStateDirEnv, t.TempDir())
	authority, err := ca.NewManager("cwd", "", "egress", ca.Options{}).LoadOrGenerateIntermediate()
	require.NoError(t, err)
	p, err := proxy.New(authority, proxy.Options{Domain: "kevin.home", Deny: true, Allow: allow})
	require.NoError(t, err)
	return p
}

func TestStepTimeout(t *testing.T) {
	for _, timeout := range []bool{true, false} {
		t.Run(strconv.FormatBool(timeout), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, plugin := configuredRun(t, `env: {slow: {uses: "echo:echo", timeout: "50ms"}, next: {uses: "echo:echo", needs: ["slow"]}}`)
				var events bytes.Buffer
				r.events = &events
				plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
					if timeout {
						<-ctx.Done()
						return step.Result{}, ctx.Err()
					}
					return step.Result{}, nil
				}).Times(map[bool]int{true: 1, false: 2}[timeout])
				plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(map[bool]int{true: 1, false: 2}[timeout])
				err := r.up(t.Context())
				if timeout {
					require.Error(t, err)
					assert.Contains(t, events.String(), "timed out after 50ms; raise timeout in kevin.cue")
					assert.NotContains(t, events.String(), "next             up")
				} else {
					require.NoError(t, err)
				}
				require.NoError(t, r.down(t.Context(), config.ScopeEnv))
				assert.Contains(t, events.String(), "slow             removed")
			})
		})
	}
}
