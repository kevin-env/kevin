package kubeconfig

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMissing(t *testing.T) {
	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "kubeconfig"), 0o750))
	present := filepath.Join(ws, "kubeconfig", "present")
	require.NoError(t, os.WriteFile(present, nil, 0o600))

	tests := map[string]struct {
		workspace string
		path      string
		want      bool
	}{
		"a missing file under the workspace":    {ws, filepath.Join(ws, "kubeconfig", "gone"), true},
		"a file that exists":                    {ws, present, false},
		"a missing file the user named":         {ws, "/elsewhere/kubeconfig", false},
		"an empty path":                         {ws, "", false},
		"no workspace":                          {"", "/kc", false},
		"a path that only shares the directory": {ws, filepath.Join(ws, "kubeconfig-other", "x"), false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, Missing(tt.workspace, tt.path))
		})
	}
}
