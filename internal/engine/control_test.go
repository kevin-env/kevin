package engine

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/proxy"
	"github.com/kevin-env/kevin/internal/run/api"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/step"
)

type cascadeCall struct {
	method string
	req    step.UpRequest
}

type cascadePlugin struct {
	mu    sync.Mutex
	calls []cascadeCall
}

func (p *cascadePlugin) record(method string, req step.UpRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, cascadeCall{method: method, req: req})
}

func (p *cascadePlugin) Prepare(_ context.Context, req step.UpRequest) (step.PrepareResult, error) {
	p.record("Prepare", req)
	return step.PrepareResult{}, nil
}

func (p *cascadePlugin) Up(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
	p.record("Up", req)
	return step.Result{Outputs: output.Map{"value": {String: "updated"}}}, nil
}

func (p *cascadePlugin) Ensure(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
	p.record("Ensure", req)
	return step.Result{Outputs: output.Map{"value": {String: "updated"}}}, nil
}

func (p *cascadePlugin) Down(_ context.Context, req step.DownRequest, _ step.Events) error {
	p.record("Down", step.UpRequest{Step: req.Step, Env: req.Env})
	return nil
}

func (p *cascadePlugin) Export(_ context.Context, _ step.ExportRequest) (step.ExportResult, error) {
	p.record("Export", step.UpRequest{})
	return step.ExportResult{}, nil
}

func (p *cascadePlugin) CallTool(_ context.Context, _ step.ToolCall) (step.ToolResult, error) {
	p.record("CallTool", step.UpRequest{})
	return step.ToolResult{}, nil
}

func TestScopedGroupCascade(t *testing.T) {
	r, _ := configuredRun(t, `setup: stack: {steps: db: uses: "echo:echo", outputs: value: "${needs.db.out.value}"}
env: {stack: steps: db: uses: "echo:echo", consumer: {uses: "echo:echo", needs: ["setup.stack"], with: value: "${setup.stack.out.value}"}}`)
	plugin := &cascadePlugin{}
	r.plugins["echo"] = plugin
	r.caps = map[string]launcher.Info{"echo": {Steps: []launcher.StepInfo{{Name: "echo", Idempotent: true}}}}
	old := output.Map{"value": {String: "old"}}
	complete(r, config.ScopeSetup, map[string]output.Map{"stack.db": old, "stack": old})
	complete(r, config.ScopeEnv, map[string]output.Map{"stack.db": old, "stack": old, "consumer": old})

	require.ErrorIs(t, r.RerunStep(t.Context(), "stack.db", true), config.ErrAmbiguousSelector)
	require.ErrorIs(t, r.RerunStep(t.Context(), "setup.stack", true), session.ErrUnknownStep)
	require.NoError(t, r.RerunStep(t.Context(), "setup.stack.db", true))
	plugin.mu.Lock()
	calls := append([]cascadeCall(nil), plugin.calls...)
	plugin.mu.Unlock()
	require.Len(t, calls, 2)
	assert.Equal(t, "Ensure", calls[0].method)
	assert.Equal(t, config.StepID{Scope: config.ScopeSetup, Name: "stack.db"}, config.StepID{Scope: calls[0].req.Env.Scope, Name: calls[0].req.Step})
	assert.Equal(t, "Up", calls[1].method)
	consumer := config.StepID{Scope: calls[1].req.Env.Scope, Name: calls[1].req.Step}
	assert.Equal(t, envID("consumer"), consumer)
	assert.JSONEq(t, `{"value":"updated"}`, string(calls[1].req.Config))
	current := r.state.Current()
	updated := output.Map{"value": {String: "updated"}}
	assert.Equal(t, updated, current[config.StepID{Scope: config.ScopeSetup, Name: "stack"}])
	assert.Equal(t, old, current[envID("stack")])
	assert.Equal(t, old, current[envID("stack.db")])
	assert.Equal(t, updated, current[envID("consumer")])
}

func TestRerun(t *testing.T) {
	t.Run("reports the step and the proxy requests denied while it ran", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
		r.store.Record(session.Request{Time: time.Now().Add(-time.Hour), Denied: true, Host: "stale.example.com"})
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
				r.store.Record(session.Request{Time: time.Now().Add(time.Minute), Denied: true, Method: "GET", Host: "blocked.example.com", Path: "/data"})
				r.store.Record(session.Request{Time: time.Now().Add(time.Minute), Host: "allowed.example.com"})
				return step.Result{}, nil
			})
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		routes.EXPECT().SetRoutes("env.a", []proxy.Route{}).Return()

		got, err := r.Rerun(t.Context(), api.RerunRequest{Step: "a"})

		require.NoError(t, err)
		assert.Equal(t, "a", got.Step)
		assert.False(t, got.Failed)
		require.Len(t, got.Changed, 1, "the targeted step is always reported")
		assert.Equal(t, "a", got.Changed[0].Name)
		assert.Equal(t, "ready", got.Changed[0].State)
		require.Len(t, got.Denied, 1)
		assert.Equal(t, "blocked.example.com", got.Denied[0].Host)
		assert.Equal(t, "/data", got.Denied[0].Path)
	})

	t.Run("a step that ran and failed is a result, not an error", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, assert.AnError)
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		routes.EXPECT().ClearStep("env.a").Return()

		got, err := r.Rerun(t.Context(), api.RerunRequest{Step: "a"})

		require.NoError(t, err)
		assert.True(t, got.Failed)
		require.Len(t, got.Changed, 1)
		assert.Equal(t, "failed", got.Changed[0].State)
		assert.NotEmpty(t, got.Changed[0].Message)
	})

	t.Run("a plugin cancellation with a live caller is a failed result", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, context.Canceled)
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		routes.EXPECT().ClearStep("env.a").Return()

		got, err := r.Rerun(t.Context(), api.RerunRequest{Step: "a"})

		require.NoError(t, err)
		assert.True(t, got.Failed)
		require.Len(t, got.Changed, 1)
		assert.Equal(t, "failed", got.Changed[0].State)
	})

	t.Run("a canceled context is an error, not a result", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		routes.EXPECT().ClearStep("env.a").Return()
		ctx, cancel := context.WithCancel(t.Context())
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
				cancel()
				return step.Result{}, context.Canceled
			})

		_, err := r.Rerun(ctx, api.RerunRequest{Step: "a"})

		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("a cascaded dependent that fails is a result", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
		addEnvStep(r, "b", config.Step{Uses: config.StepRef{Plugin: "echo", Step: "echo"}, Needs: []config.Need{{Step: "a"}}})
		require.NoError(t, r.registerSteps(r.store))
		complete(r, config.ScopeEnv, map[string]output.Map{"a": nil, "b": nil})
		r.caps = map[string]launcher.Info{"echo": {Steps: []launcher.StepInfo{{Name: "echo", Idempotent: true}}}}
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
				if req.Step == "b" {
					return step.Result{}, assert.AnError
				}
				return step.Result{}, nil
			})
		routes.EXPECT().SetEgress("env.a", []string(nil)).Return()
		routes.EXPECT().SetRoutes("env.a", []proxy.Route{}).Return()
		routes.EXPECT().SetEgress("env.b", []string(nil)).Return()
		routes.EXPECT().ClearStep("env.b").Return()

		got, err := r.Rerun(t.Context(), api.RerunRequest{Step: "a", Cascade: true})

		require.NoError(t, err)
		assert.False(t, got.Failed, "the targeted step succeeded")
		names := make(map[string]string)
		for _, st := range got.Changed {
			names[st.Name] = st.State
		}
		assert.Equal(t, "ready", names["a"])
		assert.Equal(t, "failed", names["b"])
	})

	t.Run("rejects an unknown step", func(t *testing.T) {
		r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))

		_, err := r.Rerun(t.Context(), api.RerunRequest{Step: "nope"})

		require.ErrorIs(t, err, session.ErrUnknownStep)
	})

	t.Run("rejects a step that is already running", func(t *testing.T) {
		r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))
		unlock, ok := r.state.TryLock(envID("a"))
		require.True(t, ok)
		defer unlock()

		_, err := r.Rerun(t.Context(), api.RerunRequest{Step: "a"})

		require.ErrorIs(t, err, session.ErrStepBusy)
	})

	t.Run("names the step when another rerun is running", func(t *testing.T) {
		r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))
		r.rerunMu.Lock()
		defer r.rerunMu.Unlock()

		_, err := r.Rerun(t.Context(), api.RerunRequest{Step: "a"})

		require.ErrorIs(t, err, session.ErrStepBusy)
		assert.EqualError(t, err, "env.a: session: step is already running: another rerun is running")
	})
}
