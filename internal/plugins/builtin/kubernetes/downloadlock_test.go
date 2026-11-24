package kubernetes

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLockDownload(t *testing.T) {
	t.Run("a second holder waits for the first to let go", func(t *testing.T) {
		cache := t.TempDir()
		unlock, err := lockDownload(t.Context(), cache, func() {})
		require.NoError(t, err)

		got := make(chan error, 1)
		waited := make(chan struct{}, 1)
		go func() {
			second, lockErr := lockDownload(t.Context(), cache, func() { waited <- struct{}{} })
			if lockErr == nil {
				second()
			}
			got <- lockErr
		}()

		select {
		case <-waited:
		case <-time.After(5 * time.Second):
			t.Fatal("the second holder never reported that it waits")
		}
		select {
		case lockErr := <-got:
			t.Fatalf("the second holder got the lock while the first held it: %v", lockErr)
		case <-time.After(300 * time.Millisecond):
		}

		unlock()
		select {
		case lockErr := <-got:
			require.NoError(t, lockErr)
		case <-time.After(5 * time.Second):
			t.Fatal("the second holder never got the lock")
		}
	})

	t.Run("a cancelled wait gives up", func(t *testing.T) {
		cache := t.TempDir()
		unlock, err := lockDownload(t.Context(), cache, func() {})
		require.NoError(t, err)
		defer unlock()

		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()

		_, err = lockDownload(ctx, cache, func() {})
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("a lock that was let go can be taken again, and the file stays", func(t *testing.T) {
		cache := t.TempDir()
		for range 2 {
			unlock, err := lockDownload(t.Context(), cache, func() {})
			require.NoError(t, err)
			unlock()
		}
		assert.FileExists(t, filepath.Join(cache, downloadLockName))
	})

	t.Run("an absent cache directory is made", func(t *testing.T) {
		cache := filepath.Join(t.TempDir(), "new", "cache")
		unlock, err := lockDownload(t.Context(), cache, func() {})
		require.NoError(t, err)
		unlock()
		_, statErr := os.Stat(cache)
		require.NoError(t, statErr)
	})
}
