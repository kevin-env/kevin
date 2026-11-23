package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/pki/ca"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/proxy"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/statedir"
	"github.com/kevin-env/kevin/internal/step"
)

func TestPlanUp(t *testing.T) {
	t.Run("builds the Up request from the step", func(t *testing.T) {
		r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))
		step := r.steps["a"]
		step.With = json.RawMessage(`{"image":"nginx"}`)
		step.Timeout = config.Timeout(5 * time.Second)
		r.steps["a"] = step

		plan, err := r.planUp(t.Context(), "a", nil)

		require.NoError(t, err)
		assert.Equal(t, "a", plan.req.Step)
		assert.Equal(t, "echo", plan.req.Type)
		assert.JSONEq(t, `{"image":"nginx"}`, string(plan.req.Config))
		assert.Equal(t, 5*time.Second, plan.timeout)
		assert.Same(t, r.plugins["echo"], plan.client)
	})

	t.Run("a with block that does not render fails the step", func(t *testing.T) {
		r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))
		step := r.steps["a"]
		step.With = json.RawMessage(`{"image":"${needs.missing.out.x}"}`)
		r.steps["a"] = step

		_, err := r.planUp(t.Context(), "a", nil)

		require.Error(t, err)
		assert.Equal(t, session.Failed, r.store.Snapshot().Steps[0].State)
	})
}

func TestCallUp(t *testing.T) {
	t.Run("an Up that outlives its timeout reports ErrStepTimeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			plugin := newMockstepPlugin(t)
			routes := newMockrouteTable(t)
			r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
			routes.EXPECT().SetEgress("a", []string(nil)).Return()
			plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
				func(ctx context.Context, _ step.UpRequest, _ step.Events) (step.Result, error) {
					<-ctx.Done()
					return step.Result{}, ctx.Err()
				})

			_, err := r.callUp(t.Context(), upPlan{name: "a", client: plugin, req: step.UpRequest{}, timeout: time.Millisecond}, time.Now())

			require.ErrorIs(t, err, session.ErrStepTimeout)
			assert.Equal(t, session.Failed, r.store.Snapshot().Steps[0].State)
			assert.Equal(t, []string{"a"}, r.state.Interrupted(), "Up ran, so shutdown calls Down")
		})
	})

	t.Run("a plugin error fails the step", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
		routes.EXPECT().SetEgress("a", []string(nil)).Return()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, assert.AnError)

		_, err := r.callUp(t.Context(), upPlan{name: "a", client: plugin, req: step.UpRequest{}}, time.Now())

		require.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, session.Failed, r.store.Snapshot().Steps[0].State)
	})

	t.Run("a Prepare error fails the step before Up", func(t *testing.T) {
		// The mocks fail the test on a call to Up or to the proxy.
		plugin := newMockstepPlugin(t)
		r := newUpRun(t, plugin, newMockrouteTable(t), newMocktrafficRelay(t))
		r.caps = preparingCaps(nil)
		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, assert.AnError)

		_, err := r.callUp(t.Context(), upPlan{name: "a", ref: echoRef, client: plugin}, time.Now())

		require.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, session.Failed, r.store.Snapshot().Steps[0].State)
		assert.Empty(t, r.state.Interrupted(), "Up never ran, so shutdown calls no Down")
	})

	t.Run("a failed Prepare preserves an earlier interrupted Up", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		r := newUpRun(t, plugin, newMockrouteTable(t), newMocktrafficRelay(t))
		r.caps = preparingCaps(nil)
		r.state.MarkStarted("a")
		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, assert.AnError)

		_, err := r.callUp(t.Context(), upPlan{name: "a", ref: echoRef, client: plugin}, time.Now())

		require.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, []string{"a"}, r.state.Interrupted())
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

		_, err := r.callUp(ctx, upPlan{name: "a", ref: echoRef, client: plugin}, time.Now())

		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, r.state.Interrupted())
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

			_, err := r.callUp(t.Context(), upPlan{name: "a", ref: echoRef, client: plugin, timeout: time.Millisecond}, time.Now())

			require.ErrorIs(t, err, session.ErrStepTimeout)
			assert.Empty(t, r.state.Interrupted(), "Up never ran, so shutdown calls no Down")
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
		routes.EXPECT().SetRoutes("a", []proxy.Route{}).Return()
		plan := upPlan{name: "a", ref: config.StepRef{Plugin: "echo", Step: "echo"}}
		result := step.Result{Outputs: output.Map{"url": {String: "http://a"}}}

		out, err := r.publish(t.Context(), plan, result, time.Now())

		require.NoError(t, err)
		assert.Equal(t, output.Map{"url": {String: "http://a"}}, out)
		assert.Equal(t, out, r.state.Snapshot()["a"])
		assert.Equal(t, session.Ready, r.store.Snapshot().Steps[0].State)
	})

	t.Run("details reach the session", func(t *testing.T) {
		routes := newMockrouteTable(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, newMocktrafficRelay(t))
		routes.EXPECT().SetRoutes("a", []proxy.Route{}).Return()
		plan := upPlan{name: "a", ref: config.StepRef{Plugin: "echo", Step: "echo"}}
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
		routes.EXPECT().SetRoutes("a", mock.Anything).Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "a", []relay.Intercept{{Host: "fake.example.com", Ports: []int{443}}}).Return(assert.AnError)
		plan := upPlan{name: "a", ref: config.StepRef{Plugin: "echo", Step: "echo"}}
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
		routes.EXPECT().SetRoutes("a", mock.Anything).Return()

		require.NoError(t, r.addRoutes(t.Context(), "a", step.Result{}))
	})

	t.Run("a rerun that drops its intercept releases it", func(t *testing.T) {
		routes := newMockrouteTable(t)
		rl := newMocktrafficRelay(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, rl)
		routes.EXPECT().SetRoutes("a", mock.Anything).Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "a", []relay.Intercept{{Host: "fake.example.com", Ports: []int{8443}}}).Return(nil).Once()
		rl.EXPECT().SetIntercepts(mock.Anything, "a", []relay.Intercept(nil)).Return(nil).Once()

		require.NoError(t, r.addRoutes(t.Context(), "a", intercepted))
		require.NoError(t, r.addRoutes(t.Context(), "a", step.Result{}))
		assert.False(t, r.state.Intercepting("a"))
		require.NoError(t, r.addRoutes(t.Context(), "a", step.Result{}), "a step with nothing left to release asks nothing more of the relay")
	})
}

func TestAddRoutesReleaseFailure(t *testing.T) {
	routes := newMockrouteTable(t)
	rl := newMocktrafficRelay(t)
	r := newUpRun(t, newMockstepPlugin(t), routes, rl)
	r.state.SetIntercepting("a", true)
	routes.EXPECT().SetRoutes("a", mock.Anything).Return()
	rl.EXPECT().SetIntercepts(mock.Anything, "a", []relay.Intercept(nil)).Return(assert.AnError)

	err := r.addRoutes(t.Context(), "a", step.Result{})

	require.ErrorIs(t, err, assert.AnError)
	assert.True(t, r.state.Intercepting("a"), "the release did not happen, so clearRoutes must try again")
}

func TestClearRoutes(t *testing.T) {
	t.Run("releases the intercepts of a step that had some", func(t *testing.T) {
		routes := newMockrouteTable(t)
		rl := newMocktrafficRelay(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, rl)
		r.state.SetIntercepting("a", true)
		routes.EXPECT().ClearStep("a").Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "a", []relay.Intercept(nil)).Return(nil)

		r.clearRoutes(t.Context(), "a")

		assert.False(t, r.state.Intercepting("a"))
	})

	t.Run("a failed release keeps the step marked for a retry", func(t *testing.T) {
		routes := newMockrouteTable(t)
		rl := newMocktrafficRelay(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, rl)
		r.state.SetIntercepting("a", true)
		routes.EXPECT().ClearStep("a").Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "a", []relay.Intercept(nil)).Return(assert.AnError)

		r.clearRoutes(t.Context(), "a")

		assert.True(t, r.state.Intercepting("a"))
	})

	t.Run("a failed release is a warning", func(t *testing.T) {
		routes := newMockrouteTable(t)
		rl := newMocktrafficRelay(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, rl)
		r.state.SetIntercepting("a", true)
		routes.EXPECT().ClearStep("a").Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "a", []relay.Intercept(nil)).Return(assert.AnError)

		assert.NotPanics(t, func() { r.clearRoutes(t.Context(), "a") })
	})

	t.Run("a step with no intercepts never calls the relay", func(t *testing.T) {
		routes := newMockrouteTable(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, newMocktrafficRelay(t))
		routes.EXPECT().ClearStep("a").Return()

		r.clearRoutes(t.Context(), "a")
	})

	t.Run("Teardown has neither proxy nor relay", func(t *testing.T) {
		r := &run{}

		assert.NotPanics(t, func() { r.clearRoutes(t.Context(), "a") })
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
		routes.EXPECT().SetEgress("a", []string(nil)).Return()
		routes.EXPECT().SetRoutes("a", []proxy.Route{
			{Host: "a.kevin.test", Upstream: "127.0.0.1:8080", TLS: true, Mode: proxy.RouteModeMITM},
			{Host: "fake.example.com", Upstream: "127.0.0.1:9090", Mode: proxy.RouteModeMITM},
		}).Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "a", []relay.Intercept{{Host: "fake.example.com", Ports: []int{443}}}).Return(nil)
		rl.EXPECT().ApplyFault(mock.Anything, mock.Anything).Return(nil)

		out, err := r.upStep(t.Context(), "a", nil)

		require.NoError(t, err)
		assert.Equal(t, output.Map{"url": {String: "http://a"}}, out)
		assert.Equal(t, []string{"f1"}, r.state.faults["a"])
		assert.Equal(t, session.Ready, r.store.Snapshot().Steps[0].State)
	})
}

func TestUpStepEgress(t *testing.T) {
	t.Run("the egress hosts from Prepare are allowed while Up runs, and after", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		p := newEgressProxy(t)
		r := newUpRun(t, plugin, p, newMocktrafficRelay(t))
		r.caps = preparingCaps([]byte(`#Config: {egress: [...string] | *["registry.example.com"]}`))
		a := r.steps["a"]
		a.With = json.RawMessage(`{}`)
		r.steps["a"] = a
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

		_, err := r.upStep(t.Context(), "a", nil)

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
		_, err := r.upStep(t.Context(), "a", nil)
		require.NoError(t, err)

		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, nil).Once()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
				assert.False(t, p.EgressAllowed("old.example.com"), "an empty list replaces the old hosts")
				_, routed := p.Lookup("a.kevin.test")
				assert.True(t, routed, "the old routes stay until the rerun publishes")
				return step.Result{Routes: []step.Route{route}}, nil
			}).Once()

		_, err = r.upStep(t.Context(), "a", nil)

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
		_, err := r.upStep(t.Context(), "a", nil)
		require.NoError(t, err)
		p.SetRoutes("b", []proxy.Route{{Host: route.Host, Upstream: "b:1"}})

		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{EgressAllow: []string{"registry.example.com"}}, nil).Once()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
				assert.True(t, p.EgressAllowed("registry.example.com"))
				winner, ok := p.Lookup(route.Host)
				require.True(t, ok)
				assert.Equal(t, "b:1", winner.Upstream)
				return step.Result{Routes: []step.Route{route}}, nil
			}).Once()

		_, err = r.upStep(t.Context(), "a", nil)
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
				p.SetEgress("b", []string{"shared.example.com"})
				r := newUpRun(t, plugin, p, newMocktrafficRelay(t))
				r.caps = preparingCaps(nil)
				plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{
					EgressAllow: []string{"own.example.com", "global.example.com", "shared.example.com"},
				}, nil).Once()
				plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, nil).Once()
				_, err := r.upStep(t.Context(), "a", nil)
				require.NoError(t, err)
				require.True(t, p.EgressAllowed("own.example.com"))

				if failure == "render" {
					a := r.steps["a"]
					a.With = json.RawMessage(`{"image":"${needs.missing.out.x}"}`)
					r.steps["a"] = a
				} else {
					plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, assert.AnError).Once()
				}
				_, err = r.upStep(t.Context(), "a", nil)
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

	t.Run("preserves egress for interrupted attempts", func(t *testing.T) {
		unavailable := status.Error(codes.Unavailable, "disconnected")
		tests := []struct {
			name     string
			timeout  time.Duration
			cancel   bool
			preserve bool
			up       func(ctx context.Context) error
			wantErr  error
		}{
			{name: "Up fails", up: func(context.Context) error { return assert.AnError }, wantErr: assert.AnError},
			{
				name: "transport unavailable", preserve: true,
				up: func(context.Context) error { return unavailable }, wantErr: unavailable,
			},
			{
				name: "Up times out", timeout: time.Millisecond, preserve: true,
				up:      func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
				wantErr: session.ErrStepTimeout,
			},
			{
				name: "the run is canceled", cancel: true, preserve: true,
				up:      func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
				wantErr: context.Canceled,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					plugin := newMockstepPlugin(t)
					p := newEgressProxy(t)
					p.SetRoutes("a", []proxy.Route{{Host: "old.example.com", Upstream: "localhost:80"}})
					r := newUpRun(t, plugin, p, newMocktrafficRelay(t))
					r.caps = preparingCaps(nil)
					a := r.steps["a"]
					a.Timeout = config.Timeout(tt.timeout)
					r.steps["a"] = a
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{EgressAllow: []string{"registry.example.com"}}, nil)
					plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
						func(ctx context.Context, _ step.UpRequest, _ step.Events) (step.Result, error) {
							assert.True(t, p.EgressAllowed("registry.example.com"))
							if tt.cancel {
								cancel()
							}
							return step.Result{}, tt.up(ctx)
						})

					_, err := r.upStep(ctx, "a", nil)

					require.ErrorIs(t, err, tt.wantErr)
					assert.Equal(t, tt.preserve, p.EgressAllowed("registry.example.com"))
					_, routed := p.Lookup("old.example.com")
					assert.False(t, routed)
					if tt.preserve {
						assert.Equal(t, []string{"a"}, r.state.Interrupted())
					}
				})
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
		routes.EXPECT().SetEgress("a", []string(nil)).Return()
		routes.EXPECT().SetRoutes("a", mock.Anything).Return()
		routes.EXPECT().ClearStep("a").Return()
		rl.EXPECT().SetIntercepts(mock.Anything, "a", []relay.Intercept{{Host: "fake.example.com", Ports: []int{443}}}).Return(assert.AnError)
		rl.EXPECT().SetIntercepts(mock.Anything, "a", []relay.Intercept(nil)).Return(nil)

		_, err := r.upStep(t.Context(), "a", nil)

		require.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, session.Failed, r.store.Snapshot().Steps[0].State)
	})

	t.Run("a with block that does not render clears the step's routes", func(t *testing.T) {
		routes := newMockrouteTable(t)
		r := newUpRun(t, newMockstepPlugin(t), routes, newMocktrafficRelay(t))
		step := r.steps["a"]
		step.With = json.RawMessage(`{"image":"${needs.missing.out.x}"}`)
		r.steps["a"] = step
		routes.EXPECT().ClearStep("a").Return()

		_, err := r.upStep(t.Context(), "a", nil)

		require.Error(t, err)
	})

	t.Run("a failed Up publishes nothing", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, assert.AnError)
		routes.EXPECT().SetEgress("a", []string(nil)).Return()
		routes.EXPECT().ClearStep("a").Return()

		_, err := r.upStep(t.Context(), "a", nil)

		require.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, session.Failed, r.store.Snapshot().Steps[0].State)
	})

	t.Run("a step that is already running reports ErrStepBusy and changes no proxy rule", func(t *testing.T) {
		// The mocks fail the test on any call.
		r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))
		unlock, ok := r.state.TryLock("a")
		require.True(t, ok)
		defer unlock()

		_, err := r.upStep(t.Context(), "a", nil)

		require.ErrorIs(t, err, session.ErrStepBusy)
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
				require.NoError(t, r.down(t.Context()))
				assert.Contains(t, events.String(), "slow             removed")
			})
		})
	}
}
