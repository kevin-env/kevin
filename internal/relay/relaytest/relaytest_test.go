package relaytest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/plugin"
)

func TestTagFor(t *testing.T) {
	tests := []struct {
		name   string
		engine plugin.Engine
		want   string
	}{
		{name: "docker keeps the unqualified tag", engine: plugin.EngineDocker, want: "kevin-relay:dev"},
		{name: "podman names the localhost image it builds", engine: plugin.EnginePodman, want: "localhost/kevin-relay:dev"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, TagFor(tt.engine))
		})
	}
}

func TestBuild(t *testing.T) {
	t.Run("rejects an engine it cannot build with", func(t *testing.T) {
		tag, err := Build(plugin.Engine(99))
		require.ErrorIs(t, err, ErrUnsupportedEngine)
		assert.Empty(t, tag)
	})
}
