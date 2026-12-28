package engine

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/step"
)

func TestCallTool(t *testing.T) {
	newRun := func() *run {
		steps := map[string]config.Step{
			"a": {Uses: config.StepRef{Plugin: "echo", Step: "echo"}},
			"w": {Uses: config.StepRef{Plugin: "builtin", Step: "wait"}},
		}
		return &run{
			cfg:        &config.Config{Env: steps},
			graph:      envGraph(steps, nil),
			toolRoutes: map[string]toolRoute{"echo_echo_echo": {plugin: "echo", step: "echo", tool: "echo"}},
		}
	}

	t.Run("an unknown tool", func(t *testing.T) {
		_, err := newRun().CallTool(t.Context(), "a", "nope_nope_nope", nil)

		require.ErrorContains(t, err, `no such tool "nope_nope_nope"`)
	})

	t.Run("an unknown step", func(t *testing.T) {
		_, err := newRun().CallTool(t.Context(), "missing", "echo_echo_echo", nil)

		require.ErrorContains(t, err, `no step named "missing"`)
	})

	t.Run("a step of another type than the tool's owner", func(t *testing.T) {
		_, err := newRun().CallTool(t.Context(), "w", "echo_echo_echo", nil)

		require.ErrorContains(t, err, `step "w" is a builtin:wait step, not a echo:echo step`)
	})
}

func TestCallToolAcrossScopes(t *testing.T) {
	r, plugin := configuredRun(t, `setup: {dep: uses: "echo:echo", web: {uses: "echo:echo", needs: ["dep"], with: message: "setup=${needs.dep.out.v}"}}
env: {dep: uses: "echo:echo", web: {uses: "echo:echo", needs: ["dep", "setup.dep"], with: message: "env=${needs.dep.out.v},setup=${setup.dep.out.v}"}}`)
	r.toolRoutes = map[string]toolRoute{"echo_echo_echo": {plugin: "echo", step: "echo", tool: "echo"}}
	complete(r, config.ScopeSetup, map[string]output.Map{"dep": {"v": {String: "setup-value"}}})
	complete(r, config.ScopeEnv, map[string]output.Map{"dep": {"v": {String: "env-value"}}})
	var calls []step.ToolCall
	plugin.EXPECT().CallTool(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.ToolCall) (step.ToolResult, error) {
		calls = append(calls, req)
		return step.ToolResult{Content: []byte(`{"ok":true}`)}, nil
	}).Twice()

	_, err := r.CallTool(t.Context(), "web", "echo_echo_echo", nil)
	require.ErrorIs(t, err, config.ErrAmbiguousSelector)
	for _, selector := range []string{"setup.web", "env.web"} {
		got, callErr := r.CallTool(t.Context(), selector, "echo_echo_echo", []byte(`{"query":"x"}`))
		require.NoError(t, callErr)
		assert.Equal(t, map[string]any{"ok": true}, got.Content)
	}
	require.Len(t, calls, 2)
	for _, req := range calls {
		assert.Equal(t, "web", req.Step)
		assert.Equal(t, "echo", req.Type)
		assert.Equal(t, "echo", req.Tool)
		assert.JSONEq(t, `{"query":"x"}`, string(req.Arguments))
	}
	assert.Equal(t, config.ScopeSetup, calls[0].Env.Scope)
	assert.JSONEq(t, `{"message":"setup=setup-value"}`, string(calls[0].Config))
	assert.Equal(t, map[string]output.Map{"dep": {"v": {String: "setup-value"}}}, calls[0].Deps)
	assert.Equal(t, config.ScopeEnv, calls[1].Env.Scope)
	assert.JSONEq(t, `{"message":"env=env-value,setup=setup-value"}`, string(calls[1].Config))
	assert.Equal(t, map[string]output.Map{"dep": {"v": {String: "env-value"}}, "setup.dep": {"v": {String: "setup-value"}}}, calls[1].Deps)
}
