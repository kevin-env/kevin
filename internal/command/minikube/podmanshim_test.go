package minikube

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNodeNames(t *testing.T) {
	assert.Equal(t, []string{"demo"}, nodeNames("demo", 1))
	assert.Equal(t, []string{"demo", "demo-m02", "demo-m03"}, nodeNames("demo", 3))
	assert.Equal(t, "demo-m100", nodeNames("demo", 100)[99])
}

func TestNodeMAC(t *testing.T) {
	t.Run("a node name gives the same address every time", func(t *testing.T) {
		first, again := nodeMAC("demo-m02"), nodeMAC("demo-m02")
		assert.Equal(t, first, again)
	})

	t.Run("each node of a cluster gets its own address", func(t *testing.T) {
		seen := map[string]string{}
		for _, name := range nodeNames("demo", 50) {
			mac := nodeMAC(name)
			assert.NotContains(t, seen, mac, "%s and %s share an address", name, seen[mac])
			seen[mac] = name
		}
	})

	t.Run("the address is unicast and locally administered", func(t *testing.T) {
		mac := nodeMAC("demo")
		assert.Regexp(t, `^02(:[0-9a-f]{2}){5}$`, mac)
	})
}

// fakePodman writes a podman that prints its arguments, one per line, and
// returns the directory that holds it.
func fakePodman(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "podman"), []byte(script), 0o700))
	return dir
}

func TestWritePodmanShim(t *testing.T) {
	podmanPath := filepath.Join(fakePodman(t), "podman")
	dir := t.TempDir()
	require.NoError(t, writePodmanShim(dir, podmanPath, []string{"demo", "demo-m02"}))

	call := func(t *testing.T, args ...string) []string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), filepath.Join(dir, "podman"), args...).Output()
		require.NoError(t, err)
		return strings.Fields(string(out))
	}

	t.Run("a node run gets the address of its name", func(t *testing.T) {
		got := call(t, "run", "-d", "--name", "demo-m02", "--network", "demo", "img")
		assert.Equal(t, []string{"run", "--mac-address", nodeMAC("demo-m02"), "-d", "--name", "demo-m02", "--network", "demo", "img"}, got)
	})

	t.Run("the name can be one argument", func(t *testing.T) {
		got := call(t, "run", "--name=demo", "img")
		assert.Equal(t, []string{"run", "--mac-address", nodeMAC("demo"), "--name=demo", "img"}, got)
	})

	t.Run("a container that is not a node is left alone", func(t *testing.T) {
		got := call(t, "run", "--name", "other", "img")
		assert.Equal(t, []string{"run", "--name", "other", "img"}, got)
	})

	t.Run("another command is passed on as it is", func(t *testing.T) {
		got := call(t, "inspect", "--name", "demo")
		assert.Equal(t, []string{"inspect", "--name", "demo"}, got)
	})

	t.Run("an argument with a space reaches podman whole", func(t *testing.T) {
		out, err := exec.CommandContext(t.Context(), filepath.Join(dir, "podman"), "run", "--name", "demo", "--label", "a b=c").Output()
		require.NoError(t, err)
		assert.Contains(t, string(out), "a b=c\n")
	})
}

func TestWritePodmanShimQuotesThePath(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, writePodmanShim(dir, "/opt/it's here/podman", []string{"demo"}))

	script, err := os.ReadFile(filepath.Join(dir, "podman"))
	require.NoError(t, err)
	assert.Contains(t, string(script), `'/opt/it'\''s here/podman'`)
}

func TestPrependPath(t *testing.T) {
	got := prependPath([]string{"A=1", "PATH=/usr/bin:/bin", "B=2"}, "/shim")
	assert.Equal(t, []string{"A=1", "PATH=/shim:/usr/bin:/bin", "B=2"}, got)

	assert.Equal(t, []string{"A=1", "PATH=/shim"}, prependPath([]string{"A=1"}, "/shim"), "no PATH gets one")
}
