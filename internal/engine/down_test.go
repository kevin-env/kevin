package engine

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/step"
)

func TestDownOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, plugin := configuredRun(t, `env: {
			a: uses: "echo:echo"
			b: {uses: "echo:echo", needs: ["a"]}
			c: {uses: "echo:echo", needs: ["a"]}
			d: {uses: "echo:echo", needs: ["b", "c"]}
		}`)
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, nil).Times(4)
		entered := make(chan string, 4)
		release := make(chan struct{})
		plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req step.DownRequest, _ step.Events) error {
				entered <- req.Step
				<-release
				return nil
			}).Times(4)

		require.NoError(t, r.up(t.Context()))
		done := make(chan error, 1)
		go func() { done <- r.down(t.Context()) }()
		assert.Equal(t, "d", <-entered)
		synctest.Wait()
		assert.Empty(t, entered)
		release <- struct{}{}
		first, second := <-entered, <-entered
		assert.ElementsMatch(t, []string{"b", "c"}, []string{first, second})
		release <- struct{}{}
		synctest.Wait()
		assert.Empty(t, entered)
		release <- struct{}{}
		assert.Equal(t, "a", <-entered)
		release <- struct{}{}
		require.NoError(t, <-done)
	})
}

func TestDownStep(t *testing.T) {
	newDownRun := func(t *testing.T, plugin stepPlugin, routes routeTable, down bool) *run {
		t.Helper()
		r := newUpRun(t, plugin, routes, newMocktrafficRelay(t))
		r.caps = map[string]launcher.Info{"echo": {Steps: []launcher.StepInfo{{Name: "echo", Down: down}}}}
		return r
	}
	stateOf := func(r *run) session.State { return r.store.Snapshot().Steps[0].State }

	t.Run("sends the step's outputs to Down and marks it removed", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		routes := newMockrouteTable(t)
		r := newDownRun(t, plugin, routes, true)
		routes.EXPECT().ClearStep("a").Return()
		outputs := output.Map{"id": output.Value{String: "abc"}}
		plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req step.DownRequest, _ step.Events) error {
				assert.Equal(t, "a", req.Step)
				assert.Equal(t, "echo", req.Type)
				assert.Equal(t, outputs, req.Outputs)
				return nil
			})

		_, err := r.downStep(t.Context(), "a", nil, map[string]output.Map{"a": outputs})

		require.NoError(t, err)
		assert.Equal(t, session.Removed, stateOf(r))
	})

	t.Run("a Down error fails the step, keeps its routes and is returned", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		r := newDownRun(t, plugin, newMockrouteTable(t), true)
		plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).Return(assert.AnError)

		_, err := r.downStep(t.Context(), "a", nil, nil)

		require.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, session.Failed, stateOf(r))
	})

	t.Run("prepared egress stays available during Down", func(t *testing.T) {
		for _, tt := range []struct {
			name    string
			downErr error
		}{
			{name: "successful removal"},
			{name: "Down failure", downErr: assert.AnError},
		} {
			t.Run(tt.name, func(t *testing.T) {
				plugin := newMockstepPlugin(t)
				p := newEgressProxy(t)
				r := newDownRun(t, plugin, p, true)
				r.caps = preparingCaps(nil)
				caps := r.caps["echo"]
				caps.Steps[0].Down = true
				r.caps["echo"] = caps
				plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{EgressAllow: []string{"registry.example.com"}}, nil)
				plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, nil)
				_, err := r.upStep(t.Context(), "a", nil)
				require.NoError(t, err)
				require.True(t, p.EgressAllowed("registry.example.com"))

				plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
					func(context.Context, step.DownRequest, step.Events) error {
						assert.True(t, p.EgressAllowed("registry.example.com"))
						return tt.downErr
					})
				_, err = r.downStep(t.Context(), "a", nil, nil)

				if tt.downErr != nil {
					require.ErrorIs(t, err, tt.downErr)
					assert.True(t, p.EgressAllowed("registry.example.com"))
					assert.Equal(t, session.Failed, stateOf(r))
				} else {
					require.NoError(t, err)
					assert.False(t, p.EgressAllowed("registry.example.com"))
					assert.Equal(t, session.Removed, stateOf(r))
				}
			})
		}
	})

	t.Run("a step type without Down is removed without calling the plugin", func(t *testing.T) {
		routes := newMockrouteTable(t)
		r := newDownRun(t, newMockstepPlugin(t), routes, false)
		routes.EXPECT().ClearStep("a").Return()
		w := &watcher{}
		r.events = w

		_, err := r.downStep(t.Context(), "a", nil, nil)

		require.NoError(t, err)
		assert.Equal(t, session.Removed, stateOf(r))
		assert.NotContains(t, w.String(), "a                down")
		assert.NotContains(t, w.String(), "a                removed")
	})
}

func TestDownMissingDependencyOutputs(t *testing.T) {
	const body = `env: {
		cluster: uses: "echo:echo"
		seed:    {uses: "echo:echo", needs: ["cluster"], with: message: "${needs.cluster.out.context}"}
		plain:   {uses: "echo:echo", needs: ["cluster"], with: message: "plain"}
	}`
	setup := func(t *testing.T, unexported map[string]error) (*run, *watcher, *[]string) {
		t.Helper()
		r, plugin := configuredRun(t, body)
		r.unexported = unexported
		r.state.Complete(map[string]output.Map{"cluster": nil, "seed": nil, "plain": nil})
		var downs []string
		plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req step.DownRequest, _ step.Events) error {
				downs = append(downs, req.Step)
				return nil
			}).Maybe()
		w := &watcher{}
		r.events = w
		return r, w, &downs
	}

	t.Run("a dependent reading a missing output is skipped", func(t *testing.T) {
		r, w, downs := setup(t, map[string]error{"cluster": assert.AnError})

		require.NoError(t, r.down(t.Context()))

		assert.ElementsMatch(t, []string{"cluster", "plain"}, *downs)
		assert.Contains(t, w.String(), "seed             skipped: no outputs from cluster")
		for _, s := range r.store.Snapshot().Steps {
			if s.Name == "seed" {
				assert.Equal(t, session.Skipped, s.State)
			}
		}
	})

	t.Run("a render error is returned when the dependency was exported", func(t *testing.T) {
		r, _, _ := setup(t, map[string]error{})

		require.ErrorContains(t, r.down(t.Context()), "no such key")
	})
}
