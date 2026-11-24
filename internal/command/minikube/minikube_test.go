package minikube

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/command/commandtest"
	"github.com/kevin-env/kevin/internal/uerr"
)

func TestNotInstalled(t *testing.T) {
	t.Run("attaches a message when the binary is missing", func(t *testing.T) {
		err := fmt.Errorf("minikube version: %w", exec.ErrNotFound)
		got := notInstalled(err)
		require.ErrorIs(t, got, err)
		assert.Equal(t, "minikube isn't installed, or isn't on PATH - install it: https://minikube.sigs.k8s.io/docs/start/",
			uerr.Display(got))
	})

	t.Run("leaves any other failure alone", func(t *testing.T) {
		err := errors.New("minikube version: exit status 1")
		assert.Same(t, err, notInstalled(err))
	})
}

func TestEnv(t *testing.T) {
	t.Run("sets MINIKUBE_ROOTLESS only for a rootless engine", func(t *testing.T) {
		assert.Contains(t, Env("/ws/.minikube", "", true), "MINIKUBE_ROOTLESS=true")
		assert.NotContains(t, Env("/ws/.minikube", "", false), "MINIKUBE_ROOTLESS=true")
	})

	t.Run("strips every proxy variable in both cases", func(t *testing.T) {
		for _, key := range proxyVariables {
			t.Setenv(key, "http://proxy.example:3128")
		}
		t.Setenv("MINIKUBECMD_TEST_KEEP", "yes")

		got := Env("/ws/.minikube", "", false)

		for _, key := range proxyVariables {
			for _, entry := range got {
				assert.False(t, strings.HasPrefix(entry, key+"="), "%s must not reach minikube", key)
			}
		}
		assert.Contains(t, got, "MINIKUBECMD_TEST_KEEP=yes")
	})

	t.Run("sets the variables minikube needs", func(t *testing.T) {
		t.Setenv("MINIKUBE_HOME", "/elsewhere")
		t.Setenv("KUBECONFIG", "/home/me/.kube/config")

		got := Env("/ws/.minikube", "/ws/kubeconfig", false)

		assert.Contains(t, got, "MINIKUBE_HOME=/ws/.minikube")
		assert.Contains(t, got, "KUBECONFIG=/ws/kubeconfig")
		assert.Contains(t, got, "MINIKUBE_IN_STYLE=false")
		assert.Contains(t, got, "MINIKUBE_WANTUPDATENOTIFICATION=false")
		assert.NotContains(t, got, "MINIKUBE_HOME=/elsewhere")
		assert.NotContains(t, got, "KUBECONFIG=/home/me/.kube/config")
	})

	t.Run("no kubeconfig leaves the process's own", func(t *testing.T) {
		t.Setenv("KUBECONFIG", "/home/me/.kube/config")

		assert.Contains(t, Env("/ws/.minikube", "", false), "KUBECONFIG=/home/me/.kube/config")
	})
}

func TestStartArgs(t *testing.T) {
	t.Run("minimal", func(t *testing.T) {
		args := StartArgs(StartSpec{Name: "demo", Driver: "docker", Nodes: 1})
		want := []string{
			"start", "-p", "demo",
			"--driver=docker",
			"--container-runtime=containerd",
			"--nodes=1",
			"--wait=all",
			"--embed-certs",
			"--interactive=false",
		}
		assert.Equal(t, want, args)
	})

	t.Run("full", func(t *testing.T) {
		args := StartArgs(StartSpec{
			Name:              "demo",
			Driver:            "podman",
			Network:           "demo-net",
			Nodes:             3,
			Wait:              5 * time.Minute,
			KubernetesVersion: "v1.33.1",
			BaseImage:         "gcr.io/k8s-minikube/kicbase:v0.0.47",
			Memory:            "2g",
			CPUs:              2,
			Mount:             "/src:/mnt/src:ro",
			Home:              "/ws/.minikube",
			Kubeconfig:        "/ws/kubeconfig",
		})
		want := []string{
			"start", "-p", "demo",
			"--driver=podman",
			"--container-runtime=containerd",
			"--nodes=3",
			"--wait=all",
			"--embed-certs",
			"--interactive=false",
			"--wait-timeout=5m0s",
			"--network", "demo-net",
			"--kubernetes-version", "v1.33.1",
			"--base-image", "gcr.io/k8s-minikube/kicbase:v0.0.47",
			"--memory", "2g",
			"--cpus", "2",
			"--mount", "--mount-string", "/src:/mnt/src:ro",
		}
		assert.Equal(t, want, args)
	})
}

func TestDownloadArgs(t *testing.T) {
	t.Run("downloads for the runtime and version of the cluster, and starts nothing", func(t *testing.T) {
		got := DownloadArgs(StartSpec{
			Name: "demo-download", Driver: "docker", Nodes: 3, Wait: time.Minute, Network: "n", Memory: "2g", CPUs: 2,
			KubernetesVersion: "v1.30.0", BaseImage: "gcr.io/k8s-minikube/kicbase:v0.0.47", Mount: "/a:/b",
		})

		assert.Equal(t, []string{
			"start", "-p", "demo-download", "--driver=docker", "--container-runtime=containerd",
			"--download-only", "--interactive=false",
			"--kubernetes-version", "v1.30.0", "--base-image", "gcr.io/k8s-minikube/kicbase:v0.0.47",
		}, got)
	})

	t.Run("a default version and image are left to minikube", func(t *testing.T) {
		got := DownloadArgs(StartSpec{Name: "demo-download", Driver: "podman"})

		assert.NotContains(t, got, "--kubernetes-version")
		assert.NotContains(t, got, "--base-image")
	})
}

func TestClientDownload(t *testing.T) {
	run := func(t *testing.T, runErr error, check func(cmd *exec.Cmd)) *Client {
		t.Helper()
		runner := commandtest.NewMockRunner(t)
		runner.EXPECT().Run(mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, cmd *exec.Cmd) error {
				check(cmd)
				return runErr
			})
		return New(runner)
	}

	t.Run("keeps the proxy of the host, which the download needs", func(t *testing.T) {
		t.Setenv("HTTPS_PROXY", "http://proxy.example:3128")
		t.Setenv("no_proxy", "localhost")
		c := run(t, nil, func(cmd *exec.Cmd) {
			assert.Contains(t, cmd.Env, "HTTPS_PROXY=http://proxy.example:3128")
			assert.Contains(t, cmd.Env, "no_proxy=localhost")
			assert.Contains(t, cmd.Env, "MINIKUBE_HOME=/home")
			assert.Contains(t, cmd.Env, "KUBECONFIG=/home/kubeconfig", "the kubeconfig of the user is out of reach")
			assert.Equal(t, "--download-only", cmd.Args[len(cmd.Args)-2])
		})

		require.NoError(t, c.Download(t.Context(), StartSpec{Name: "demo-download", Home: "/home"}, io.Discard, io.Discard))
	})

	t.Run("a rootless engine is passed on, and nothing for podman to read", func(t *testing.T) {
		c := run(t, nil, func(cmd *exec.Cmd) {
			assert.Contains(t, cmd.Env, "MINIKUBE_ROOTLESS=true")
			for _, entry := range cmd.Env {
				assert.False(t, strings.HasPrefix(entry, "CONTAINERS_CONF_OVERRIDE="))
			}
		})

		require.NoError(t, c.Download(t.Context(), StartSpec{Name: "demo-download", Home: "/home", Rootless: true}, io.Discard, io.Discard))
	})

	t.Run("wraps a failure", func(t *testing.T) {
		c := run(t, errors.New("exit status 80"), func(*exec.Cmd) {})

		err := c.Download(t.Context(), StartSpec{Name: "demo-download"}, io.Discard, io.Discard)
		require.ErrorContains(t, err, "minikube: download")
	})
}

func TestClient(t *testing.T) {
	run := func(t *testing.T, runErr error, check func(cmd *exec.Cmd)) *Client {
		t.Helper()
		runner := commandtest.NewMockRunner(t)
		runner.EXPECT().Run(mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, cmd *exec.Cmd) error {
				if check != nil {
					check(cmd)
				}
				return runErr
			})
		return New(runner)
	}

	t.Run("Start runs with minikube's own home and kubeconfig", func(t *testing.T) {
		c := run(t, nil, func(cmd *exec.Cmd) {
			assert.Equal(t, "minikube", cmd.Args[0])
			assert.Contains(t, cmd.Args, "start")
			assert.Contains(t, cmd.Env, "MINIKUBE_HOME=/home")
			assert.Contains(t, cmd.Env, "KUBECONFIG=/kc")
		})
		err := c.Start(t.Context(), StartSpec{Name: "demo", Home: "/home", Kubeconfig: "/kc"}, io.Discard, io.Discard)
		require.NoError(t, err)
	})

	t.Run("Start wraps a failure", func(t *testing.T) {
		c := run(t, errors.New("exit status 1"), nil)
		err := c.Start(t.Context(), StartSpec{Name: "demo"}, io.Discard, io.Discard)
		require.ErrorContains(t, err, "minikube: start")
	})

	t.Run("Delete names the profile", func(t *testing.T) {
		c := run(t, nil, func(cmd *exec.Cmd) {
			assert.Equal(t, []string{"minikube", "delete", "-p", "demo"}, cmd.Args)
		})
		require.NoError(t, c.Delete(t.Context(), "demo", "/home", false, io.Discard))
	})

	t.Run("Start, Delete and ImageLoad carry rootless to minikube", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("PATH", fakePodman(t))
		c := run(t, nil, func(cmd *exec.Cmd) {
			assert.Contains(t, cmd.Env, "MINIKUBE_ROOTLESS=true")
		})
		require.NoError(t, c.Start(t.Context(), StartSpec{Name: "demo", Home: home, Rootless: true}, io.Discard, io.Discard))
		require.NoError(t, c.Delete(t.Context(), "demo", home, true, io.Discard))
		require.NoError(t, c.ImageLoad(t.Context(), "demo", home, "/img.tar", true, io.Discard))
	})

	t.Run("a rootless Start puts the podman shim first in PATH, with an address for every node", func(t *testing.T) {
		home := t.TempDir()
		podmanDir := fakePodman(t)
		t.Setenv("PATH", podmanDir+":/usr/bin:/bin")
		c := run(t, nil, func(cmd *exec.Cmd) {
			assert.Contains(t, cmd.Env, "PATH="+filepath.Join(home, "bin")+":"+podmanDir+":/usr/bin:/bin")
		})

		require.NoError(t, c.Start(t.Context(), StartSpec{Name: "demo", Nodes: 2, Home: home, Rootless: true}, io.Discard, io.Discard))

		script, err := os.ReadFile(filepath.Join(home, "bin", "podman"))
		require.NoError(t, err)
		assert.Contains(t, string(script), nodeMAC("demo"))
		assert.Contains(t, string(script), nodeMAC("demo-m02"))
		assert.Contains(t, string(script), "'"+filepath.Join(podmanDir, "podman")+"'", "the shim runs the podman that PATH named")
	})

	t.Run("a Start without podman on PATH is an error", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		runner := commandtest.NewMockRunner(t)

		err := New(runner).Start(t.Context(), StartSpec{Name: "demo", Nodes: 1, Home: t.TempDir(), Rootless: true}, io.Discard, io.Discard)
		require.ErrorIs(t, err, exec.ErrNotFound)
	})

	t.Run("a rootful Start has no shim", func(t *testing.T) {
		home := t.TempDir()
		c := run(t, nil, func(cmd *exec.Cmd) {
			for _, entry := range cmd.Env {
				assert.NotContains(t, entry, filepath.Join(home, "bin"))
			}
		})

		require.NoError(t, c.Start(t.Context(), StartSpec{Name: "demo", Nodes: 2, Home: home}, io.Discard, io.Discard))
		assert.NoDirExists(t, filepath.Join(home, "bin"))
	})

	t.Run("a rootless Start turns off Podman's proxy injection for the nodes", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("PATH", fakePodman(t))
		c := run(t, nil, func(cmd *exec.Cmd) {
			assert.Contains(t, cmd.Env, "CONTAINERS_CONF_OVERRIDE="+filepath.Join(home, containersConfName))
		})
		require.NoError(t, c.Start(t.Context(), StartSpec{Name: "demo", Nodes: 1, Home: home, Rootless: true}, io.Discard, io.Discard))

		conf, err := os.ReadFile(filepath.Join(home, containersConfName))
		require.NoError(t, err)
		assert.Equal(t, "[containers]\nhttp_proxy = false\n", string(conf))
	})

	t.Run("a Start that finds the override file in place leaves it alone", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("PATH", fakePodman(t))
		c := run(t, nil, nil)
		start := StartSpec{Name: "demo", Nodes: 1, Home: home, Rootless: true}
		require.NoError(t, c.Start(t.Context(), start, io.Discard, io.Discard))
		path := filepath.Join(home, containersConfName)
		old := time.Now().Add(-time.Hour)
		require.NoError(t, os.Chtimes(path, old, old))

		require.NoError(t, c.Start(t.Context(), start, io.Discard, io.Discard))

		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.WithinDuration(t, old, info.ModTime(), time.Second, "a podman that reads the file must never see it rewritten")
	})

	t.Run("a rootful Start neither sets nor writes the Podman override", func(t *testing.T) {
		home := t.TempDir()
		c := run(t, nil, func(cmd *exec.Cmd) {
			for _, entry := range cmd.Env {
				assert.False(t, strings.HasPrefix(entry, "CONTAINERS_CONF_OVERRIDE="))
			}
		})
		require.NoError(t, c.Start(t.Context(), StartSpec{Name: "demo", Nodes: 1, Home: home}, io.Discard, io.Discard))
		assert.NoFileExists(t, filepath.Join(home, containersConfName))
	})

	t.Run("a rootless Start fails when the user already sets an override", func(t *testing.T) {
		t.Setenv("CONTAINERS_CONF_OVERRIDE", "/me/containers.conf")
		t.Setenv("PATH", fakePodman(t))
		c := New(commandtest.NewMockRunner(t))

		err := c.Start(t.Context(), StartSpec{Name: "demo", Nodes: 1, Home: t.TempDir(), Rootless: true}, io.Discard, io.Discard)
		require.ErrorIs(t, err, ErrContainersConfOverride)
		assert.Contains(t, uerr.Display(err), "unset CONTAINERS_CONF_OVERRIDE")
	})

	t.Run("a rootless Delete and ImageLoad run with the override of the user", func(t *testing.T) {
		t.Setenv("CONTAINERS_CONF_OVERRIDE", "/me/containers.conf")
		home := t.TempDir()
		c := run(t, nil, func(cmd *exec.Cmd) {
			assert.Contains(t, cmd.Env, "CONTAINERS_CONF_OVERRIDE=/me/containers.conf")
		})

		require.NoError(t, c.Delete(t.Context(), "demo", home, true, io.Discard))
		require.NoError(t, c.ImageLoad(t.Context(), "demo", home, "/img.tar", true, io.Discard))
		assert.NoFileExists(t, filepath.Join(home, containersConfName))
	})

	t.Run("a rootful Delete leaves MINIKUBE_ROOTLESS unset", func(t *testing.T) {
		c := run(t, nil, func(cmd *exec.Cmd) {
			assert.NotContains(t, cmd.Env, "MINIKUBE_ROOTLESS=true")
		})
		require.NoError(t, c.Delete(t.Context(), "demo", "/home", false, io.Discard))
	})

	t.Run("ImageLoad names the archive and profile", func(t *testing.T) {
		c := run(t, nil, func(cmd *exec.Cmd) {
			assert.Equal(t, []string{"minikube", "image", "load", "/img.tar", "-p", "demo"}, cmd.Args)
		})
		require.NoError(t, c.ImageLoad(t.Context(), "demo", "/home", "/img.tar", false, io.Discard))
	})

	t.Run("ImageLoad wraps a failure", func(t *testing.T) {
		c := run(t, errors.New("exit status 1"), nil)
		err := c.ImageLoad(t.Context(), "demo", "/home", "/img.tar", false, io.Discard)
		require.ErrorContains(t, err, "minikube: image load")
	})

	t.Run("a missing binary reads as not installed", func(t *testing.T) {
		c := run(t, exec.ErrNotFound, nil)
		err := c.Delete(t.Context(), "demo", "/home", false, io.Discard)
		require.ErrorIs(t, err, exec.ErrNotFound)
		assert.Contains(t, uerr.Display(err), "minikube isn't installed")
	})
}

func TestAvailable(t *testing.T) {
	onPath := func(t *testing.T) {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, Binary), []byte("#!/bin/sh\n"), 0o755))
		t.Setenv("PATH", dir)
	}

	t.Run("reports a binary that is not on PATH", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())

		err := New(commandtest.NewMockRunner(t)).Available(t.Context())

		require.ErrorIs(t, err, ErrUnavailable)
	})

	t.Run("runs minikube version", func(t *testing.T) {
		onPath(t)
		runner := commandtest.NewMockRunner(t)
		runner.EXPECT().Run(mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, cmd *exec.Cmd) error {
				assert.Equal(t, []string{Binary, "version", "--short"}, cmd.Args)
				return nil
			})

		require.NoError(t, New(runner).Available(t.Context()))
	})

	t.Run("includes what minikube wrote to stderr", func(t *testing.T) {
		onPath(t)
		runner := commandtest.NewMockRunner(t)
		runner.EXPECT().Run(mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, cmd *exec.Cmd) error {
				_, _ = io.WriteString(cmd.Stderr, "driver is broken\n")
				return errors.New("exit status 1")
			})

		err := New(runner).Available(t.Context())

		require.ErrorIs(t, err, ErrUnavailable)
		assert.ErrorContains(t, err, "driver is broken")
	})

	t.Run("reports a failure with no stderr", func(t *testing.T) {
		onPath(t)
		runner := commandtest.NewMockRunner(t)
		runner.EXPECT().Run(mock.Anything, mock.Anything).Return(errors.New("exit status 1"))

		err := New(runner).Available(t.Context())

		require.ErrorIs(t, err, ErrUnavailable)
		assert.ErrorContains(t, err, "minikube version --short")
	})
}

func TestError(t *testing.T) {
	assert.Equal(t, "minikube: the minikube command is unavailable", ErrUnavailable.Error())
}
