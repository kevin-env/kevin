// Package gittest holds helpers for tests that run the git binary.
package gittest

import "os"

// repoVars are the variables that point git at a specific repository.
var repoVars = []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_COMMON_DIR"}

// Isolate unsets the variables that select a repository and points git
// away from the user's and the system's config, so every git child of the
// test process acts on its own working directory with default settings
// (a global commit.gpgsign or hook path cannot reach a fixture repository).
// Call it from TestMain.
func Isolate() {
	for _, name := range repoVars {
		_ = os.Unsetenv(name)
	}
	_ = os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	_ = os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}
