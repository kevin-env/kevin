// Package kubeconfig tells the builtin steps whether a kubeconfig is one that
// kevin wrote for a cluster of its own.
package kubeconfig

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// IsCluster reports whether path is a kubeconfig that kevin writes for a
// cluster under workspace. A path anywhere else is the user's own, so a typo
// or an unreachable cluster there is an error, not a removed cluster.
func IsCluster(workspace, path string) bool {
	if workspace == "" || path == "" {
		return false
	}
	dir := filepath.Join(workspace, "kubeconfig") + string(filepath.Separator)
	return strings.HasPrefix(filepath.Clean(path), dir)
}

// Missing reports whether path is a cluster kubeconfig of kevin's, and the
// file does not exist.
func Missing(workspace, path string) bool {
	if !IsCluster(workspace, path) {
		return false
	}
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}
