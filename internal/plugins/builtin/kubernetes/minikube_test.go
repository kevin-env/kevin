package kubernetes

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	minikubecmd "github.com/kevin-env/kevin/internal/command/minikube"
	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/plugin"
)

func TestNewMinikubeDriver(t *testing.T) {
	newDrv := func(cfg config) (*minikubeDriver, error) {
		return newMinikubeDriver(cfg, plugin.Env{}, "demo", "/kubeconfig", nil)
	}

	t.Run("workers with no settings are fine", func(t *testing.T) {
		_, err := newDrv(config{Workers: map[string]map[string]any{"worker": {}}})
		require.NoError(t, err)
	})

	t.Run("a worker with node settings is an error", func(t *testing.T) {
		_, err := newDrv(config{Workers: map[string]map[string]any{"worker": {"image": "x"}}})
		require.ErrorIs(t, err, ErrMinikubeWorkerSettings)
	})

	t.Run("one mount is fine", func(t *testing.T) {
		_, err := newDrv(config{Mounts: []mount{{Host: "/a", Container: "/a"}}})
		require.NoError(t, err)
	})

	t.Run("two mounts are an error", func(t *testing.T) {
		_, err := newDrv(config{Mounts: []mount{{Host: "/a", Container: "/a"}, {Host: "/b", Container: "/b"}}})
		require.ErrorIs(t, err, ErrMinikubeMounts)
	})
}

func TestMinikubeDriverPreflight(t *testing.T) {
	workers := map[string]map[string]any{"worker": {}}
	preflight := func(t *testing.T, engine plugin.Engine, cfg config, rootless bool) error {
		t.Helper()
		drv, err := newMinikubeDriver(cfg, plugin.Env{Engine: engine}, "demo", "/kubeconfig", nil)
		require.NoError(t, err)
		return drv.Preflight(createSpec{Rootless: rootless})
	}

	t.Run("workers on a rootless Podman are an error", func(t *testing.T) {
		require.ErrorIs(t, preflight(t, plugin.EnginePodman, config{Workers: workers}, true), ErrRootlessWorkers)
	})

	t.Run("no workers on a rootless Podman are fine", func(t *testing.T) {
		require.NoError(t, preflight(t, plugin.EnginePodman, config{}, true))
	})

	t.Run("workers on a rootful Podman are fine", func(t *testing.T) {
		require.NoError(t, preflight(t, plugin.EnginePodman, config{Workers: workers}, false))
	})

	t.Run("workers on a rootless Docker are fine", func(t *testing.T) {
		require.NoError(t, preflight(t, plugin.EngineDocker, config{Workers: workers}, true))
	})
}

func TestMinikubeDriverStartSpec(t *testing.T) {
	t.Run("docker joins a network of its own", func(t *testing.T) {
		d := &minikubeDriver{
			name:       "demo",
			kubeconfig: "/ws/kubeconfig",
			env:        plugin.Env{Workspace: "/ws"},
			cfg: config{
				Workers: map[string]map[string]any{"a": {}, "b": {}},
				Minikube: minikubeConfig{
					KubernetesVersion: "v1.33.1", BaseImage: "kicbase:v1", Memory: "2g", CPUs: 2,
				},
			},
		}

		assert.Equal(t, minikubecmd.StartSpec{
			Name:              "demo",
			Driver:            "docker",
			Network:           "kevin-minikube-demo",
			Nodes:             3,
			Wait:              3,
			KubernetesVersion: "v1.33.1",
			BaseImage:         "kicbase:v1",
			Memory:            "2g",
			CPUs:              2,
			Home:              "/ws/minikube/demo/.minikube",
			Kubeconfig:        "/ws/kubeconfig",
		}, d.startSpec(createSpec{Wait: 3}))
	})

	t.Run("podman picks its own network", func(t *testing.T) {
		d := &minikubeDriver{name: "demo", env: plugin.Env{Engine: plugin.EnginePodman}}

		got := d.startSpec(createSpec{})
		assert.Equal(t, "podman", got.Driver)
		assert.Empty(t, got.Network)
	})

	t.Run("a rootless podman engine is passed to minikube", func(t *testing.T) {
		d := &minikubeDriver{name: "demo", env: plugin.Env{Engine: plugin.EnginePodman}}
		assert.True(t, d.startSpec(createSpec{Rootless: true}).Rootless)
		assert.False(t, d.startSpec(createSpec{}).Rootless)

		d.env.Engine = plugin.EngineDocker
		assert.False(t, d.startSpec(createSpec{Rootless: true}).Rootless, "docker detects its own mode")
	})

	t.Run("the mount resolves a relative path and can be read-only", func(t *testing.T) {
		d := &minikubeDriver{name: "demo", env: plugin.Env{ProjectDir: "/proj"}, cfg: config{Mounts: []mount{{Host: "src", Container: "/workspace"}}}}
		assert.Equal(t, "/proj/src:/workspace", d.startSpec(createSpec{}).Mount)

		d.cfg.Mounts[0].ReadOnly = true
		assert.Equal(t, "/proj/src:/workspace:ro", d.startSpec(createSpec{}).Mount)
	})
}

func TestMinikubeKubectlArgsClearTheProxy(t *testing.T) {
	args := minikubeKubectlArgs([]string{"get", "nodes"})

	assert.Contains(t, args[2], "unset HTTP_PROXY HTTPS_PROXY")
	assert.Contains(t, args[2], "http_proxy https_proxy")
	assert.Equal(t, []string{"sh", "-c"}, args[:2])
	assert.Equal(t, []string{"kubectl", "get", "nodes"}, args[3:])
}

func TestMinikubeDriverFingerprint(t *testing.T) {
	t.Run("built from the exact start arguments", func(t *testing.T) {
		d := &minikubeDriver{name: "demo"}
		want := strings.Join(minikubecmd.StartArgs(d.startSpec(createSpec{})), " ")

		got, err := d.Fingerprint(createSpec{})
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("the workspace and kubeconfig stay out", func(t *testing.T) {
		fingerprint := func(workspace, kubeconfig string) string {
			d := &minikubeDriver{name: "demo", kubeconfig: kubeconfig, env: plugin.Env{Workspace: workspace}}
			got, err := d.Fingerprint(createSpec{})
			require.NoError(t, err)
			return got
		}
		assert.Equal(t, fingerprint("/a", "/a/kubeconfig"), fingerprint("/b", "/b/kubeconfig"))
	})

	t.Run("a different proxy endpoint changes the fingerprint", func(t *testing.T) {
		fingerprint := func(proxy string) string {
			d := &minikubeDriver{cfg: config{Proxy: true}, name: "demo", env: plugin.Env{ProxyEnv: map[string]string{"HTTP_PROXY": proxy}}}
			got, err := d.Fingerprint(createSpec{})
			require.NoError(t, err)
			return got
		}
		assert.NotEqual(t, fingerprint("http://kevin:8080"), fingerprint("http://kevin:9090"))
	})

	t.Run("a different option changes the fingerprint", func(t *testing.T) {
		fingerprint := func(cpus int) string {
			d := &minikubeDriver{cfg: config{Minikube: minikubeConfig{CPUs: cpus}}, name: "demo"}
			got, err := d.Fingerprint(createSpec{})
			require.NoError(t, err)
			return got
		}
		assert.NotEqual(t, fingerprint(2), fingerprint(4))
	})

	t.Run("a different certificate changes the fingerprint", func(t *testing.T) {
		ca := filepath.Join(t.TempDir(), "ca.pem")
		d := &minikubeDriver{cfg: config{TrustCA: true}, name: "demo", env: plugin.Env{CAPath: ca}}

		require.NoError(t, os.WriteFile(ca, []byte("one"), 0o600))
		one, err := d.Fingerprint(createSpec{})
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(ca, []byte("two"), 0o600))
		two, err := d.Fingerprint(createSpec{})
		require.NoError(t, err)

		assert.NotEqual(t, one, two)
	})

	t.Run("an unreadable certificate is an error", func(t *testing.T) {
		d := &minikubeDriver{cfg: config{TrustCA: true}, name: "demo", env: plugin.Env{CAPath: filepath.Join(t.TempDir(), "missing.pem")}}
		_, err := d.Fingerprint(createSpec{})
		require.Error(t, err)
	})
}

func TestMinikubeDriverNames(t *testing.T) {
	docker := &minikubeDriver{name: "demo"}
	assert.Equal(t, "demo", docker.Context())
	assert.Equal(t, "demo", docker.ControlPlane())
	assert.Equal(t, "kevin-minikube-demo", docker.network())

	podman := &minikubeDriver{name: "demo", env: plugin.Env{Engine: plugin.EnginePodman}}
	assert.Equal(t, "demo", podman.network())
}

func TestMinikubeDriverNodes(t *testing.T) {
	list := func(names ...string) driverRuntime {
		return fakeRuntime{listByLabel: func(_ context.Context, key, value string) ([]string, error) {
			assert.Equal(t, "created_by.minikube.sigs.k8s.io", key)
			assert.Equal(t, "true", value)
			return names, nil
		}}
	}

	t.Run("lists the control plane first and leaves out other profiles", func(t *testing.T) {
		d := &minikubeDriver{name: "demo", rt: list("demo-m03", "other", "demo-m02", "demo", "demo-x-m02", "demo2", "other-m02")}

		got, err := d.Nodes(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []string{"demo", "demo-m02", "demo-m03"}, got)
	})

	t.Run("orders -m10 after -m09", func(t *testing.T) {
		d := &minikubeDriver{name: "demo", rt: list("demo-m10", "demo-m09", "demo", "demo-m02")}

		got, err := d.Nodes(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []string{"demo", "demo-m02", "demo-m09", "demo-m10"}, got)
	})

	t.Run("a name with a pattern character matches only itself", func(t *testing.T) {
		d := &minikubeDriver{name: "a.c", rt: list("a.c", "abc", "abc-m02", "a.c-m02")}

		got, err := d.Nodes(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []string{"a.c", "a.c-m02"}, got)
	})

	t.Run("no cluster is no nodes", func(t *testing.T) {
		d := &minikubeDriver{name: "demo", rt: list("other")}

		got, err := d.Nodes(t.Context())
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("a failing list is an error", func(t *testing.T) {
		d := &minikubeDriver{name: "demo", rt: fakeRuntime{listByLabel: func(context.Context, string, string) ([]string, error) {
			return nil, errors.New("list failed")
		}}}

		_, err := d.Nodes(t.Context())
		require.Error(t, err)
	})

	t.Run("no runtime is an error", func(t *testing.T) {
		_, err := (&minikubeDriver{name: "demo"}).Nodes(t.Context())
		require.ErrorIs(t, err, ErrNoRuntime)
	})
}

// stubbedMinikube builds a driver whose minikube calls only record
// themselves, with a workspace and a cache under t.TempDir. A non-nil start
// replaces the recording start call.
// engineRuntime is a fakeRuntime that also runs engine commands, as the
// docker client does. It records each command, and fails it with err.
type engineRuntime struct {
	fakeRuntime

	commands []string
	err      error
}

func (e *engineRuntime) Output(_ context.Context, _ io.Reader, args ...string) (string, error) {
	e.commands = append(e.commands, strings.Join(args, " "))
	return "", e.err
}

// goneNodes hides the nodes that a delete removed from a runtime's listing,
// until a start brings them back. It is safe for the concurrent use of the
// seeding goroutine.
type goneNodes struct {
	mu   sync.Mutex
	gone map[string]bool
}

func (g *goneNodes) delete(name string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gone == nil {
		g.gone = map[string]bool{}
	}
	g.gone[name] = true
}

func (g *goneNodes) restore() {
	g.mu.Lock()
	defer g.mu.Unlock()
	clear(g.gone)
}

// list wraps a listByLabel so that it leaves out the deleted nodes.
func (g *goneNodes) list(listed func(context.Context, string, string) ([]string, error)) func(context.Context, string, string) ([]string, error) {
	if listed == nil {
		return nil
	}
	return func(ctx context.Context, key, value string) ([]string, error) {
		names, err := listed(ctx, key, value)
		g.mu.Lock()
		defer g.mu.Unlock()
		return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return g.gone[name] }), err
	}
}

// stubbedMinikube returns a driver whose minikube commands are stubbed. The
// runtime's node listing follows them: a delete removes the node it names,
// and a start restores every node, as the real commands do.
func stubbedMinikube(t *testing.T, rt driverRuntime, start func() error) (*minikubeDriver, *[]string) {
	t.Helper()
	root := t.TempDir()
	var calls []string
	var nodes goneNodes
	switch typed := rt.(type) {
	case fakeRuntime:
		typed.listByLabel = nodes.list(typed.listByLabel)
		rt = typed
	case rootlessRuntime:
		typed.listByLabel = nodes.list(typed.listByLabel)
		rt = typed
	case *engineRuntime:
		typed.listByLabel = nodes.list(typed.listByLabel)
	case *addressingRuntime:
		typed.listByLabel = nodes.list(typed.listByLabel)
	case nil:
	default:
		t.Fatalf("stubbedMinikube cannot track the nodes of a %T: add it to the switch", rt)
	}
	cli := newMockminikubeCLI(t)
	d := &minikubeDriver{
		name:       "demo",
		cfg:        config{Workers: map[string]map[string]any{"worker": {}}},
		kubeconfig: filepath.Join(root, "kubeconfig"),
		env:        plugin.Env{Workspace: filepath.Join(root, "ws"), Project: "proj"},
		rt:         rt,
		cli:        cli,
		cacheDir:   func() (string, error) { return filepath.Join(root, "cache"), nil },
	}
	cli.EXPECT().Delete(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, name, home string, _ bool, _ io.Writer) error {
			assert.Equal(t, d.home(), home)
			nodes.delete(name)
			calls = append(calls, "delete "+name)
			return nil
		}).Maybe()
	cli.EXPECT().Download(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, spec minikubecmd.StartSpec, _, _ io.Writer) error {
			calls = append(calls, "download "+spec.Name)
			return nil
		}).Maybe()
	cli.EXPECT().Start(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, spec minikubecmd.StartSpec, _, _ io.Writer) error {
			nodes.restore()
			if start != nil {
				return start()
			}
			assert.Equal(t, "demo", spec.Name)
			calls = append(calls, "start")
			return nil
		}).Maybe()
	return d, &calls
}

// downloadSpy is a minikubeCLI whose Download runs download, and whose other
// commands are those of the CLI it wraps.
type downloadSpy struct {
	minikubeCLI

	download func(spec minikubecmd.StartSpec) error
}

func (s downloadSpy) Download(_ context.Context, spec minikubecmd.StartSpec, _, _ io.Writer) error {
	return s.download(spec)
}

func TestMinikubeDriverCreateDownload(t *testing.T) {
	nodesRuntime := func() fakeRuntime {
		return fakeRuntime{
			listByLabel: func(context.Context, string, string) ([]string, error) { return []string{"demo", "demo-m02"}, nil },
		}
	}

	t.Run("the files come down first, by a profile and a home of their own", func(t *testing.T) {
		d, _ := stubbedMinikube(t, nodesRuntime(), nil)
		d.cfg.Minikube.KubernetesVersion = "v1.30.0"
		d.cfg.Minikube.BaseImage = "example.test/kicbase:v1"
		d.env.Engine = plugin.EnginePodman
		cache, err := d.cacheDir()
		require.NoError(t, err)
		var seen minikubecmd.StartSpec
		d.cli = downloadSpy{minikubeCLI: d.cli, download: func(spec minikubecmd.StartSpec) error {
			seen = spec
			target, linkErr := os.Readlink(filepath.Join(spec.Home, "cache"))
			require.NoError(t, linkErr, "the cache is shared, and nothing else")
			assert.Equal(t, cache, target)
			return nil
		}}

		_, err = d.Create(t.Context(), createSpec{Rootless: true}, &capture{})
		require.NoError(t, err)

		assert.Equal(t, "demo-download", seen.Name, "a profile that the start never sees")
		assert.NotEqual(t, d.home(), seen.Home)
		assert.Equal(t, "podman", seen.Driver)
		assert.Equal(t, "v1.30.0", seen.KubernetesVersion)
		assert.Equal(t, "example.test/kicbase:v1", seen.BaseImage)
		assert.True(t, seen.Rootless)
		assert.NoDirExists(t, filepath.Dir(seen.Home), "the profile that the download left is removed")
	})

	t.Run("the download holds the lock on the shared cache, and lets go after", func(t *testing.T) {
		d, _ := stubbedMinikube(t, nodesRuntime(), nil)
		cache, err := d.cacheDir()
		require.NoError(t, err)
		d.cli = downloadSpy{minikubeCLI: d.cli, download: func(minikubecmd.StartSpec) error {
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			_, lockErr := lockDownload(ctx, cache, func() {})
			require.ErrorIs(t, lockErr, context.DeadlineExceeded, "a second download must wait while this one runs")
			return nil
		}}

		_, err = d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)

		unlock, err := lockDownload(t.Context(), cache, func() { t.Error("the lock was not let go") })
		require.NoError(t, err)
		unlock()
	})

	t.Run("a failed download stops the create before it touches the old cluster", func(t *testing.T) {
		d, calls := stubbedMinikube(t, nodesRuntime(), nil)
		var home string
		d.cli = downloadSpy{minikubeCLI: d.cli, download: func(spec minikubecmd.StartSpec) error {
			home = spec.Home
			return errors.New("exit status 80")
		}}

		_, err := d.Create(t.Context(), createSpec{}, &capture{})

		require.ErrorContains(t, err, "download the files")
		assert.Empty(t, *calls, "no delete and no start")
		assert.NoDirExists(t, filepath.Dir(home), "a failed download leaves no profile behind")
	})

	t.Run("a cancelled download leaves no profile behind", func(t *testing.T) {
		d, _ := stubbedMinikube(t, nodesRuntime(), nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var home string
		d.cli = downloadSpy{minikubeCLI: d.cli, download: func(spec minikubecmd.StartSpec) error {
			home = spec.Home
			cancel()
			return ctx.Err()
		}}

		_, err := d.Create(ctx, createSpec{}, &capture{})

		require.ErrorIs(t, err, context.Canceled)
		assert.NoDirExists(t, filepath.Dir(home))
	})

	t.Run("the profile of an earlier download that was killed is not met again", func(t *testing.T) {
		d, _ := stubbedMinikube(t, nodesRuntime(), nil)
		stale := filepath.Join(d.downloadHome(), "profiles", "demo-download")
		require.NoError(t, os.MkdirAll(stale, 0o750))
		d.cli = downloadSpy{minikubeCLI: d.cli, download: func(minikubecmd.StartSpec) error {
			assert.NoDirExists(t, stale, "the download starts from a home with no profile")
			return nil
		}}

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)
	})

	t.Run("a step that is named like a download does not share the home of one", func(t *testing.T) {
		d, _ := stubbedMinikube(t, nodesRuntime(), nil)
		other := *d
		other.name = d.name + downloadSuffix

		assert.NotEqual(t, d.downloadHome(), other.home(), "the cluster of a step named demo-download has its own home")
		assert.NotEqual(t, filepath.Dir(d.downloadHome()), filepath.Dir(other.home()))
	})

	t.Run("docker is never rootless for the download", func(t *testing.T) {
		d, _ := stubbedMinikube(t, nodesRuntime(), nil)
		var seen minikubecmd.StartSpec
		d.cli = downloadSpy{minikubeCLI: d.cli, download: func(spec minikubecmd.StartSpec) error {
			seen = spec
			return nil
		}}

		_, err := d.Create(t.Context(), createSpec{Rootless: true}, &capture{})
		require.NoError(t, err)

		assert.Equal(t, "docker", seen.Driver)
		assert.False(t, seen.Rootless, "docker has no rootless mode in minikube")
	})
}

func TestMinikubeDriverCreate(t *testing.T) {
	nodesRuntime := func(exec func(context.Context, string, ...string) (string, error)) fakeRuntime {
		return fakeRuntime{
			exec:        exec,
			listByLabel: func(context.Context, string, string) ([]string, error) { return []string{"demo", "demo-m02"}, nil },
		}
	}

	t.Run("removes the old cluster, then starts a new one", func(t *testing.T) {
		d, calls := stubbedMinikube(t, nodesRuntime(nil), nil)

		nodes, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)
		assert.Equal(t, []string{"demo", "demo-m02"}, nodes)
		assert.Equal(t, []string{"download demo-download", "delete demo", "delete demo-m02", "start"}, *calls,
			"the fake runtime reports the nodes before and after the start")
	})

	t.Run("docker gets an IPv4-only network before the cluster starts", func(t *testing.T) {
		var order []string
		rt := nodesRuntime(nil)
		rt.networkCreate = func(_ context.Context, name string, opts container.NetworkOptions) error {
			order = append(order, "network "+name)
			assert.Equal(t, map[string]string{container.LabelProject: "proj"}, opts.Labels)
			return nil
		}
		d, _ := stubbedMinikube(t, rt, func() error {
			order = append(order, "start")
			return nil
		})

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)
		assert.Equal(t, []string{"network kevin-minikube-demo", "start"}, order)
	})

	t.Run("podman gets the network that it names after the profile, with a lower route priority", func(t *testing.T) {
		var order []string
		rt := nodesRuntime(nil)
		rt.networkCreate = func(_ context.Context, name string, opts container.NetworkOptions) error {
			order = append(order, "network "+name)
			assert.Equal(t, container.NetworkOptions{
				Labels:      map[string]string{container.LabelProject: "proj"},
				RouteMetric: clusterRouteMetric,
			}, opts, "a relay that joins keeps its default route on the project network")
			return nil
		}
		d, _ := stubbedMinikube(t, rt, func() error { order = append(order, "start"); return nil })
		d.env.Engine = plugin.EnginePodman

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)
		assert.Equal(t, []string{"network demo", "start"}, order)
	})

	t.Run("docker leaves the route metric alone", func(t *testing.T) {
		rt := nodesRuntime(nil)
		rt.networkCreate = func(_ context.Context, _ string, opts container.NetworkOptions) error {
			assert.Zero(t, opts.RouteMetric)
			return nil
		}
		d, _ := stubbedMinikube(t, rt, nil)

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)
	})

	t.Run("every node gets the cpus limit from the engine", func(t *testing.T) {
		rt := &engineRuntime{fakeRuntime: nodesRuntime(nil)}
		d, _ := stubbedMinikube(t, rt, nil)
		d.cfg.Minikube.CPUs = 2

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)
		assert.Equal(t, []string{"update --cpus 2 demo", "update --cpus 2 demo-m02"}, rt.commands)
	})

	t.Run("no cpus limit runs no engine command", func(t *testing.T) {
		rt := &engineRuntime{fakeRuntime: nodesRuntime(nil)}
		d, _ := stubbedMinikube(t, rt, nil)

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)
		assert.Empty(t, rt.commands)
	})

	t.Run("an engine that refuses the limit leaves the cluster running", func(t *testing.T) {
		rt := &engineRuntime{fakeRuntime: nodesRuntime(nil), err: errors.New("update refused")}
		d, _ := stubbedMinikube(t, rt, nil)
		d.cfg.Minikube.CPUs = 2
		out := &capture{}

		nodes, err := d.Create(t.Context(), createSpec{}, out)
		require.NoError(t, err)
		assert.Equal(t, []string{"demo", "demo-m02"}, nodes)
		assert.Contains(t, strings.Join(out.stderr, "\n"), "update refused")
	})

	t.Run("the proxy reaches containerd only when there is one", func(t *testing.T) {
		var dropIns int
		rt := nodesRuntime(nil)
		rt.execInput = func(_ context.Context, _ string, _ io.Reader, args ...string) (string, error) {
			if len(args) > 1 && args[1] == containerdProxyDropIn {
				dropIns++
			}
			return "", nil
		}

		d, _ := stubbedMinikube(t, rt, nil)
		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)
		assert.Zero(t, dropIns)

		d.cfg.Proxy = true
		d.env.ProxyEnv = map[string]string{"HTTP_PROXY": "http://kevin:8080"}
		_, err = d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)
		assert.Equal(t, 2, dropIns, "one drop-in per node")
	})

	t.Run("the certificate is written only with trust_ca", func(t *testing.T) {
		var seen bool
		var cert string
		d, _ := stubbedMinikube(t, nodesRuntime(nil), func() error {
			_, err := os.Stat(cert)
			seen = err == nil
			return nil
		})
		d.env.CAPath = filepath.Join(t.TempDir(), "ca.pem")
		require.NoError(t, os.WriteFile(d.env.CAPath, []byte(testCAPEM), 0o600))
		cert = filepath.Join(d.home(), "certs", "kevin-root.pem")

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)
		assert.False(t, seen)

		d.cfg.TrustCA = true
		_, err = d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)
		assert.True(t, seen, "the certificate is in place before minikube starts")
		got, err := os.ReadFile(cert)
		require.NoError(t, err)
		assert.Equal(t, testCAPEM, string(got))
	})

	t.Run("the cache is linked in the home", func(t *testing.T) {
		var target string
		var d *minikubeDriver
		d, _ = stubbedMinikube(t, nodesRuntime(nil), func() error {
			var err error
			target, err = os.Readlink(filepath.Join(d.home(), "cache"))
			return err
		})

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)
		cache, err := d.cacheDir()
		require.NoError(t, err)
		assert.Equal(t, cache, target)
	})

	t.Run("no runtime is an error", func(t *testing.T) {
		d, _ := stubbedMinikube(t, nil, nil)
		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.ErrorIs(t, err, ErrNoRuntime)
	})

	t.Run("a failure removes the cluster", func(t *testing.T) {
		d, calls := stubbedMinikube(t, fakeRuntime{}, func() error { return errors.New("start failed") })

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.Error(t, err)
		assert.Equal(t, []string{"download demo-download", "delete demo", "delete demo"}, *calls)
	})

	t.Run("retain keeps the cluster after a failure", func(t *testing.T) {
		d, calls := stubbedMinikube(t, fakeRuntime{}, func() error { return errors.New("start failed") })
		d.cfg.Retain = true

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.Error(t, err)
		assert.Equal(t, []string{"download demo-download", "delete demo"}, *calls)
	})

	t.Run("a stale node that survives its delete stops the create", func(t *testing.T) {
		d, calls := stubbedMinikube(t, nil, nil)
		d.rt = fakeRuntime{listByLabel: func(context.Context, string, string) ([]string, error) { return []string{"demo"}, nil }}

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.ErrorIs(t, err, ErrNodesRemain)
		assert.NotContains(t, *calls, "start")
	})

	t.Run("a stale network that stays in use stops the create", func(t *testing.T) {
		rt := fakeRuntime{networkRemove: func(context.Context, string) error { return container.ErrNetworkInUse }}
		d, calls := stubbedMinikube(t, rt, nil)

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.ErrorIs(t, err, container.ErrNetworkInUse)
		assert.NotContains(t, *calls, "start")
	})

	t.Run("a cluster with no nodes is an error", func(t *testing.T) {
		d, _ := stubbedMinikube(t, fakeRuntime{}, nil)

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.ErrorIs(t, err, ErrNoNodes)
	})
}

func TestMinikubeDriverDelete(t *testing.T) {
	t.Run("deletes workers that outlive the cluster, and the network and state", func(t *testing.T) {
		var network string
		rt := fakeRuntime{
			listByLabel: func(context.Context, string, string) ([]string, error) {
				return []string{"demo-m02", "demo-m03", "other"}, nil
			},
			networkRemove: func(_ context.Context, name string) error {
				network = name
				return nil
			},
		}
		d, calls := stubbedMinikube(t, rt, nil)
		cache, err := d.cacheDir()
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(cache, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(cache, "kept"), nil, 0o600))

		require.NoError(t, d.Delete(t.Context(), &capture{}))

		assert.Equal(t, []string{"delete demo", "delete demo-m02", "delete demo-m03"}, *calls)
		assert.Equal(t, "kevin-minikube-demo", network)
		assert.NoDirExists(t, filepath.Dir(d.home()))
		assert.FileExists(t, filepath.Join(cache, "kept"), "the shared cache is left alone")
	})

	t.Run("nodes that survive the delete are an error that names them", func(t *testing.T) {
		rt := fakeRuntime{listByLabel: func(context.Context, string, string) ([]string, error) {
			return []string{"demo", "demo-m02"}, nil
		}}
		d, _ := stubbedMinikube(t, nil, nil)
		d.rt = rt

		err := d.Delete(t.Context(), &capture{})
		require.ErrorIs(t, err, ErrNodesRemain)
		assert.Contains(t, err.Error(), "demo, demo-m02")
	})

	t.Run("an engine that cannot say whether it is rootless stops the delete", func(t *testing.T) {
		d, calls := stubbedMinikube(t, rootlessRuntime{err: errors.New("info failed")}, nil)
		d.env.Engine = plugin.EnginePodman

		require.Error(t, d.Delete(t.Context(), &capture{}))
		assert.Empty(t, *calls, "minikube is not run against a guessed mode")
	})

	t.Run("a network still in use is an error", func(t *testing.T) {
		rt := fakeRuntime{networkRemove: func(context.Context, string) error { return container.ErrNetworkInUse }}
		d, _ := stubbedMinikube(t, rt, nil)

		err := d.Delete(t.Context(), &capture{})
		require.ErrorIs(t, err, container.ErrNetworkInUse)
		assert.DirExists(t, filepath.Dir(d.home()), "the state stays while the network does")
	})

	t.Run("a rootless podman engine reaches every delete", func(t *testing.T) {
		var workerGone bool
		rt := rootlessRuntime{rootless: true, fakeRuntime: fakeRuntime{
			listByLabel: func(context.Context, string, string) ([]string, error) {
				if workerGone {
					return nil, nil
				}
				return []string{"demo-m02"}, nil
			},
		}}
		d, _ := stubbedMinikube(t, rt, nil)
		d.env.Engine = plugin.EnginePodman
		cli := newMockminikubeCLI(t)
		cli.EXPECT().Delete(mock.Anything, "demo", mock.Anything, true, mock.Anything).Return(nil)
		cli.EXPECT().Delete(mock.Anything, "demo-m02", mock.Anything, true, mock.Anything).
			RunAndReturn(func(context.Context, string, string, bool, io.Writer) error {
				workerGone = true
				return nil
			})
		d.cli = cli

		require.NoError(t, d.Delete(t.Context(), &capture{}))
	})

	t.Run("a rootless docker engine is not rootless for minikube", func(t *testing.T) {
		d, _ := stubbedMinikube(t, rootlessRuntime{rootless: true}, nil)
		cli := newMockminikubeCLI(t)
		cli.EXPECT().Delete(mock.Anything, "demo", mock.Anything, false, mock.Anything).Return(nil)
		d.cli = cli

		require.NoError(t, d.Delete(t.Context(), &capture{}))
	})

	t.Run("without a runtime it leaves the network", func(t *testing.T) {
		d, calls := stubbedMinikube(t, nil, nil)

		require.NoError(t, d.Delete(t.Context(), &capture{}))
		assert.Equal(t, []string{"delete demo"}, *calls)
	})

	t.Run("a failing delete is an error", func(t *testing.T) {
		cli := newMockminikubeCLI(t)
		cli.EXPECT().Delete(mock.Anything, "demo", mock.Anything, mock.Anything, mock.Anything).Return(errors.New("delete failed"))
		d, _ := stubbedMinikube(t, nil, nil)
		d.cli = cli

		require.Error(t, d.Delete(t.Context(), &capture{}))
	})
}

func TestMinikubeDriverKubectl(t *testing.T) {
	t.Run("runs the node's kubectl in the control plane", func(t *testing.T) {
		var gotNode string
		var gotArgs []string
		d := &minikubeDriver{name: "demo", rt: fakeRuntime{exec: func(_ context.Context, container string, args ...string) (string, error) {
			gotNode, gotArgs = container, args
			return "ok", nil
		}}}

		got, err := d.Kubectl(t.Context(), "get", "nodes")
		require.NoError(t, err)
		assert.Equal(t, "ok", got)
		assert.Equal(t, "demo", gotNode)
		assert.Equal(t, []string{
			"sh", "-c",
			`unset HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy; ` +
				`exec /var/lib/minikube/binaries/*/kubectl --kubeconfig /etc/kubernetes/admin.conf "$@"`,
			"kubectl", "get", "nodes",
		}, gotArgs)
	})

	t.Run("feeds stdin to kubectl", func(t *testing.T) {
		var gotStdin string
		d := &minikubeDriver{name: "demo", rt: fakeRuntime{execInput: func(_ context.Context, _ string, stdin io.Reader, _ ...string) (string, error) {
			b, err := io.ReadAll(stdin)
			gotStdin = string(b)
			return "", err
		}}}

		_, err := d.KubectlInput(t.Context(), strings.NewReader("manifest"), "apply", "-f", "-")
		require.NoError(t, err)
		assert.Equal(t, "manifest", gotStdin)
	})

	t.Run("no runtime is an error", func(t *testing.T) {
		d := &minikubeDriver{name: "demo"}
		_, err := d.Kubectl(t.Context(), "get", "nodes")
		require.ErrorIs(t, err, ErrNoRuntime)
		_, err = d.KubectlInput(t.Context(), strings.NewReader(""), "apply")
		require.ErrorIs(t, err, ErrNoRuntime)
	})
}

func TestMinikubeDriverLabelNodes(t *testing.T) {
	t.Run("labels the control plane and each worker by node name", func(t *testing.T) {
		var got [][]string
		d := &minikubeDriver{
			name: "demo",
			cfg:  config{Workers: map[string]map[string]any{"b": {}, "a": {}}},
			rt: fakeRuntime{exec: func(_ context.Context, container string, args ...string) (string, error) {
				assert.Equal(t, "demo", container)
				got = append(got, args[4:])
				return "", nil
			}},
		}

		require.NoError(t, d.LabelNodes(t.Context()))
		assert.Equal(t, [][]string{
			{"label", "node", "demo", "kevin.node=control-plane", "--overwrite"},
			{"label", "node", "demo-m02", "kevin.node=a", "--overwrite"},
			{"label", "node", "demo-m03", "kevin.node=b", "--overwrite"},
		}, got)
	})

	t.Run("a failing label is an error", func(t *testing.T) {
		d := &minikubeDriver{name: "demo", rt: fakeRuntime{exec: func(context.Context, string, ...string) (string, error) {
			return "", errors.New("exec failed")
		}}}

		require.Error(t, d.LabelNodes(t.Context()))
	})
}

func TestMinikubeDriverLoadImage(t *testing.T) {
	t.Run("loads the archive into the cluster", func(t *testing.T) {
		cli := newMockminikubeCLI(t)
		cli.EXPECT().ImageLoad(mock.Anything, "demo", "/ws/minikube/demo/.minikube", "/tmp/relay.tar", false, mock.Anything).Return(nil)
		d := &minikubeDriver{name: "demo", env: plugin.Env{Workspace: "/ws"}, cli: cli}

		require.NoError(t, d.LoadImage(t.Context(), "/tmp/relay.tar", &capture{}))
	})

	t.Run("a rootless podman engine reaches the load", func(t *testing.T) {
		cli := newMockminikubeCLI(t)
		cli.EXPECT().ImageLoad(mock.Anything, "demo", mock.Anything, "/tmp/relay.tar", true, mock.Anything).Return(nil)
		d := &minikubeDriver{
			name: "demo", env: plugin.Env{Workspace: "/ws", Engine: plugin.EnginePodman},
			rt: rootlessRuntime{rootless: true}, cli: cli,
		}

		require.NoError(t, d.LoadImage(t.Context(), "/tmp/relay.tar", &capture{}))
	})

	t.Run("a failing load is an error", func(t *testing.T) {
		cli := newMockminikubeCLI(t)
		cli.EXPECT().ImageLoad(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(errors.New("load failed"))
		d := &minikubeDriver{name: "demo", cli: cli}

		require.Error(t, d.LoadImage(t.Context(), "/tmp/relay.tar", &capture{}))
	})
}
