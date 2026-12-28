//go:build integration

package container

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
		name := containerName(env.Project, env.Scope, "web")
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
		name := containerName(env.Project, env.Scope, "app")
		t.Cleanup(func() {
			ctx := context.WithoutCancel(t.Context())
			_ = (docker.Client{}).Remove(ctx, name)
			_, _ = exec.CommandContext(ctx, "docker", "image", "rm", imageTag(env.Project, env.Scope, "app")).CombinedOutput()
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
		name := containerName(env.Project, env.Scope, "boom")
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

func TestEnsure(t *testing.T) {
	run := func(t *testing.T, env plugin.Env, with string) (*plugin.Result, error) {
		t.Helper()
		return ensurer(t).Ensure(t.Context(), &plugin.UpRequest{Step: "db", Env: env, Config: withDefaults(t, with)}, &noopEmitter{})
	}
	sh := func(t *testing.T, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "docker", args...).CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}

	t.Run("reuses and restarts a persistent container and keeps its data", func(t *testing.T) {
		env := testEnv(t)
		env.Scope = plugin.ScopeSetup
		name := containerName(env.Project, env.Scope, "db")
		volume := "kevin-it-" + env.Project
		t.Cleanup(func() {
			ctx := context.WithoutCancel(t.Context())
			_ = (docker.Client{}).Remove(ctx, name)
			_, _ = exec.CommandContext(ctx, "docker", "volume", "rm", volume).CombinedOutput()
		})
		with := `{"image":"busybox:stable","cmd":["sh","-c","echo kept >> /data/f; sleep 600"],"volumes":["` + volume + `:/data"]}`

		first, err := run(t, env, with)
		require.NoError(t, err)

		again, err := run(t, env, with)
		require.NoError(t, err)
		assert.Equal(t, first.Outputs["id"].Reveal(), again.Outputs["id"].Reveal(), "a compatible running container is reused")

		sh(t, "stop", "--time", "1", name)
		restarted, err := run(t, env, with)
		require.NoError(t, err)
		assert.Equal(t, first.Outputs["id"].Reveal(), restarted.Outputs["id"].Reveal(), "a stopped container is restarted, not replaced")
		assert.Equal(t, 2, strings.Count(sh(t, "exec", name, "cat", "/data/f"), "kept"), "data survives the restart, and the command ran again")

		// Teardown removes the container by name.
		require.NoError(t, typed(Container{}).Down(t.Context(), &plugin.DownRequest{Step: "db", Env: env}, &noopEmitter{}))
		_, err = (docker.Client{}).Inspect(t.Context(), name)
		require.ErrorIs(t, err, container.ErrNotFound)
	})

	t.Run("replaces a container with changed settings, in either scope", func(t *testing.T) {
		for _, scope := range []plugin.Scope{plugin.ScopeSetup, plugin.ScopeEnv} {
			env := testEnv(t)
			env.Scope = scope
			name := containerName(env.Project, env.Scope, "db")
			t.Cleanup(func() { _ = (docker.Client{}).Remove(context.WithoutCancel(t.Context()), name) })

			first, err := run(t, env, `{"image":"busybox:stable","cmd":["sleep","600"]}`)
			require.NoError(t, err)
			second, err := run(t, env, `{"image":"busybox:stable","cmd":["sleep","601"]}`)
			require.NoError(t, err, "%s scope", scope)

			assert.NotEqual(t, first.Outputs["id"].Reveal(), second.Outputs["id"].Reveal())
			info, err := (docker.Client{}).Inspect(t.Context(), name)
			require.NoError(t, err)
			assert.Equal(t, second.Outputs["id"].Reveal(), info.ID)
			assert.True(t, info.Running)
		}
	})

	t.Run("replaces a container it did not create, and Down removes it", func(t *testing.T) {
		for _, scope := range []plugin.Scope{plugin.ScopeSetup, plugin.ScopeEnv} {
			env := testEnv(t)
			env.Scope = scope
			name := containerName(env.Project, env.Scope, "db")
			t.Cleanup(func() { _ = (docker.Client{}).Remove(context.WithoutCancel(t.Context()), name) })
			sh(t, "run", "-d", "--name", name, "busybox:stable", "sleep", "600")
			foreign, err := (docker.Client{}).Inspect(t.Context(), name)
			require.NoError(t, err)

			res, err := run(t, env, `{"image":"busybox:stable","cmd":["sleep","600"]}`)
			require.NoError(t, err, "%s scope", scope)
			assert.NotEqual(t, foreign.ID, res.Outputs["id"].Reveal())

			require.NoError(t, typed(Container{}).Down(t.Context(), &plugin.DownRequest{Step: "db", Env: env}, &noopEmitter{}))
			_, err = (docker.Client{}).Inspect(t.Context(), name)
			require.ErrorIs(t, err, container.ErrNotFound)
		}
	})

	t.Run("replaces a container whose image tag moved", func(t *testing.T) {
		env := testEnv(t)
		env.Scope = plugin.ScopeSetup
		name := containerName(env.Project, env.Scope, "db")
		tag := "kevin-it-moved:" + env.Project
		t.Cleanup(func() {
			_ = (docker.Client{}).Remove(context.WithoutCancel(t.Context()), name)
			_, _ = exec.CommandContext(context.WithoutCancel(t.Context()), "docker", "rmi", "--force", tag).CombinedOutput()
		})
		with := `{"image":"` + tag + `","cmd":["sleep","600"]}`
		sh(t, "tag", "busybox:stable", tag)
		first, err := run(t, env, with)
		require.NoError(t, err)

		sh(t, "pull", "busybox:uclibc")
		sh(t, "tag", "busybox:uclibc", tag)
		second, err := run(t, env, with)
		require.NoError(t, err)

		assert.NotEqual(t, first.Outputs["id"].Reveal(), second.Outputs["id"].Reveal(), "a moved tag replaces the container")
	})

	t.Run("a setup and an env step with one name get separate containers", func(t *testing.T) {
		env := testEnv(t)
		setupEnv, sessionEnv := env, env
		setupEnv.Scope, sessionEnv.Scope = plugin.ScopeSetup, plugin.ScopeEnv
		t.Cleanup(func() {
			ctx := context.WithoutCancel(t.Context())
			_ = (docker.Client{}).Remove(ctx, containerName(env.Project, plugin.ScopeSetup, "db"))
			_ = (docker.Client{}).Remove(ctx, containerName(env.Project, plugin.ScopeEnv, "db"))
		})
		with := `{"image":"busybox:stable","cmd":["sleep","600"]}`

		a, err := run(t, setupEnv, with)
		require.NoError(t, err)
		b, err := run(t, sessionEnv, with)
		require.NoError(t, err)

		assert.NotEqual(t, a.Outputs["id"].Reveal(), b.Outputs["id"].Reveal())
		require.NoError(t, typed(Container{}).Down(t.Context(), &plugin.DownRequest{Step: "db", Env: sessionEnv}, &noopEmitter{}))
		info, err := (docker.Client{}).Inspect(t.Context(), containerName(env.Project, plugin.ScopeSetup, "db"))
		require.NoError(t, err)
		assert.True(t, info.Running, "removing the env step leaves the setup step")
	})
}
