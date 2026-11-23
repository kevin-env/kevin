package engine

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/output"
)

func TestDepsWithSetup(t *testing.T) {
	deps := map[string]output.Map{
		"cluster": {"name": {String: "env"}},
	}
	setupDeps := map[string]output.Map{
		"cluster": {"password": {String: "secret", Sensitive: true}},
	}

	got := depsWithSetup(deps, setupDeps)
	require.Equal(t, map[string]output.Map{
		"cluster":       {"name": {String: "env"}},
		"setup.cluster": {"password": {String: "secret", Sensitive: true}},
	}, got)
}
