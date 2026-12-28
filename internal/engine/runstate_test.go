package engine

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/step"
)

func TestRunStateTryLock(t *testing.T) {
	t.Run("a held lock refuses a second caller", func(t *testing.T) {
		var s runState
		unlock, ok := s.TryLock(config.StepID{Name: "a"})
		require.True(t, ok)

		_, again := s.TryLock(config.StepID{Name: "a"})
		assert.False(t, again)

		unlock()
		unlock, ok = s.TryLock(config.StepID{Name: "a"})
		assert.True(t, ok)
		unlock()
	})

	t.Run("locks are per step", func(t *testing.T) {
		var s runState
		unlockA, ok := s.TryLock(config.StepID{Name: "a"})
		require.True(t, ok)
		defer unlockA()

		unlockB, ok := s.TryLock(config.StepID{Name: "b"})
		assert.True(t, ok)
		unlockB()
	})
}

func TestRunStateComplete(t *testing.T) {
	t.Run("a snapshot is a copy", func(t *testing.T) {
		var s runState
		s.Complete(envID("a"), output.Map{"k": {String: "v"}})

		snap := s.Current()
		snap[envID("b")] = nil

		assert.Equal(t, map[config.StepID]output.Map{envID("a"): {"k": {String: "v"}}}, s.Current())
	})

	t.Run("invalidation keeps the evidence", func(t *testing.T) {
		var s runState
		s.Complete(envID("a"), output.Map{"k": {String: "v"}})
		s.Complete(envID("b"), nil)

		s.Invalidate(envID("a"))

		assert.Equal(t, map[config.StepID]output.Map{envID("b"): nil}, s.Current())
		assert.Equal(t, map[config.StepID]output.Map{envID("a"): {"k": {String: "v"}}, envID("b"): nil}, s.Evidence())
	})
}

func TestRunStateFaults(t *testing.T) {
	t.Run("SetFaults replaces a prior entry, not accumulates", func(t *testing.T) {
		var s runState
		s.SetFaults(config.StepID{Name: "fault"}, []string{"fault"})
		s.SetFaults(config.StepID{Name: "fault"}, []string{"fault-v2"})

		assert.Equal(t, []string{"fault-v2"}, s.TakeFaults(config.StepID{Name: "fault"}))
	})

	t.Run("SetFaults with no ids clears the entry", func(t *testing.T) {
		var s runState
		s.SetFaults(config.StepID{Name: "fault"}, []string{"fault"})
		s.SetFaults(config.StepID{Name: "fault"}, nil)

		assert.Empty(t, s.TakeFaults(config.StepID{Name: "fault"}))
	})

	t.Run("TakeFaults forgets what it returns", func(t *testing.T) {
		var s runState
		s.SetFaults(config.StepID{Name: "fault"}, []string{"f1"})

		s.TakeFaults(config.StepID{Name: "fault"})

		assert.Empty(t, s.TakeFaults(config.StepID{Name: "fault"}))
	})
}

func TestRunStateContainers(t *testing.T) {
	t.Run("SetContainers replaces, and an empty set forgets", func(t *testing.T) {
		var s runState
		s.SetContainers(config.StepID{Name: "a"}, []step.Container{{ID: "1"}})
		s.SetContainers(config.StepID{Name: "a"}, []step.Container{{ID: "2"}})
		require.Len(t, s.Containers(config.StepID{Name: "a"}), 1)
		assert.Equal(t, "2", s.Containers(config.StepID{Name: "a"})[0].ID)

		s.SetContainers(config.StepID{Name: "a"}, nil)

		assert.Nil(t, s.Containers(config.StepID{Name: "a"}))
	})
}

func TestRunStateSystem(t *testing.T) {
	var s runState
	s.SetSystem(envID("a"), output.Map{"expose_db": {String: "x"}})

	got, ok := s.System(envID("a"))
	assert.True(t, ok)
	assert.Equal(t, output.Map{"expose_db": {String: "x"}}, got)
	_, ok = s.System(config.StepID{Scope: config.ScopeSetup, Name: "a"})
	assert.False(t, ok)
}

func TestRunStateStarted(t *testing.T) {
	t.Run("a started step is a cleanup target without outputs", func(t *testing.T) {
		var s runState
		s.Started(envID("a"), []byte(`{"k":"v"}`))

		assert.Equal(t, map[config.StepID]output.Map{envID("a"): nil}, s.Evidence())
		with, ok := s.CleanupConfig(envID("a"))
		require.True(t, ok)
		assert.JSONEq(t, `{"k":"v"}`, string(with))
		assert.Empty(t, s.Current())
	})

	t.Run("a restart keeps the outputs of an earlier success", func(t *testing.T) {
		var s runState
		s.Complete(envID("a"), output.Map{"k": {String: "v"}})
		s.Started(envID("a"), nil)
		s.Invalidate(envID("a"))

		assert.Equal(t, output.Map{"k": {String: "v"}}, s.Evidence()[envID("a")])
	})

	t.Run("a restart replaces the inputs and keeps the outputs", func(t *testing.T) {
		var s runState
		s.Started(envID("a"), []byte(`{"n":1}`))
		s.Complete(envID("a"), output.Map{"k": {String: "v"}})
		s.Started(envID("a"), []byte(`{"n":2}`))

		with, _ := s.CleanupConfig(envID("a"))
		assert.JSONEq(t, `{"n":2}`, string(with))
		assert.Equal(t, output.Map{"k": {String: "v"}}, s.Evidence()[envID("a")])
	})
}

func TestRunStateSetSystem(t *testing.T) {
	var s runState
	s.SetSystem(envID("a"), output.Map{"expose_web": {String: "x"}})
	s.SetSystem(envID("a"), output.Map{})

	_, ok := s.System(envID("a"))
	assert.False(t, ok, "empty values replace the earlier ones")
}

func TestRunStateScopedLifecycle(t *testing.T) {
	var s runState
	setup := config.StepID{Scope: config.ScopeSetup, Name: "group.member"}
	env := config.StepID{Scope: config.ScopeEnv, Name: setup.Name}
	s.Complete(setup, nil)
	s.Complete(env, output.Map{"id": {String: "env"}})
	assert.Equal(t, map[config.StepID]output.Map{setup: nil, env: {"id": {String: "env"}}}, s.Current())
}

func TestRunStateForwards(t *testing.T) {
	t.Run("TakeForwards removes only that step", func(t *testing.T) {
		var s runState
		web, db := &fakeForward{}, &fakeForward{}
		s.AddForward(config.StepID{Name: "web"}, web)
		s.AddForward(config.StepID{Name: "db"}, db)

		assert.Equal(t, []forward{web}, s.TakeForwards(config.StepID{Name: "web"}))
		assert.Empty(t, s.TakeForwards(config.StepID{Name: "web"}))
		assert.Equal(t, map[config.StepID][]forward{{Name: "db"}: {db}}, s.TakeAllForwards())
		assert.Empty(t, s.TakeAllForwards())
	})
}

func TestRunStateScopedRuntime(t *testing.T) {
	var s runState
	setup := config.StepID{Scope: config.ScopeSetup, Name: "same"}
	env := config.StepID{Scope: config.ScopeEnv, Name: "same"}
	unlock, ok := s.TryLock(setup)
	require.True(t, ok)
	defer unlock()
	other, ok := s.TryLock(env)
	require.True(t, ok)
	defer other()
	s.SetContainers(setup, []step.Container{{ID: "setup"}})
	s.SetContainers(env, []step.Container{{ID: "env"}})
	s.SetFaults(setup, []string{"setup"})
	s.SetFaults(env, []string{"env"})
	s.SetIntercepting(setup, true)
	s.SetIntercepting(env, true)
	a, b := &fakeForward{}, &fakeForward{}
	s.AddForward(setup, a)
	s.AddForward(env, b)
	s.SetContainers(setup, nil)
	assert.Equal(t, "env", s.Containers(env)[0].ID)
	assert.Equal(t, []string{"setup"}, s.TakeFaults(setup))
	assert.Equal(t, []string{"env"}, s.TakeFaults(env))
	s.SetIntercepting(setup, false)
	assert.True(t, s.Intercepting(env))
	assert.Equal(t, []forward{a}, s.TakeForwards(setup))
	assert.Equal(t, []forward{b}, s.TakeForwards(env))
}

// complete records each of results as the result of the node of scope it
// names.
func complete(r *run, scope config.Scope, results map[string]output.Map) {
	for name, out := range results {
		r.state.Complete(config.StepID{Scope: scope, Name: name}, out)
	}
}
