//go:build integration

package container

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/container/docker"
	"github.com/kevin-env/kevin/plugin"
)

// requireDocker skips a test when the docker daemon does not answer.
func requireDocker(t *testing.T) {
	t.Helper()
	if err := (docker.Client{}).Available(t.Context()); err != nil {
		t.Skip("docker is unavailable:", err)
	}
}

// testEnv creates a network for one test and returns the environment that a
// step receives. A network alias needs a user-defined network, thus the
// default bridge does not work here.
func testEnv(t *testing.T) plugin.Env {
	t.Helper()
	requireDocker(t)

	name := "container-it-" + uuid.NewString()[:8]
	env := plugin.Env{
		Project: name,
		Network: "kevin-" + name,
		Scope:   plugin.ScopeEnv,
		Domain:  "kevin.home",
	}
	client := docker.Client{}
	t.Cleanup(func() { assert.NoError(t, client.NetworkRemove(context.WithoutCancel(t.Context()), env.Network)) })
	require.NoError(t, client.NetworkCreate(t.Context(), env.Network, container.NetworkOptions{Labels: map[string]string{container.LabelProject: env.Project}}))
	return env
}

func TestUp(t *testing.T) {
	t.Run("brings up and tears down against docker", func(t *testing.T) {
		env := testEnv(t)
		name := containerName(env.Project, "web")
		t.Cleanup(func() { assert.NoError(t, (docker.Client{}).Remove(context.WithoutCancel(t.Context()), name)) })

		result, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "web",
			Env:    env,
			Config: withDefaults(t, `{"image":"nginx:alpine","expose":{"http":{"port":80}}}`),
		}, &noopEmitter{})
		require.NoError(t, err)

		assert.Equal(t, name, result.Outputs["name"].Reveal())
		assert.NotEmpty(t, result.Outputs["id"])
		assert.NotEmpty(t, result.Outputs["ip"], "the step must publish its address on the shared network")
		assert.Regexp(t, hostPortPattern, result.Outputs["host_80"],
			"the published port must be a host-reachable address, already accepting connections")

		require.Len(t, result.ExposedPorts, 1)
		assert.Equal(t, "http", result.ExposedPorts[0].Name)
		assert.Equal(t, plugin.ProtocolTCP, result.ExposedPorts[0].Protocol)
		assert.Regexp(t, hostPortPattern, result.ExposedPorts[0].Upstream.Addr,
			"the expose entry must point at a published port on the host, already accepting connections")
		require.Len(t, result.Details, 1, "every exposed port must also appear on the card")
		assert.Equal(t, result.ExposedPorts[0].Detail(), result.Details[0])
		require.Len(t, result.Containers, 1)
		assert.NotEmpty(t, result.Containers[0].NetnsPath, "the relay needs this to transparently capture the container's egress")

		info, err := (docker.Client{}).Inspect(t.Context(), name)
		require.NoError(t, err)
		assert.True(t, info.Running)
		assert.Equal(t, env.Project, info.Labels[container.LabelProject])
		assert.Equal(t, container.ScopeLabel(env.Project, env.Scope.String()), info.Labels[container.LabelScope])
		assert.Equal(t, container.URNLabel(env.Project, env.Scope.String(), "web"), info.Labels[container.LabelURN])

		// A second Up replaces the container instead of failing on the name.
		_, err = typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "web",
			Env:    env,
			Config: withDefaults(t, `{"image":"busybox:stable","cmd":["sleep","60"]}`),
		}, &noopEmitter{})
		require.NoError(t, err, "Up must be idempotent")
		replaced, err := (docker.Client{}).Inspect(t.Context(), name)
		require.NoError(t, err)
		assert.NotEqual(t, info.ID, replaced.ID, "Up must replace a stale resource")

		require.NoError(t, typed(Container{}).Down(t.Context(), &plugin.DownRequest{Step: "web", Env: env}, &noopEmitter{}))

		_, err = (docker.Client{}).Inspect(t.Context(), name)
		require.ErrorIs(t, err, container.ErrNotFound)

		// Down receives no Up outputs, as after a process crash.
		require.NoError(t, typed(Container{}).Down(t.Context(), &plugin.DownRequest{Step: "web", Env: env}, &noopEmitter{}))
	})

	t.Run("builds and runs an image against docker", func(t *testing.T) {
		env := testEnv(t)
		env.ProjectDir = t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(env.ProjectDir, "Dockerfile"),
			[]byte("FROM busybox:stable\nCMD [\"sleep\", \"60\"]\n"), 0o600))
		name := containerName(env.Project, "app")
		t.Cleanup(func() {
			ctx := context.WithoutCancel(t.Context())
			_ = (docker.Client{}).Remove(ctx, name)
			_, _ = exec.CommandContext(ctx, "docker", "image", "rm", imageTag(env.Project, "app")).CombinedOutput()
		})

		_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "app",
			Env:    env,
			Config: withDefaults(t, `{"build":{"context":"."}}`),
		}, &noopEmitter{})
		require.NoError(t, err)

		info, err := (docker.Client{}).Inspect(t.Context(), name)
		require.NoError(t, err)
		assert.True(t, info.Running)
	})

	t.Run("fails when the container stops during startup", func(t *testing.T) {
		env := testEnv(t)
		name := containerName(env.Project, "boom")
		t.Cleanup(func() { _ = (docker.Client{}).Remove(context.WithoutCancel(t.Context()), name) })

		_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "boom",
			Env:    env,
			Config: withDefaults(t, `{"image":"busybox:stable","cmd":["sh","-c","exit 3"],"start_timeout":"20s"}`),
		}, &noopEmitter{})

		require.ErrorIs(t, err, ErrExited)
		assert.Contains(t, err.Error(), "code 3")
	})
}
