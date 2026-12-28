package engine

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/run/session"
)

func TestGroupConcurrentAttempts(t *testing.T) {
	r := newUpRun(t, newMockstepPlugin(t), newMockrouteTable(t), newMocktrafficRelay(t))
	r.graph = envGraph(map[string]config.Step{
		"db.primary": {Uses: config.StepRef{Plugin: "echo", Step: "echo"}},
		"consumer":   {Uses: config.StepRef{Plugin: "echo", Step: "echo"}, Needs: []config.Need{{Step: "db"}}},
	}, map[string]config.Group{"db": {Members: []string{"primary"}}})
	member, group, consumer := envID("db.primary"), envID("db"), envID("consumer")
	r.state.Complete(member, output.Map{})
	deps := map[config.StepID]output.Map{member: {}}
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	var startOnce sync.Once
	r.store.OnChange(func(event session.Event) {
		if s, ok := event.(session.Step); ok && s.ID() == group && s.State == session.Running {
			startOnce.Do(func() { close(started) })
			<-release
		}
	})
	done := make(chan error, 1)
	go func() { _, err := r.upNode(t.Context(), group, deps); done <- err }()
	<-started
	r.state.Complete(consumer, output.Map{"v": {String: "kept"}})
	_, err := r.upNode(t.Context(), group, deps)
	require.ErrorIs(t, err, session.ErrStepBusy)
	assert.Contains(t, r.state.Current(), consumer)
	once.Do(func() { close(release) })
	require.NoError(t, <-done)
}

func TestEvalGroupOutputs(t *testing.T) {
	members := map[string]output.Map{
		"primary": {
			"dsn":  output.Value{String: "postgres://secret", Sensitive: true},
			"port": output.Value{String: "5432"},
		},
	}
	got, err := evalGroupOutputs("db", config.Group{Outputs: map[string]string{
		"dsn":  "${needs.primary.out.dsn}",
		"port": "${needs.primary.out.port}",
		"mode": "readwrite",
	}}, members)
	require.NoError(t, err)

	assert.Equal(t, output.Value{String: "postgres://secret", Sensitive: true}, got["dsn"], "a re-exported sensitive output stays sensitive")
	assert.Equal(t, output.Value{String: "5432"}, got["port"])
	assert.Equal(t, output.Value{String: "readwrite"}, got["mode"])
}

// TestRegisterScopeStepsHidesGroupNeedsFromMembers proves the console drops
// only a member's group-shared needs (config/group.go's unionNeeds already
// put them on every member, so the group's own row already draws that
// edge) - a need unique to that member, such as a sibling reference or its
// own cross-scope need, still reaches the console.
func TestRegisterScopeStepsHidesGroupNeedsFromMembers(t *testing.T) {
	r := &run{
		graph: envGraph(map[string]config.Step{
			"net":        {Uses: config.StepRef{Plugin: "echo", Step: "echo"}},
			"db.primary": {Uses: config.StepRef{Plugin: "echo", Step: "echo"}, Needs: []config.Need{{Step: "net"}}},
			"db.replica": {Uses: config.StepRef{Plugin: "echo", Step: "echo"}, Needs: []config.Need{{Step: "net"}, {Step: "primary"}, {Setup: true, Step: "cluster"}}},
		}, map[string]config.Group{
			"db": {Needs: []config.Need{{Step: "net"}}, Members: []string{"primary", "replica"}},
		}),
	}

	store := session.NewStore()
	require.NoError(t, r.registerSteps(store))

	byName := make(map[string]session.Step)
	for _, s := range store.Snapshot().Steps {
		byName[s.Name] = s
	}

	assert.Equal(t, []config.Need{{Step: "net"}}, byName["db"].Needs, "the group's own row still draws the shared needs edge")
	assert.Empty(t, byName["db.primary"].Needs, "a member must not redraw its group's shared needs")
	assert.Equal(t, []config.Need{{Step: "db.primary"}, {Setup: true, Step: "cluster"}}, byName["db.replica"].Needs,
		"a sibling reference (as its qualified step name) and a need unique to this member survive - only the group-shared one is dropped")
}
