package engine

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/dag"
)

func graphConfig(t *testing.T, body string) *config.Config {
	t.Helper()
	r, _ := configuredRun(t, body)
	return r.cfg
}

func ids(scope config.Scope, names ...string) []config.StepID {
	out := make([]config.StepID, len(names))
	for i, n := range names {
		out[i] = config.StepID{Scope: scope, Name: n}
	}
	return out
}

func TestExecutionGraph(t *testing.T) {
	setup := func(n string) config.StepID { return config.StepID{Scope: config.ScopeSetup, Name: n} }
	env := func(n string) config.StepID { return config.StepID{Scope: config.ScopeEnv, Name: n} }

	t.Run("equal names in both scopes stay distinct", func(t *testing.T) {
		g, err := newExecutionGraph(graphConfig(t, `
setup: db: uses: "echo:echo"
env: {
	db: {uses: "echo:echo", needs: ["setup.db"]}
	app: {uses: "echo:echo", needs: ["db"]}
}`))
		require.NoError(t, err)
		assert.Equal(t, []config.StepID{setup("db")}, g.needs[env("db")])
		assert.Equal(t, []config.StepID{env("db")}, g.needs[env("app")])
		assert.Equal(t, []config.StepID{setup("db"), env("db"), env("app")}, g.dag().TopoSort())
	})

	t.Run("an env node needs only the setup node it names", func(t *testing.T) {
		g, err := newExecutionGraph(graphConfig(t, `
setup: {
	slow: uses: "echo:echo"
	fast: uses: "echo:echo"
}
env: web: {uses: "echo:echo", needs: ["setup.fast"]}
env: free: uses: "echo:echo"`))
		require.NoError(t, err)
		assert.Equal(t, []config.StepID{setup("fast")}, g.needs[env("web")])
		assert.Empty(t, g.needs[env("free")])
		assert.Equal(t, []config.StepID{setup("fast"), setup("slow")}, g.scope(config.ScopeSetup).dag().TopoSort())
		assert.Equal(t, []config.StepID{env("free"), env("web")}, g.scope(config.ScopeEnv).dag().TopoSort(), "the env subgraph drops edges leaving the scope")
	})

	t.Run("a group node completes after its members in either scope", func(t *testing.T) {
		g, err := newExecutionGraph(graphConfig(t, `
setup: infra: steps: {
	a: uses: "echo:echo"
	b: {uses: "echo:echo", needs: ["a"]}
}
env: {
	infra: steps: x: {uses: "echo:echo", needs: ["setup.infra"]}
	app: {uses: "echo:echo", needs: ["infra"]}
}`))
		require.NoError(t, err)
		assert.Equal(t, ids(config.ScopeSetup, "infra.a", "infra.b"), g.needs[setup("infra")])
		assert.Equal(t, []config.StepID{setup("infra")}, g.needs[env("infra.x")])
		assert.Equal(t, []config.StepID{env("infra")}, g.needs[env("app")])
		assert.NotNil(t, g.nodes[setup("infra")].group)
		assert.NotNil(t, g.nodes[env("infra.x")].step)
	})

	t.Run("rejects a setup step needing env", func(t *testing.T) {
		cfg := &config.Config{
			Setup: map[string]config.Step{"a": {Needs: []config.Need{config.ParseNeed("setup.b")}}},
			Env:   map[string]config.Step{"b": {}},
		}
		_, err := newExecutionGraph(cfg)
		require.ErrorIs(t, err, config.ErrCrossScopeNeed)
	})

	t.Run("rejects a missing dependency", func(t *testing.T) {
		cfg := &config.Config{Env: map[string]config.Step{"a": {Needs: []config.Need{config.ParseNeed("nope")}}}}
		_, err := newExecutionGraph(cfg)
		require.ErrorIs(t, err, config.ErrUnknownStep)
		assert.Contains(t, err.Error(), "env.a")
	})

	t.Run("rejects a cycle", func(t *testing.T) {
		cfg := &config.Config{Env: map[string]config.Step{
			"a": {Needs: []config.Need{config.ParseNeed("b")}},
			"b": {Needs: []config.Need{config.ParseNeed("a")}},
		}}
		_, err := newExecutionGraph(cfg)
		require.ErrorIs(t, err, dag.ErrCycle)
		assert.Contains(t, err.Error(), "env.a")
	})

	t.Run("one budget covers both scopes and passes scoped results", func(t *testing.T) {
		g, err := newExecutionGraph(graphConfig(t, `
setup: same: uses: "echo:echo"
env: {
 same: uses: "echo:echo"
 after: {uses: "echo:echo", needs: ["same", "setup.same"]}
}`))
		require.NoError(t, err)
		synctest.Test(t, func(t *testing.T) {
			started := make(chan config.StepID, 3)
			release := make(chan struct{}, 3)
			done := make(chan error, 1)
			go func() {
				_, walkErr := dag.Walk(t.Context(), g.dag(), func(_ context.Context, id config.StepID, deps map[config.StepID]string) (string, error) {
					if id == env("after") {
						assert.Equal(t, map[config.StepID]string{setup("same"): "setup.same", env("same"): "env.same"}, deps)
					}
					started <- id
					<-release
					return id.String(), nil
				}, 1)
				done <- walkErr
			}()
			first := <-started
			synctest.Wait()
			assert.Empty(t, started)
			release <- struct{}{}
			second := <-started
			assert.NotEqual(t, first.Scope, second.Scope)
			synctest.Wait()
			assert.Empty(t, started)
			release <- struct{}{}
			assert.Equal(t, env("after"), <-started)
			release <- struct{}{}
			require.NoError(t, <-done)
		})
	})

	t.Run("an unrelated failure blocks only dependents across scopes", func(t *testing.T) {
		g, err := newExecutionGraph(graphConfig(t, `
setup: {
	bad: uses: "echo:echo"
	good: uses: "echo:echo"
}
env: {
	onbad: {uses: "echo:echo", needs: ["setup.bad"]}
	ongood: {uses: "echo:echo", needs: ["setup.good"]}
}`))
		require.NoError(t, err)
		var mu sync.Mutex
		ran := map[config.StepID]bool{}
		_, err = dag.Walk(t.Context(), g.dag(), func(_ context.Context, id config.StepID, _ map[config.StepID]struct{}) (struct{}, error) {
			mu.Lock()
			ran[id] = true
			mu.Unlock()
			if id == setup("bad") {
				return struct{}{}, assert.AnError
			}
			return struct{}{}, nil
		}, 1)
		require.ErrorIs(t, err, assert.AnError)
		assert.True(t, ran[env("ongood")], "an env node on the healthy branch runs without waiting for the rest")
		assert.False(t, ran[env("onbad")])
	})
}

// envGraph builds the execution graph of hand-written env steps and groups,
// for a run a test builds without loading an environment file. A "setup."
// need names no node here, so it adds no edge.
func envGraph(steps map[string]config.Step, groups map[string]config.Group) *executionGraph {
	g := &executionGraph{nodes: make(map[config.StepID]graphNode), needs: make(map[config.StepID][]config.StepID)}
	for name, s := range steps {
		id := envID(name)
		g.nodes[id] = graphNode{step: &s}
		g.needs[id] = nil
		for _, need := range s.Needs {
			if dep, ok := config.ResolveNeed(name, need, steps, groups); ok {
				g.needs[id] = append(g.needs[id], envID(dep))
			}
		}
	}
	for name, grp := range groups {
		id := envID(name)
		g.nodes[id] = graphNode{group: &grp}
		for _, member := range grp.Members {
			g.needs[id] = append(g.needs[id], envID(config.MemberName(name, member)))
		}
	}
	return g
}
