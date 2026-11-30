package cmd_test

import (
	"os"
	"regexp"
	"testing"

	digest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/cmd"
	"github.com/kevin-env/kevin/internal/plugins/pkg"
	"github.com/kevin-env/kevin/internal/plugins/source/ocisrc"
)

func TestPluginManifest(t *testing.T) {
	t.Run("creates an index from independent pushes", func(t *testing.T) {
		ref := pushRegistry(t) + "/acme/plugin:v1"
		host := platformPackage(t, pkg.HostPlatform().String())
		otherPlatform := "darwin/arm64"
		if pkg.HostPlatform().String() == otherPlatform {
			otherPlatform = "linux/amd64"
		}
		other := platformPackage(t, otherPlatform)
		for _, p := range []struct{ path, ref string }{{host, ref + "-host"}, {other, ref + "-other"}} {
			var runErr error
			captureStdout(t, func() { runErr = cmd.Run(t.Context(), []string{"plugin", "push", p.path, p.ref}) })
			require.NoError(t, runErr)
		}
		var runErr error
		out := captureStdout(t, func() {
			runErr = cmd.Run(t.Context(), []string{"plugin", "manifest", "create", ref, ref + "-host", ref + "-other"})
		})
		require.NoError(t, runErr)
		assert.Regexp(t, "^"+regexp.QuoteMeta(ref)+`@sha256:[0-9a-f]{64} \(index\)\n$`, out)

		entry, err := ocisrc.Fetch(t.Context(), ref)
		require.NoError(t, err)
		data, err := os.ReadFile(host)
		require.NoError(t, err)
		assert.Equal(t, digest.FromBytes(data).String(), entry.Digest)
	})

	t.Run("reports invalid source sets without success output", func(t *testing.T) {
		ref := pushRegistry(t) + "/acme/plugin:v1"
		_, err := ocisrc.PushPackage(t.Context(), ref+"-one", platformPackage(t, "linux/amd64"))
		require.NoError(t, err)
		var runErr error
		out := captureStdout(t, func() {
			runErr = cmd.Run(t.Context(), []string{"plugin", "manifest", "create", ref, ref + "-one", ref + "-one"})
		})
		require.ErrorIs(t, runErr, ocisrc.ErrManifestSources)
		assert.Empty(t, out)
	})

	t.Run("requires a destination and at least one source", func(t *testing.T) {
		err := cmd.Run(t.Context(), []string{"plugin", "manifest", "create", "registry.example.com/acme/plugin:v1"})
		var cmdErr *cmd.CommandError
		require.ErrorAs(t, err, &cmdErr)
	})
}
