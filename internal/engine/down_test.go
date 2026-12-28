package engine

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/step"
	"github.com/kevin-env/kevin/internal/uerr"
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
		go func() { done <- r.down(t.Context(), config.ScopeEnv) }()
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

func TestDownCanceledFailedTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, plugin := configuredRun(t, `env: {a: uses: "echo:echo", b: {uses: "echo:echo", needs: ["a"]}}`)
		complete(r, config.ScopeEnv, map[string]output.Map{"a": nil, "b": nil})
		r.store.SetStep(envID("a"), session.Failed, "earlier failure")
		entered := make(chan string, 2)
		plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(ctx context.Context, req step.DownRequest, _ step.Events) error {
				entered <- req.Step
				<-ctx.Done()
				return nil
			}).Maybe()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- r.down(ctx, config.ScopeEnv) }()
		assert.Equal(t, "b", <-entered)
		synctest.Wait()
		cancel()
		err := <-done

		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, entered)
		for _, s := range r.store.Snapshot().Steps {
			if s.ID() == envID("a") {
				assert.Equal(t, session.Failed, s.State)
				assert.Equal(t, "earlier failure", s.Message)
			}
		}
	})
}

func TestInterruptedDownContinuesCleanup(t *testing.T) {
	r, plugin := configuredRun(t, `env: {a: uses: "echo:echo", b: {uses: "echo:echo", needs: ["a"]}, c: uses: "echo:echo"}`)
	complete(r, config.ScopeEnv, map[string]output.Map{"a": nil, "b": nil, "c": nil})
	var log callLog
	plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req step.DownRequest, _ step.Events) error {
			log.add(req.Step)
			if req.Step == "b" {
				return context.DeadlineExceeded
			}
			return nil
		}).Maybe()
	rt := &reapRuntime{names: []string{"a-container", "orphan"}}
	r.runtime = rt
	rl := newMocktrafficRelay(t)
	err := r.drainAndShutdown(t.Context(), rl, false)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ElementsMatch(t, []string{"b", "c"}, log.all())
	assert.Empty(t, rt.removed)
	assert.False(t, rt.networkRem)
}

func TestShutdownSkippedDown(t *testing.T) {
	r, plugin := configuredRun(t, `env: {
		a: uses: "echo:echo"
		b: {uses: "echo:echo", needs: ["a"], with: message: "${needs.a.out.k}"}
		c: uses: "echo:echo"
	}`)
	complete(r, config.ScopeEnv, map[string]output.Map{"a": nil, "b": nil, "c": nil})
	r.unexported = map[config.StepID]error{envID("a"): assert.AnError}
	var log callLog
	plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req step.DownRequest, _ step.Events) error {
			log.add(req.Step)
			return nil
		}).Maybe()
	rt := &reapRuntime{names: []string{"a-container", "orphan"}}
	r.runtime = rt
	rl := newMocktrafficRelay(t)

	err := r.drainAndShutdown(t.Context(), rl, false)

	require.ErrorContains(t, err, "no outputs from a")
	assert.Equal(t, []string{"c"}, log.all())
	assert.Empty(t, rt.removed)
	assert.False(t, rt.networkRem)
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
		routes.EXPECT().ClearStep("env.a").Return()
		outputs := output.Map{"id": output.Value{String: "abc"}}
		plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req step.DownRequest, _ step.Events) error {
				assert.Equal(t, "a", req.Step)
				assert.Equal(t, "echo", req.Type)
				assert.Equal(t, outputs, req.Outputs)
				return nil
			})

		_, err := r.downStep(t.Context(), envID("a"), nil, map[config.StepID]output.Map{envID("a"): outputs})

		require.NoError(t, err)
		assert.Equal(t, session.Removed, stateOf(r))
	})

	t.Run("a Down error fails the step, keeps its routes and is returned", func(t *testing.T) {
		plugin := newMockstepPlugin(t)
		r := newDownRun(t, plugin, newMockrouteTable(t), true)
		plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).Return(assert.AnError)

		_, err := r.downStep(t.Context(), envID("a"), nil, nil)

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
				_, err := r.upNode(t.Context(), envID("a"), nil)
				require.NoError(t, err)
				require.True(t, p.EgressAllowed("registry.example.com"))

				plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
					func(context.Context, step.DownRequest, step.Events) error {
						assert.True(t, p.EgressAllowed("registry.example.com"))
						return tt.downErr
					})
				_, err = r.downStep(t.Context(), envID("a"), nil, nil)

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
		routes.EXPECT().ClearStep("env.a").Return()
		w := &watcher{}
		r.events = w

		_, err := r.downStep(t.Context(), envID("a"), nil, nil)

		require.NoError(t, err)
		assert.Equal(t, session.Removed, stateOf(r))
		assert.NotContains(t, w.String(), "a                down")
		assert.NotContains(t, w.String(), "a                removed")
	})
}

func TestDownOwnership(t *testing.T) {
	id := config.StepID{Scope: config.ScopeEnv, Name: "a"}
	held := step.Ownership{Key: "k", Identity: []string{"abc"}, State: step.OwnershipStateCreated}
	removing := step.Ownership{Key: "l", State: step.OwnershipStateCreating}

	gone := step.Ownership{Key: "k", State: step.OwnershipStateAbsent}

	for _, tt := range []struct {
		name   string
		report step.Ownership
		err    error
		want   []step.Ownership
	}{
		{name: "a removed step is forgotten", report: removing},
		{name: "a failed Down keeps the entries and what it reported", report: removing, err: assert.AnError, want: []step.Ownership{held, removing}},
		{name: "a failed Down keeps no entry it reported absent", report: gone, err: assert.AnError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, plugin := configuredRun(t, `env: a: uses: "echo:echo"`)
			path := filepath.Join(t.TempDir(), ownershipFileName)
			r.ownership = loadOwnership(t.Context(), path)
			require.NoError(t, r.ownership.Update(id, held))
			plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, req step.DownRequest, ev step.Events) error {
					assert.Equal(t, []step.Ownership{held}, req.Ownership)
					ev.Ownership(tt.report)
					return tt.err
				})

			_, err := r.downStep(t.Context(), envID("a"), nil, map[config.StepID]output.Map{envID("a"): nil})

			require.ErrorIs(t, err, tt.err)
			assert.Equal(t, tt.want, loadOwnership(t.Context(), path).Entries(id))
		})
	}
}

func TestDownOwnershipConflict(t *testing.T) {
	id := config.StepID{Scope: config.ScopeEnv, Name: "a"}
	entry := step.Ownership{Key: "k", State: step.OwnershipStateCreated}
	other := step.Ownership{Key: "l", State: step.OwnershipStateCreated}

	for _, tt := range []struct {
		name string
		err  error
		want []step.Ownership
	}{
		{name: "a conflict does not keep a step from being removed"},
		{name: "a failed Down keeps no entry for the lost key", err: assert.AnError, want: []step.Ownership{other}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, plugin := configuredRun(t, `env: a: uses: "echo:echo"`)
			var events bytes.Buffer
			r.events = &events
			path := filepath.Join(t.TempDir(), ownershipFileName)
			require.NoError(t, loadOwnership(t.Context(), path).Set(id, []step.Ownership{entry, other}))
			r.ownership = loadOwnership(t.Context(), path)
			require.NoError(t, r.ownership.Declare(config.StepID{Scope: config.ScopeSetup, Name: "db"}, []string{"k"}))
			plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, _ step.DownRequest, ev step.Events) error {
					ev.Ownership(entry)
					return tt.err
				})

			_, err := r.downStep(t.Context(), envID("a"), nil, map[config.StepID]output.Map{envID("a"): nil})

			require.ErrorIs(t, err, tt.err)
			assert.Contains(t, events.String(), `warning: env.a: ownership key "k" is already owned by setup.db`)
			assert.Equal(t, tt.want, loadOwnership(t.Context(), path).Entries(id))
		})
	}
}

func TestDownAfterLostConflict(t *testing.T) {
	id := config.StepID{Scope: config.ScopeEnv, Name: "a"}
	db := config.StepID{Scope: config.ScopeSetup, Name: "db"}
	lost := step.Ownership{Key: "k", Identity: []string{"abc"}, State: step.OwnershipStateCreated}
	other := step.Ownership{Key: "l", State: step.OwnershipStateCreated}

	for _, tt := range []struct {
		name string
		// declares is what Prepare of the losing step names.
		declares      []string
		event, result []step.Ownership
		upErr         error
	}{
		{name: "a refused declaration", declares: []string{"k", "l"}},
		{name: "an undeclared report in a successful Up", event: []step.Ownership{lost}, result: []step.Ownership{lost, other}},
		{name: "an undeclared entry in the result only", result: []step.Ownership{lost, other}},
		{name: "an undeclared report in a failed Up", event: []step.Ownership{lost}, upErr: context.Canceled},
	} {
		t.Run(tt.name+" leaves Down no entry for the key", func(t *testing.T) {
			r, plugin := configuredRun(t, `env: a: uses: "echo:echo"`)
			r.caps = map[string]launcher.Info{"echo": {Steps: []launcher.StepInfo{{Name: "echo", Prepare: true, Down: true}}}}
			path := filepath.Join(t.TempDir(), ownershipFileName)
			require.NoError(t, loadOwnership(t.Context(), path).Set(id, []step.Ownership{lost, other}))
			r.ownership = loadOwnership(t.Context(), path)
			require.NoError(t, r.ownership.Declare(db, []string{"k"}))
			require.NoError(t, r.ownership.Update(db, lost))
			plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{OwnershipKeys: tt.declares}, nil)
			if tt.declares == nil {
				plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
					func(_ context.Context, _ step.UpRequest, ev step.Events) (step.Result, error) {
						for _, entry := range tt.event {
							ev.Ownership(entry)
						}
						return step.Result{Ownership: tt.result}, tt.upErr
					})
			}
			plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, req step.DownRequest, _ step.Events) error {
					assert.Equal(t, []step.Ownership{other}, req.Ownership)
					return nil
				})
			_, err := r.upNode(t.Context(), envID("a"), nil)
			require.ErrorIs(t, err, ErrOwnershipConflict)

			_, err = r.downStep(t.Context(), envID("a"), nil, map[config.StepID]output.Map{envID("a"): nil})

			require.NoError(t, err)
			assert.Equal(t, []step.Ownership{lost}, r.ownership.Entries(db), "the declarer keeps its entry")
		})
	}
}

func TestDownOtherScope(t *testing.T) {
	r, _ := configuredRun(t, `env: a: uses: "echo:echo"`)
	complete(r, config.ScopeSetup, map[string]output.Map{"a": nil, "other": nil})
	r.state.Started(config.StepID{Scope: config.ScopeSetup, Name: "started"}, nil)
	require.NoError(t, r.down(t.Context(), config.ScopeEnv))
}

func TestDownMissingDependencyOutputs(t *testing.T) {
	const body = `env: {
		cluster: uses: "echo:echo"
		seed:    {uses: "echo:echo", needs: ["cluster"], with: message: "${needs.cluster.out.context}"}
		plain:   {uses: "echo:echo", needs: ["cluster"], with: message: "plain"}
	}`
	setup := func(t *testing.T, unexported map[config.StepID]error) (*run, *watcher, *[]string) {
		t.Helper()
		r, plugin := configuredRun(t, body)
		r.unexported = unexported
		complete(r, config.ScopeEnv, map[string]output.Map{"cluster": nil, "seed": nil, "plain": nil})
		var downs []string
		var mu sync.Mutex
		plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req step.DownRequest, _ step.Events) error {
				mu.Lock()
				defer mu.Unlock()
				downs = append(downs, req.Step)
				return nil
			}).Maybe()
		w := &watcher{}
		r.events = w
		return r, w, &downs
	}

	t.Run("a dependent reading a missing output fails, and keeps what it needs", func(t *testing.T) {
		r, w, downs := setup(t, map[config.StepID]error{envID("cluster"): uerr.Wrap(assert.AnError, "cluster is unavailable")})

		err := r.down(t.Context(), config.ScopeEnv)

		require.ErrorContains(t, err, "no outputs from cluster: cluster is unavailable")
		assert.Equal(t, []string{"plain"}, *downs)
		assert.Contains(t, w.String(), "teardown failed: engine: seed: no outputs from cluster: cluster is unavailable")
		for _, s := range r.store.Snapshot().Steps {
			if s.Name == "seed" {
				assert.Equal(t, session.Failed, s.State)
			}
		}
	})

	t.Run("a Down failure is reported with the missing outputs", func(t *testing.T) {
		r, plugin := configuredRun(t, `env: {
			cluster: uses: "echo:echo"
			seed: {uses: "echo:echo", needs: ["cluster"], with: message: "${needs.cluster.out.context}"}
			other: uses: "echo:echo"
		}`)
		complete(r, config.ScopeEnv, map[string]output.Map{"cluster": nil, "seed": nil, "other": nil})
		r.unexported = map[config.StepID]error{envID("cluster"): assert.AnError}
		plugin.EXPECT().Down(mock.Anything, mock.MatchedBy(func(req step.DownRequest) bool { return req.Step == "other" }), mock.Anything).
			Return(uerr.Wrap(assert.AnError, "other removal failed")).Once()

		err := r.down(t.Context(), config.ScopeEnv)

		require.ErrorIs(t, err, assert.AnError)
		assert.Contains(t, err.Error(), "no outputs from cluster")
		assert.Contains(t, uerr.Display(err), "other removal failed")
	})

	t.Run("a render error is returned when the dependency was exported", func(t *testing.T) {
		r, _, _ := setup(t, map[config.StepID]error{})

		require.ErrorContains(t, r.down(t.Context(), config.ScopeEnv), "no such key")
	})
}

func TestDownRetainsAttemptInputs(t *testing.T) {
	for _, tt := range []struct {
		name, body, dependency, dependent string
		retryErr                          error
		retry, publishFail                bool
		want                              string
	}{
		{name: "setup dependency", body: `setup: db: uses: "echo:echo"
			env: app: {uses: "echo:echo", needs: ["setup.db"], with: message: "${setup.db.out.host}"}`, dependency: "setup.db", dependent: "app", want: "old"},
		{name: "same scope", body: `env: {db: uses: "echo:echo", app: {uses: "echo:echo", needs: ["db"], with: message: "${needs.db.out.host}"}}`, dependency: "db", dependent: "app", want: "old"},
		{name: "group sibling", body: `env: group: steps: {db: uses: "echo:echo", app: {uses: "echo:echo", needs: ["db"], with: message: "${needs.db.out.host}"}}`, dependency: "group.db", dependent: "group.app", want: "old"},
		{name: "failed retry", body: `env: {db: uses: "echo:echo", app: {uses: "echo:echo", needs: ["db"], with: message: "${needs.db.out.host}"}}`, dependency: "db", dependent: "app", retry: true, retryErr: assert.AnError, want: "new"},
		{name: "interrupted retry", body: `env: {db: uses: "echo:echo", app: {uses: "echo:echo", needs: ["db"], with: message: "${needs.db.out.host}"}}`, dependency: "db", dependent: "app", retry: true, retryErr: context.DeadlineExceeded, want: "new"},
		{name: "successful retry", body: `env: {db: uses: "echo:echo", app: {uses: "echo:echo", needs: ["db"], with: message: "${needs.db.out.host}"}}`, dependency: "db", dependent: "app", retry: true, want: "new"},
		{name: "publication failure", body: `env: {db: uses: "echo:echo", app: {uses: "echo:echo", needs: ["db"], with: message: "${needs.db.out.host}"}}`, dependency: "db", dependent: "app", retry: true, publishFail: true, want: "new"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, plugin := configuredRun(t, tt.body)
			r.caps = lifecycleCaps()
			plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, nil)
			mutate := attemptMutation(tt.retryErr, tt.publishFail)
			plugin.EXPECT().Ensure(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(mutate).Maybe()
			plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(mutate).Maybe()
			downs := make(chan step.DownRequest, 2)
			plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.DownRequest, _ step.Events) error {
				downs <- req
				return nil
			}).Maybe()
			require.NoError(t, r.up(t.Context()))
			require.NoError(t, r.RerunStep(t.Context(), tt.dependency, false))
			if tt.retry {
				err := r.RerunStep(t.Context(), tt.dependent, false)
				switch {
				case tt.publishFail:
					require.ErrorContains(t, err, "local forward for u")
				case tt.retryErr == nil:
					require.NoError(t, err)
				default:
					require.ErrorIs(t, err, tt.retryErr)
				}
			}
			require.NoError(t, r.down(t.Context(), config.ScopeEnv))
			close(downs)
			found := false
			for req := range downs {
				if req.Step == "app" || req.Step == "group.app" {
					found = true
					assert.JSONEq(t, fmt.Sprintf(`{"message":%q}`, tt.want), string(req.Config))
					if tt.retryErr != nil {
						assert.Equal(t, output.Map{"id": {String: "old"}}, req.Outputs, "a failed attempt keeps the outputs of the last success")
					} else {
						assert.Equal(t, output.Map{"id": {String: tt.want}}, req.Outputs)
					}
				}
			}
			require.True(t, found)
		})
	}
}

func attemptMutation(retryErr error, publishFail bool) func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
	var mu sync.Mutex
	dbCalls, appCalls := 0, 0
	return func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
		mu.Lock()
		defer mu.Unlock()
		if req.Step == "db" || req.Step == "group.db" {
			dbCalls++
			value := map[bool]string{true: "new", false: "old"}[dbCalls > 1]
			return step.Result{Outputs: output.Map{"host": {String: value}}}, nil
		}
		appCalls++
		if appCalls > 1 && retryErr != nil {
			return step.Result{Outputs: output.Map{"id": {String: "untrusted"}}}, retryErr
		}
		value := map[bool]string{true: "new", false: "old"}[appCalls > 1]
		result := step.Result{Outputs: output.Map{"id": {String: value}}}
		if appCalls > 1 && publishFail {
			result.ExposedPorts = []step.ExposedPort{{Name: "u", Protocol: step.UDP, Upstream: step.Upstream{Relay: &step.RelayTarget{Relay: "127.0.0.1:1", Target: "svc:80"}}}}
		}
		return result, nil
	}
}

func TestDownAfterTimeoutThenFailed(t *testing.T) {
	r, plugin := configuredRun(t, `env: {db: uses: "echo:echo", app: {uses: "echo:echo", needs: ["db"], with: message: "${needs.db.out.host}"}}`)
	complete(r, config.ScopeEnv, map[string]output.Map{"db": {"host": {String: "old"}}})
	plugin.EXPECT().Up(mock.Anything, mock.MatchedBy(func(req step.UpRequest) bool { return req.Step == "app" }), mock.Anything).
		Return(step.Result{}, context.DeadlineExceeded).Once()
	require.ErrorIs(t, r.RerunStep(t.Context(), "app", false), context.DeadlineExceeded)
	plugin.EXPECT().Up(mock.Anything, mock.MatchedBy(func(req step.UpRequest) bool { return req.Step == "db" }), mock.Anything).
		Return(step.Result{Outputs: output.Map{"host": {String: "new"}}}, nil).Once()
	require.NoError(t, r.RerunStep(t.Context(), "db", false))
	plugin.EXPECT().Up(mock.Anything, mock.MatchedBy(func(req step.UpRequest) bool { return req.Step == "app" }), mock.Anything).
		Return(step.Result{}, assert.AnError).Once()
	require.ErrorIs(t, r.RerunStep(t.Context(), "app", false), assert.AnError)
	downs := make(chan step.DownRequest, 2)
	plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.DownRequest, _ step.Events) error {
		downs <- req
		return nil
	}).Times(2)
	require.NoError(t, r.down(t.Context(), config.ScopeEnv))
	req := <-downs
	require.Equal(t, "app", req.Step)
	assert.JSONEq(t, `{"message":"new"}`, string(req.Config))
}

func TestShutdownRemovesEnvOnly(t *testing.T) {
	r, plugin := configuredRun(t, `setup: db: uses: "echo:echo"
env: {a: {uses: "echo:echo", needs: ["setup.db"], with: message: "${setup.db.out.host}"}, b: {uses: "echo:echo", needs: ["a"]}}`)
	r.caps = lifecycleCaps()
	plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, nil).Times(3)
	plugin.EXPECT().Ensure(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{Outputs: output.Map{"host": {String: "db"}}}, nil).Once()
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, nil).Times(2)
	var log callLog
	plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.DownRequest, _ step.Events) error {
		assert.Equal(t, config.ScopeEnv, req.Env.Scope, "setup is never removed by a run")
		if req.Step == "a" {
			assert.JSONEq(t, `{"message":"db"}`, string(req.Config))
		}
		log.add(req.Step)
		return nil
	}).Times(2)
	require.NoError(t, r.up(t.Context()))
	rt := &cleanupRuntime{}
	r.runtime = rt
	r.cfg.Project = "cleanup"

	require.NoError(t, r.drainAndShutdown(t.Context(), nil, false))

	assert.Equal(t, []string{"b", "a"}, log.all(), "reverse dependency order")
	assert.Equal(t, []string{"env-orphan"}, rt.removed, "the retained setup container is not an orphan")
	assert.False(t, rt.networkRemoved)
}

func TestTeardownOrder(t *testing.T) {
	const body = `setup: {
		a: uses: "echo:echo"
		b: {uses: "echo:echo", needs: ["a"], with: message: "${needs.a.out.k}"}
		c: {uses: "echo:echo", needs: ["b"], with: message: "${needs.b.out.k}"}
		x: uses: "echo:echo"
	}`
	teardownRun := func(t *testing.T, exportErr error) (*run, *callLog) {
		t.Helper()
		r, plugin := configuredRun(t, body)
		r.graph = r.graph.scope(config.ScopeSetup)
		r.caps = map[string]launcher.Info{"echo": {Steps: []launcher.StepInfo{{Name: "echo", Ensure: true, Down: true, Export: true}}}}
		plugin.EXPECT().Export(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.ExportRequest) (step.ExportResult, error) {
			if req.Step == "a" && exportErr != nil {
				return step.ExportResult{}, exportErr
			}
			return step.ExportResult{Out: output.Map{"k": {String: "from-" + req.Step}}}, nil
		})
		var log callLog
		plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.DownRequest, _ step.Events) error {
			assert.Equal(t, config.ScopeSetup, req.Env.Scope)
			if req.Step == "b" {
				assert.JSONEq(t, `{"message":"from-a"}`, string(req.Config))
			}
			log.add(req.Step)
			return nil
		}).Maybe()
		r.recoverSetupInputs(t.Context())
		return r, &log
	}

	t.Run("removes in reverse dependency order", func(t *testing.T) {
		r, log := teardownRun(t, nil)

		require.NoError(t, r.down(t.Context(), config.ScopeSetup))

		calls := log.all()
		assert.ElementsMatch(t, []string{"a", "b", "c", "x"}, calls)
		assert.Less(t, slices.Index(calls, "c"), slices.Index(calls, "b"))
		assert.Less(t, slices.Index(calls, "b"), slices.Index(calls, "a"))
	})

	t.Run("a node whose inputs are missing keeps its prerequisites", func(t *testing.T) {
		r, log := teardownRun(t, assert.AnError)

		require.ErrorContains(t, r.down(t.Context(), config.ScopeSetup), "no outputs from a")

		assert.ElementsMatch(t, []string{"x"}, log.all(), "an independent branch is still removed")
	})
}

func TestTeardownWithoutExport(t *testing.T) {
	for _, tt := range []struct {
		name, message string
		skipped       bool
	}{
		{name: "direct", message: "${needs.a.out.k}", skipped: true},
		{name: "ordering only", message: "plain"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := fmt.Sprintf(`setup: {
				a: uses: "echo:echo"
				b: {uses: "echo:echo", needs: ["a"], with: message: %q}
				x: uses: "echo:echo"
			}`, tt.message)
			r, plugin := configuredRun(t, body)
			r.graph = r.graph.scope(config.ScopeSetup)
			r.caps = map[string]launcher.Info{"echo": {Steps: []launcher.StepInfo{{Name: "echo", Ensure: true, Down: true}}}}
			var log callLog
			plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.DownRequest, _ step.Events) error {
				log.add(req.Step)
				return nil
			}).Maybe()
			w := &watcher{}
			r.events = w
			r.recoverSetupInputs(t.Context())

			err := r.down(t.Context(), config.ScopeSetup)
			if tt.skipped {
				require.ErrorContains(t, err, "no outputs from a")
				assert.Equal(t, []string{"x"}, log.all())
				assert.Contains(t, w.String(), "no outputs from a: setup step \"a\" (echo:echo) does not implement export")
			} else {
				require.NoError(t, err)
				calls := log.all()
				assert.ElementsMatch(t, []string{"a", "b", "x"}, calls)
				assert.Less(t, slices.Index(calls, "b"), slices.Index(calls, "a"))
			}
		})
	}
}

func TestTeardownGroupRecovery(t *testing.T) {
	for _, tt := range []struct {
		name, outputs, message, want string
		skipped                      bool
	}{
		{name: "unrelated member", outputs: `outputs: value: "${needs.a.out.k}"`, message: "${needs.g.out.value}", want: "from-a"},
		{name: "indexed member", outputs: `outputs: value: "${needs['a'].out.k}"`, message: "${needs.g.out.value}", want: "from-a"},
		{name: "constant", outputs: `outputs: value: "constant"`, message: "${needs.g.out.value}", want: "constant"},
		{name: "empty", message: "plain", want: "plain"},
		{name: "referenced member", outputs: `outputs: value: "${needs.b.out.k}"`, message: "${needs.g.out.value}", skipped: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := fmt.Sprintf(`setup: {
				g: {steps: {a: uses: "echo:echo", b: uses: "echo:echo"}, %s}
				consumer: {uses: "echo:echo", needs: ["g"], with: message: %q}
				x: uses: "echo:echo"
			}`, tt.outputs, tt.message)
			r, plugin := configuredRun(t, body)
			r.graph = r.graph.scope(config.ScopeSetup)
			r.caps = map[string]launcher.Info{"echo": {Steps: []launcher.StepInfo{{Name: "echo", Ensure: true, Down: true, Export: true}}}}
			plugin.EXPECT().Export(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.ExportRequest) (step.ExportResult, error) {
				if req.Step == "g.b" {
					return step.ExportResult{}, assert.AnError
				}
				return step.ExportResult{Out: output.Map{"k": {String: "from-a"}}}, nil
			})
			var log callLog
			downs := make(chan step.DownRequest, 4)
			plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.DownRequest, _ step.Events) error {
				log.add(req.Step)
				downs <- req
				return nil
			}).Maybe()
			r.recoverSetupInputs(t.Context())

			err := r.down(t.Context(), config.ScopeSetup)
			if tt.skipped {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "consumer")
				assert.Equal(t, []string{"x"}, log.all())
				return
			}
			require.NoError(t, err)
			calls := log.all()
			assert.ElementsMatch(t, []string{"consumer", "g.a", "g.b", "x"}, calls)
			assert.Less(t, slices.Index(calls, "consumer"), slices.Index(calls, "g.a"))
			assert.Less(t, slices.Index(calls, "consumer"), slices.Index(calls, "g.b"))
			close(downs)
			for req := range downs {
				if req.Step == "consumer" {
					assert.JSONEq(t, fmt.Sprintf(`{"message":%q}`, tt.want), string(req.Config))
				}
			}
		})
	}
}

func TestShutdownReleasesSetupIntercepts(t *testing.T) {
	r, _ := configuredRun(t, `setup: x: uses: "echo:echo"`)
	rl := newMocktrafficRelay(t)
	r.relay = rl
	r.mode = RunSetup
	setup := config.StepID{Scope: config.ScopeSetup, Name: "x"}
	r.state.SetIntercepting(setup, true)
	rl.EXPECT().SetIntercepts(mock.Anything, "setup.x", []relay.Intercept(nil)).Return(nil).Once()

	require.NoError(t, r.drainAndShutdown(t.Context(), nil, true))

	assert.False(t, r.state.Intercepting(setup), "the intercept points at this session's proxy")
}
