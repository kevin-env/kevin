package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteFileAtomic(t *testing.T) {
	t.Run("creates a missing file as 0644", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "kevin.cue")
		require.NoError(t, writeFileAtomic(path, []byte("x")))

		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
	})

	t.Run("fails when the path cannot be examined", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, nil, 0o600))
		require.Error(t, writeFileAtomic(filepath.Join(file, "kevin.cue"), []byte("x")))
	})
}
