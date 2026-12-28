//go:build integration

package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/statedir"
)

// TestRunStepGroups covers a step group end to end: a member picks up its
// group's implicit needs without redeclaring them, the group's own outputs
// block computes from its members, and a step outside the group reads
// those outputs the same way it would read a plain step's.
//
// Tier: integration.
func TestRunStepGroups(t *testing.T) {
	t.Run("a setup-scope group's outputs cross into env via setup.<group>", func(t *testing.T) {
		dir := protocolProject(t, `
setup: cluster: {
	steps: primary: {uses: "echo:echo", with: {outputs: greeting: "from-ensure", export: greeting: "from-export"}}
	outputs: greeting: "${needs.primary.out.greeting}"
}
env: app: {uses: "echo:echo", needs: ["setup.cluster"], with: message: "${setup.cluster.out.greeting}"}
`)
		w, err := runProtocolUntil(t, dir, fmt.Sprintf("%-16s %s", "app", "ready"))
		require.NoError(t, err)
		assert.Contains(t, w.String(), fmt.Sprintf("%-16s %s", "app", "ready"))

		logs, err := os.ReadFile(filepath.Join(dir, statedir.WorkspaceDir, statedir.LogsFile))
		require.NoError(t, err)
		assert.Contains(t, string(logs), "from-ensure",
			"a setup-scope group's computed outputs must reach an env step across scopes")
		assert.NotContains(t, string(logs), "from-export")
	})

	t.Run("a failed setup member blocks the group and its env dependent", func(t *testing.T) {
		dir := protocolProject(t, `
setup: cluster: {
	steps: primary: {uses: "echo:echo", with: fail: true}
	outputs: greeting: "${needs.primary.out.greeting}"
}
env: app: {uses: "echo:echo", needs: ["setup.cluster"], with: message: "${setup.cluster.out.greeting}"}
`)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		w := &watcher{}
		err := runProtocol(t, ctx, Options{Dir: dir, Mode: RunEnvironment, Events: w, NoWait: true})
		require.NoError(t, ctx.Err())
		require.Error(t, err)
		assert.Contains(t, w.String(), "cluster.primary  failed:")
		assert.NotContains(t, w.String(), "app              up")
	})
}
