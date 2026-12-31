package kubernetes

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/command"
	kindcmd "github.com/kevin-env/kevin/internal/command/kind"
	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/container/docker"
	"github.com/kevin-env/kevin/internal/relay/cluster"
	"github.com/kevin-env/kevin/plugin"
)

// dockerClient inspects docker resources directly in tests - every test
// here runs against the default (docker) engine.
var dockerClient = docker.Client{}

// capture records what a step logs, as a fake plugin.Emitter.
type capture struct {
	stdout []string
	stderr []string
	owned  []plugin.Ownership
}

func (c *capture) Log(stream, text string) {
	if stream == "stderr" {
		c.stderr = append(c.stderr, text)
		return
	}
	c.stdout = append(c.stdout, text)
}

func (c *capture) Progress(string, int64, int64) {}

func (c *capture) Own(entry plugin.Ownership) { c.owned = append(c.owned, entry) }

// fakeRuntime is a hand-written container engine double. It lets a test drive the
// kubectl-over-Exec orchestration in capture.go, coredns.go, and trustca.go
// without a live docker daemon or kind cluster.
type fakeRuntime struct {
	exec      func(ctx context.Context, container string, args ...string) (string, error)
	execInput func(ctx context.Context, container string, stdin io.Reader, args ...string) (string, error)
	inspect   func(ctx context.Context, container string) (container.Container, error)
	run       func(ctx context.Context, spec container.RunSpec) (string, error)
	remove    func(ctx context.Context, name string) error
	save      func(ctx context.Context, image string) (io.ReadCloser, error)

	listByLabel func(ctx context.Context, key, value string) ([]string, error)

	networkConnect func(ctx context.Context, network, container string) error
	networkCreate  func(ctx context.Context, name string, opts container.NetworkOptions) error
	networkRemove  func(ctx context.Context, name string) error
}

var (
	_ driverRuntime = fakeRuntime{}
	_ relayRuntime  = fakeRuntime{}
)

func (f fakeRuntime) Exec(ctx context.Context, container string, args ...string) (string, error) {
	if f.exec == nil {
		return "", nil
	}
	return f.exec(ctx, container, args...)
}

func (f fakeRuntime) ExecInput(ctx context.Context, container string, stdin io.Reader, args ...string) (string, error) {
	if f.execInput == nil {
		return "", nil
	}
	return f.execInput(ctx, container, stdin, args...)
}

func (f fakeRuntime) Inspect(ctx context.Context, name string) (container.Container, error) {
	if f.inspect == nil {
		return container.Container{}, nil
	}
	return f.inspect(ctx, name)
}

func (f fakeRuntime) Run(ctx context.Context, spec container.RunSpec) (string, error) {
	if f.run == nil {
		return "", nil
	}
	return f.run(ctx, spec)
}

func (f fakeRuntime) Remove(ctx context.Context, name string) error {
	if f.remove == nil {
		return nil
	}
	return f.remove(ctx, name)
}

func (fakeRuntime) Build(context.Context, container.BuildSpec, io.Writer) error { return nil }

func (fakeRuntime) ImageID(context.Context, string) (string, error) { return "sha256:img", nil }

func (f fakeRuntime) Save(ctx context.Context, image string) (io.ReadCloser, error) {
	if f.save == nil {
		return io.NopCloser(strings.NewReader("")), nil
	}
	return f.save(ctx, image)
}

func (f fakeRuntime) NetworkCreate(ctx context.Context, name string, opts container.NetworkOptions) error {
	if f.networkCreate == nil {
		return nil
	}
	return f.networkCreate(ctx, name, opts)
}

func (f fakeRuntime) NetworkRemove(ctx context.Context, name string) error {
	if f.networkRemove == nil {
		return nil
	}
	return f.networkRemove(ctx, name)
}

func (f fakeRuntime) NetworkConnect(ctx context.Context, network, container string) error {
	if f.networkConnect == nil {
		return nil
	}
	return f.networkConnect(ctx, network, container)
}

func (fakeRuntime) NetworkGateway(context.Context, string) (container.Gateway, error) {
	return container.Gateway{}, nil
}

func (f fakeRuntime) ListByLabel(ctx context.Context, key, value string) ([]string, error) {
	if f.listByLabel == nil {
		return nil, nil
	}
	return f.listByLabel(ctx, key, value)
}

// fakeDriver is a hand-written driver double. Each nil func field does
// nothing and succeeds.
type fakeDriver struct {
	kubectl      func(ctx context.Context, args ...string) (string, error)
	kubectlInput func(ctx context.Context, stdin io.Reader, args ...string) (string, error)
	pointDNS     func(ctx context.Context, nodes []string, relay string) error
	trustCA      func(ctx context.Context, nodes []string, caPEM string) error
	loadImage    func(ctx context.Context, path string) error
	labelNodes   func(ctx context.Context) error
	refresh      func(ctx context.Context) error
	nodes        func(ctx context.Context) ([]string, error)
	fingerprint  func(spec createSpec) (string, error)
	create       func(ctx context.Context, spec createSpec) ([]string, error)
	delete       func(ctx context.Context) error
}

var _ driver = fakeDriver{}

func (f fakeDriver) Nodes(ctx context.Context) ([]string, error) {
	if f.nodes == nil {
		return nil, nil
	}
	return f.nodes(ctx)
}

func (f fakeDriver) Fingerprint(spec createSpec) (string, error) {
	if f.fingerprint == nil {
		return "fake", nil
	}
	return f.fingerprint(spec)
}

func (f fakeDriver) Create(ctx context.Context, spec createSpec, _ plugin.Emitter) ([]string, error) {
	if f.create == nil {
		return nil, nil
	}
	return f.create(ctx, spec)
}

func (f fakeDriver) Delete(ctx context.Context, _ plugin.Emitter) error {
	if f.delete == nil {
		return nil
	}
	return f.delete(ctx)
}

func (fakeDriver) Context() string { return "fake-context" }

func (fakeDriver) ControlPlane() string { return "demo-cluster-control-plane" }

func (f fakeDriver) Kubectl(ctx context.Context, args ...string) (string, error) {
	if f.kubectl == nil {
		return "", nil
	}
	return f.kubectl(ctx, args...)
}

func (f fakeDriver) KubectlInput(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	if f.kubectlInput == nil {
		return "", nil
	}
	return f.kubectlInput(ctx, stdin, args...)
}

func (f fakeDriver) RefreshAccess(ctx context.Context) error {
	if f.refresh == nil {
		return nil
	}
	return f.refresh(ctx)
}

func (f fakeDriver) LabelNodes(ctx context.Context) error {
	if f.labelNodes == nil {
		return nil
	}
	return f.labelNodes(ctx)
}

func (f fakeDriver) TrustCA(ctx context.Context, nodes []string, caPEM string, _ plugin.Emitter) error {
	if f.trustCA == nil {
		return nil
	}
	return f.trustCA(ctx, nodes, caPEM)
}

func (f fakeDriver) PointDNSAtRelay(ctx context.Context, nodes []string, relay string) error {
	if f.pointDNS == nil {
		return nil
	}
	return f.pointDNS(ctx, nodes, relay)
}

func (f fakeDriver) LoadImage(ctx context.Context, path string, _ plugin.Emitter) error {
	if f.loadImage == nil {
		return nil
	}
	return f.loadImage(ctx, path)
}

func TestSchemaCarriesTheEmbeddedSchema(t *testing.T) {
	schema := schema

	assert.Contains(t, string(schema), "#Config")
	assert.Contains(t, string(schema), "workers")
}

func TestStep(t *testing.T) {
	assert.Equal(t, plugin.StepKindResource, New().Kind())
	assert.Equal(t, plugin.StepKindResource, Step{}.Kind())
	assert.True(t, Step{}.Idempotent(), "Up always removes a stale cluster before creating a fresh one")
}

func TestPrepare(t *testing.T) {
	tests := []struct {
		name    string
		with    string
		want    []string
		wantKey string
	}{
		{
			name: "reports the egress hosts of the with block", with: `{"driver":"kind","egress":["registry.example.com","*.example.com"]}`,
			want: []string{"registry.example.com", "*.example.com"}, wantKey: "kubernetes/cluster/kind/demo-setup-cluster",
		},
		{name: "a with block with no egress reports none", with: `{"driver":"k3d"}`, wantKey: "kubernetes/cluster/k3d/demo-setup-cluster"},
		{name: "a pinned name is the key", with: `{"driver":"minikube","name":"mine"}`, wantKey: "kubernetes/cluster/minikube/mine"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := typed(Step{}).Prepare(t.Context(), &plugin.UpRequest{
				Step: "cluster", Type: "x", Config: []byte(tt.with),
				Env: plugin.Env{Project: "demo", Scope: plugin.ScopeSetup},
			})

			require.NoError(t, err)
			assert.Equal(t, tt.want, got.EgressAllow)
			assert.Equal(t, []string{tt.wantKey}, got.OwnershipKeys)
		})
	}
}

func TestUpReportsABadWait(t *testing.T) {
	_, err := typed(Step{}).Up(t.Context(), &plugin.UpRequest{
		Step:   "cluster",
		Config: []byte(`{"wait":"soon"}`),
	}, &capture{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "wait")
}

func TestFinishClusterSetup(t *testing.T) {
	nodes := []string{"demo-cluster-control-plane"}

	happyDriver := fakeDriver{kubectl: func(_ context.Context, args ...string) (string, error) {
		switch {
		case slices.Contains(args, "kubeadm-config"):
			return clusterConfigurationFixture, nil
		case slices.Contains(args, "get") && slices.Contains(args, "coredns"):
			return ".:53 {\n    forward . 8.8.8.8\n}\n", nil
		}
		return "", nil
	}}
	happyRT := fakeRuntime{inspect: func(_ context.Context, name string) (container.Container, error) {
		return container.Container{ID: name + "-id", NetnsPath: "/proc/1/ns/net"}, nil
	}}

	t.Run("with every opt-out set, does nothing", func(t *testing.T) {
		got, err := finishClusterSetup(t.Context(), fakeRuntime{}, fakeDriver{}, config{},
			plugin.Env{}, nodes, cluster.ForwarderSpec{}, &capture{})
		require.NoError(t, err)
		assert.Nil(t, got.Exposed)
		assert.Nil(t, got.Containers)
	})

	t.Run("propagates a trust CA failure", func(t *testing.T) {
		env := plugin.Env{CAPath: filepath.Join(t.TempDir(), "missing.pem")}
		_, err := finishClusterSetup(t.Context(), happyRT, happyDriver, config{TrustCA: true}, env, nodes, cluster.ForwarderSpec{}, &capture{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read the kevin root certificate")
	})

	t.Run("propagates a coredns patch failure", func(t *testing.T) {
		env := plugin.Env{Domain: "kevin.home", Relay: "10.244.0.5:53"}
		drv := fakeDriver{kubectl: func(context.Context, ...string) (string, error) {
			return "", errors.New("exec failed")
		}}
		_, err := finishClusterSetup(t.Context(), fakeRuntime{}, drv, config{CoreDNS: true}, env, nodes, cluster.ForwarderSpec{}, &capture{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read the coredns Corefile")
	})

	t.Run("propagates a capture inspect failure", func(t *testing.T) {
		env := plugin.Env{Relay: "10.244.0.5:53"}
		rt := fakeRuntime{inspect: func(context.Context, string) (container.Container, error) {
			return container.Container{}, errors.New("no such container")
		}}
		_, err := finishClusterSetup(t.Context(), rt, happyDriver, config{}, env, nodes, cluster.ForwarderSpec{}, &capture{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "inspect")
	})

	t.Run("propagates a relay failure", func(t *testing.T) {
		drv := fakeDriver{loadImage: func(context.Context, string) error { return errors.New("load failed") }}
		_, err := finishClusterSetup(t.Context(), fakeRuntime{}, drv, config{Relay: true}, plugin.Env{}, nodes, cluster.ForwarderSpec{}, &capture{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "load the relay image")
	})

	t.Run("assembles containers when capture is on and no relay is wanted", func(t *testing.T) {
		env := plugin.Env{Relay: "10.244.0.5:53"}
		got, err := finishClusterSetup(t.Context(), happyRT, happyDriver, config{}, env, nodes, cluster.ForwarderSpec{}, &capture{})
		require.NoError(t, err)
		assert.Nil(t, got.Exposed)
		require.Len(t, got.Containers, 1)
	})
}

func TestClusterOutputs(t *testing.T) {
	got := clusterOutputs(fakeDriver{}, "demo-cluster", "/workspace/kubeconfig/demo-cluster", []string{"demo-cluster-control-plane", "demo-cluster-worker"})

	assert.Equal(t, map[string]string{
		"name":       "demo-cluster",
		"kubeconfig": "/workspace/kubeconfig/demo-cluster",
		"context":    "fake-context",
		"nodes":      "demo-cluster-control-plane,demo-cluster-worker",
	}, got)
}

func TestExport(t *testing.T) {
	t.Run("reports broken JSON", func(t *testing.T) {
		_, err := typed(Step{}).Export(t.Context(), &plugin.ExportRequest{Config: []byte(`{`)})
		require.Error(t, err)
	})

	t.Run("no kubeconfig yet still names where it belongs", func(t *testing.T) {
		ws := t.TempDir()
		res, err := export(t.Context(), config{Driver: driverKind}, &plugin.ExportRequest{
			Step: "cluster",
			Env:  plugin.Env{Project: "demo", Scope: plugin.ScopeSetup, Workspace: ws},
		}, fakeRuntime{})
		require.NoError(t, err)
		assert.Equal(t, plugin.String(filepath.Join(ws, "kubeconfig", "demo-setup-cluster")), res.Out["kubeconfig"])
	})
}

func TestDownReportsBadConfig(t *testing.T) {
	err := typed(Step{}).Down(t.Context(), &plugin.DownRequest{Config: []byte(`{`)}, &capture{})
	require.Error(t, err)
}

func TestExportContainers(t *testing.T) {
	t.Run("a cluster that no longer exists fails open", func(t *testing.T) {
		assert.Nil(t, exportContainers(t.Context(), fakeRuntime{}, fakeDriver{}))
	})
}

func TestNewDriver(t *testing.T) {
	t.Run("kind", func(t *testing.T) {
		drv, err := newDriver(config{Driver: "kind"}, plugin.Env{}, "demo-cluster", "/kubeconfig", nil)
		require.NoError(t, err)
		assert.IsType(t, &kindDriver{}, drv)
	})

	t.Run("k3d", func(t *testing.T) {
		drv, err := newDriver(config{Driver: "k3d"}, plugin.Env{}, "demo-cluster", "/kubeconfig", nil)
		require.NoError(t, err)
		assert.IsType(t, &k3dDriver{}, drv)
	})

	t.Run("minikube", func(t *testing.T) {
		drv, err := newDriver(config{Driver: "minikube"}, plugin.Env{}, "demo-cluster", "/kubeconfig", nil)
		require.NoError(t, err)
		assert.IsType(t, &minikubeDriver{}, drv)
	})

	t.Run("a k3d driver that is misconfigured is an error", func(t *testing.T) {
		_, err := newDriver(config{Driver: "k3d", Workers: map[string]map[string]any{"a": {"x": 1}}},
			plugin.Env{}, "demo-cluster", "/kubeconfig", nil)
		require.ErrorIs(t, err, ErrK3dWorkerSettings)
	})

	t.Run("an unknown driver is an error", func(t *testing.T) {
		_, err := newDriver(config{Driver: "bogus"}, plugin.Env{}, "demo-cluster", "/kubeconfig", nil)
		require.ErrorIs(t, err, ErrUnknownDriver)
	})

	t.Run("no driver is an error", func(t *testing.T) {
		_, err := newDriver(config{}, plugin.Env{}, "demo-cluster", "/kubeconfig", nil)
		require.ErrorIs(t, err, ErrUnknownDriver)
	})
}

// requireDocker skips a test when the docker daemon does not answer.
func requireDocker(t *testing.T) {
	t.Helper()
	if err := dockerClient.Available(t.Context()); err != nil {
		t.Skip("docker is unavailable:", err)
	}
}

// requireKind skips a test when the kind binary does not answer.
func requireKind(t *testing.T) {
	t.Helper()
	if err := kindcmd.New(command.Default).Available(t.Context()); err != nil {
		t.Skip("kind is unavailable:", err)
	}
}

// countingDriver is a fakeDriver that also says how many nodes it wants.
type countingDriver struct {
	fakeDriver

	want int
}

func (d countingDriver) NodeCount() int { return d.want }

// nodeRuntime is an engine whose node containers have the ID "id-<node>" and
// run unless stopped names them. err fails every inspection.
func nodeRuntime(err error, stopped ...string) fakeRuntime {
	return fakeRuntime{inspect: func(_ context.Context, node string) (container.Container, error) {
		return container.Container{ID: "id-" + node, Running: !slices.Contains(stopped, node)}, err
	}}
}

// testRef is the cluster "demo-cluster" with a record of held entries.
func testRef(held ...plugin.Ownership) clusterRef {
	return clusterRef{Name: "demo-cluster", Key: "kubernetes/cluster/kind/demo-cluster", Held: held}
}

// madeFrom is the entry of a created cluster with nodes, from settings that
// have fingerprint. An empty fingerprint records none.
func madeFrom(fingerprint string, nodes ...string) plugin.Ownership {
	ids := make([]string, len(nodes))
	for i, node := range nodes {
		ids[i] = "id-" + node
	}
	if fingerprint == "" {
		return plugin.Ownership{Key: testRef().Key, Identity: ids, State: plugin.OwnershipStateCreated}
	}
	return testRef().created(ids, fingerprintValue(fingerprint))
}

// unfinished is the entry that is reported before a create.
func unfinished() plugin.Ownership { return testRef().creating() }

func TestReuseOrCreateCluster(t *testing.T) {
	existing := []string{"demo-cluster-control-plane"}
	created := []string{"demo-cluster-control-plane", "demo-cluster-worker"}

	// driverWith builds a driver whose live cluster has nodes, and whose
	// Create records that it ran.
	driverWith := func(nodes []string, ran *bool) fakeDriver {
		return fakeDriver{
			nodes: func(context.Context) ([]string, error) { return nodes, nil },
			create: func(context.Context, createSpec) ([]string, error) {
				*ran = true
				return created, nil
			},
		}
	}

	t.Run("reuses a cluster that was recorded with the same settings", func(t *testing.T) {
		var ran bool
		out := &capture{}
		ref := testRef(madeFrom("fake", existing...))

		got, err := reuseOrCreateCluster(t.Context(), nodeRuntime(nil), driverWith(existing, &ran), ref, createSpec{}, false, out)

		require.NoError(t, err)
		assert.Equal(t, acquired{Nodes: existing, Owned: madeFrom("fake", existing...)}, got)
		assert.False(t, ran, "an unchanged cluster must not be recreated")
		assert.Contains(t, strings.Join(out.stdout, "\n"), "reusing cluster demo-cluster")
	})

	t.Run("a failing inspection is an error and changes nothing", func(t *testing.T) {
		errInspect := errors.New("inspect failed")
		var ran bool
		drv := driverWith(created, &ran)
		drv.delete = func(context.Context) error { assert.Fail(t, "nothing may be deleted"); return nil }
		out := &capture{}

		got, err := reuseOrCreateCluster(t.Context(), nodeRuntime(errInspect), drv, testRef(madeFrom("fake", created...)), createSpec{}, false, out)

		require.ErrorIs(t, err, errInspect)
		require.ErrorContains(t, err, created[0])
		assert.Zero(t, got)
		assert.False(t, ran)
		assert.Empty(t, out.owned)
	})

	t.Run("reuses a cluster that has the nodes asked for", func(t *testing.T) {
		var ran bool
		drv := countingDriver{fakeDriver: driverWith(existing, &ran), want: 1}

		got, err := reuseOrCreateCluster(t.Context(), nodeRuntime(nil), drv, testRef(madeFrom("fake", existing...)), createSpec{}, false, &capture{})

		require.NoError(t, err)
		assert.Equal(t, existing, got.Nodes)
		assert.False(t, ran)
	})

	t.Run("creates a cluster when none is live", func(t *testing.T) {
		var ran bool

		got, err := reuseOrCreateCluster(t.Context(), nodeRuntime(nil), driverWith(nil, &ran), testRef(madeFrom("fake", existing...)), createSpec{}, false, &capture{})

		require.NoError(t, err)
		assert.Equal(t, acquired{Nodes: created, Owned: madeFrom("fake", created...)}, got)
		assert.True(t, ran)
	})

	t.Run("a failing node listing is an error", func(t *testing.T) {
		drv := fakeDriver{nodes: func(context.Context) ([]string, error) { return nil, errors.New("list failed") }}

		_, err := reuseOrCreateCluster(t.Context(), nodeRuntime(nil), drv, testRef(), createSpec{}, false, &capture{})

		require.ErrorContains(t, err, "check for an existing cluster")
	})

	t.Run("a failing fingerprint is an error and changes nothing", func(t *testing.T) {
		errPrint := errors.New("fingerprint failed")
		var ran bool
		drv := driverWith(existing, &ran)
		drv.fingerprint = func(createSpec) (string, error) { return "", errPrint }
		drv.delete = func(context.Context) error { assert.Fail(t, "nothing may be deleted"); return nil }

		_, err := reuseOrCreateCluster(t.Context(), nodeRuntime(nil), drv, testRef(madeFrom("fake", existing...)), createSpec{}, false, &capture{})

		require.ErrorIs(t, err, errPrint)
		assert.False(t, ran)
	})

	// run returns the spec of every Fingerprint call and of every Create call.
	run := func(t *testing.T, ref clusterRef, nodes []string, spec createSpec) ([]createSpec, []createSpec) {
		t.Helper()
		var fingerprints, creates []createSpec
		drv := fakeDriver{
			nodes: func(context.Context) ([]string, error) { return nodes, nil },
			fingerprint: func(spec createSpec) (string, error) {
				fingerprints = append(fingerprints, spec)
				return "fp", nil
			},
			create: func(_ context.Context, spec createSpec) ([]string, error) {
				creates = append(creates, spec)
				return created, nil
			},
		}
		_, err := reuseOrCreateCluster(t.Context(), nodeRuntime(nil), drv, ref, spec, false, &capture{})
		require.NoError(t, err)
		return fingerprints, creates
	}
	spec := createSpec{Wait: time.Minute, Rootless: true}

	t.Run("the spec reaches Fingerprint and Create when the cluster is built", func(t *testing.T) {
		fingerprints, creates := run(t, testRef(), nil, spec)

		assert.Equal(t, []createSpec{spec}, fingerprints)
		assert.Equal(t, []createSpec{spec}, creates)
	})

	t.Run("the spec reaches Fingerprint, and Create does not run, when the cluster is reused", func(t *testing.T) {
		fingerprints, creates := run(t, testRef(madeFrom("fp", existing...)), existing, spec)

		assert.Equal(t, []createSpec{spec}, fingerprints)
		assert.Empty(t, creates)
	})
}

func TestReuseOrCreateClusterReplacement(t *testing.T) {
	existing := []string{"demo-cluster-control-plane"}
	created := []string{"demo-cluster-control-plane", "demo-cluster-worker"}

	tests := []struct {
		name string
		held []plugin.Ownership
		want int // nodes the driver asks for

		// stopped says that the live node is not running.
		stopped bool
	}{
		{name: "changed settings", held: []plugin.Ownership{madeFrom("stale", existing...)}},
		{name: "changed settings, whatever the node count", held: []plugin.Ownership{madeFrom("stale", existing...)}, want: 2},
		{name: "another node count than the settings ask for", held: []plugin.Ownership{madeFrom("fake", existing...)}, want: 2},
		{name: "stopped nodes", held: []plugin.Ownership{madeFrom("fake", existing...)}, stopped: true},
		{name: "a lost record"},
		{name: "a record of other node containers", held: []plugin.Ownership{madeFrom("fake", "other")}},
		{name: "a record with no settings", held: []plugin.Ownership{madeFrom("", existing...)}},
		{name: "a creation that did not finish", held: []plugin.Ownership{unfinished()}},
	}
	for _, tt := range tests {
		t.Run("replaces a cluster with "+tt.name, func(t *testing.T) {
			var calls []string
			drv := countingDriver{
				want:   tt.want,
				nodes:  func(context.Context) ([]string, error) { return existing, nil },
				delete: func(context.Context) error { calls = append(calls, "delete"); return nil },
				create: func(context.Context, createSpec) ([]string, error) {
					calls = append(calls, "create")
					return created, nil
				},
			}
			// Replacement must not require running nodes.
			rt := nodeRuntime(nil, existing...)

			got, err := reuseOrCreateCluster(t.Context(), rt, drv, testRef(tt.held...), createSpec{}, false, &capture{})

			require.NoError(t, err)
			assert.Equal(t, []string{"delete", "create"}, calls)
			assert.Equal(t, madeFrom("fake", created...), got.Owned)
		})
	}

	t.Run("a cluster that a failed create left is replaced by the next call", func(t *testing.T) {
		nodes := existing
		var left []string
		var creates int
		drv := fakeDriver{
			create: func(context.Context, createSpec) ([]string, error) {
				creates++
				if creates == 1 {
					left = nodes
					return nil, errors.New("create failed")
				}
				return created, nil
			},
			nodes:  func(context.Context) ([]string, error) { return left, nil },
			delete: func(context.Context) error { left = nil; return nil },
		}
		out := &capture{}

		_, err := reuseOrCreateCluster(t.Context(), nodeRuntime(nil), drv, testRef(), createSpec{}, true, out)
		require.ErrorContains(t, err, "create failed")
		got, err := reuseOrCreateCluster(t.Context(), nodeRuntime(nil), drv, testRef(out.owned...), createSpec{}, true, &capture{})

		require.NoError(t, err)
		assert.Equal(t, 2, creates)
		assert.Equal(t, created, got.Nodes)
	})

	t.Run("an unfinished creation that left no node is cleaned up before the create", func(t *testing.T) {
		var calls []string
		drv := fakeDriver{
			nodes:  func(context.Context) ([]string, error) { return nil, nil },
			delete: func(context.Context) error { calls = append(calls, "delete"); return nil },
			create: func(context.Context, createSpec) ([]string, error) {
				calls = append(calls, "create")
				return created, nil
			},
		}

		_, err := reuseOrCreateCluster(t.Context(), nodeRuntime(nil), drv, testRef(unfinished()), createSpec{}, false, &capture{})

		require.NoError(t, err)
		assert.Equal(t, []string{"delete", "create"}, calls)
	})

	t.Run("a recorded cluster that lost every node is cleaned up before the create", func(t *testing.T) {
		var calls []string
		drv := fakeDriver{
			nodes:  func(context.Context) ([]string, error) { return nil, nil },
			delete: func(context.Context) error { calls = append(calls, "delete"); return nil },
			create: func(context.Context, createSpec) ([]string, error) {
				calls = append(calls, "create")
				return created, nil
			},
		}

		_, err := reuseOrCreateCluster(t.Context(), nodeRuntime(nil), drv, testRef(madeFrom("fake", existing...)), createSpec{}, false, &capture{})

		require.NoError(t, err)
		assert.Equal(t, []string{"delete", "create"}, calls)
	})

	t.Run("a cluster with no node and no record is created without a delete", func(t *testing.T) {
		drv := fakeDriver{
			nodes:  func(context.Context) ([]string, error) { return nil, nil },
			delete: func(context.Context) error { assert.Fail(t, "delete"); return nil },
			create: func(context.Context, createSpec) ([]string, error) { return created, nil },
		}

		_, err := reuseOrCreateCluster(t.Context(), nodeRuntime(nil), drv, testRef(), createSpec{}, false, &capture{})

		require.NoError(t, err)
	})

	t.Run("a failing cleanup of an unfinished creation is an error and creates nothing", func(t *testing.T) {
		errDelete := errors.New("delete failed")
		drv := fakeDriver{
			nodes:  func(context.Context) ([]string, error) { return nil, nil },
			delete: func(context.Context) error { return errDelete },
			create: func(context.Context, createSpec) ([]string, error) { t.Fatal("must not create"); return nil, nil },
		}

		_, err := reuseOrCreateCluster(t.Context(), nodeRuntime(nil), drv, testRef(unfinished()), createSpec{}, false, &capture{})

		require.ErrorIs(t, err, errDelete)
	})

	t.Run("a cluster with no record is replaced without inspecting it", func(t *testing.T) {
		var ran bool
		drv := fakeDriver{
			nodes:  func(context.Context) ([]string, error) { return existing, nil },
			create: func(context.Context, createSpec) ([]string, error) { ran = true; return created, nil },
		}
		rt := fakeRuntime{inspect: func(_ context.Context, node string) (container.Container, error) {
			assert.True(t, ran, "node %s was inspected before the replacement", node)
			return container.Container{}, nil
		}}

		_, err := reuseOrCreateCluster(t.Context(), rt, drv, testRef(), createSpec{}, false, &capture{})

		require.NoError(t, err)
		assert.True(t, ran)
	})

	t.Run("a failing delete is an error and creates nothing", func(t *testing.T) {
		errDelete := errors.New("delete failed")
		var ran bool
		drv := fakeDriver{
			nodes:  func(context.Context) ([]string, error) { return existing, nil },
			create: func(context.Context, createSpec) ([]string, error) { ran = true; return created, nil },
			delete: func(context.Context) error { return errDelete },
		}
		out := &capture{}

		_, err := reuseOrCreateCluster(t.Context(), nodeRuntime(nil), drv, testRef(), createSpec{}, false, out)

		require.ErrorIs(t, err, errDelete)
		assert.False(t, ran)
		assert.Empty(t, out.owned)
	})
}

func TestCreateCluster(t *testing.T) {
	nodes := []string{"demo-cluster-control-plane"}
	errCreate := errors.New("create failed")
	errList := errors.New("list failed")
	errInspect := errors.New("inspect failed")
	errPrint := errors.New("fingerprint failed")
	ref := testRef()

	tests := []struct {
		name       string
		printErr   error
		createErr  error
		retain     bool
		left       []string // nodes listed after a failed create
		listErr    error
		inspectErr error
		wantErr    error
		wantOwned  []plugin.Ownership
	}{
		{name: "a created cluster is reported with its nodes and settings", wantOwned: []plugin.Ownership{unfinished(), madeFrom("fake", nodes...)}},
		{name: "a created cluster is reported with retain", retain: true, wantOwned: []plugin.Ownership{unfinished(), madeFrom("fake", nodes...)}},
		{name: "a failed create that left nothing reports the cluster absent", createErr: errCreate, wantErr: errCreate, wantOwned: []plugin.Ownership{unfinished(), {Key: ref.Key, State: plugin.OwnershipStateAbsent}}},
		{name: "a failed create that retains keeps the creating entry", createErr: errCreate, retain: true, wantErr: errCreate, wantOwned: []plugin.Ownership{unfinished()}},
		{name: "a node left keeps the creating entry", createErr: errCreate, left: nodes, wantErr: errCreate, wantOwned: []plugin.Ownership{unfinished()}},
		{name: "a failing node listing keeps the creating entry", createErr: errCreate, listErr: errList, wantErr: errCreate, wantOwned: []plugin.Ownership{unfinished()}},
		{name: "nodes that cannot be inspected keep the creating entry", inspectErr: errInspect, wantErr: errInspect, wantOwned: []plugin.Ownership{unfinished()}},
		{name: "a failing fingerprint reports nothing", printErr: errPrint, wantErr: errPrint},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := &capture{}
			drv := fakeDriver{
				fingerprint: func(createSpec) (string, error) { return "fake", tt.printErr },
				create: func(context.Context, createSpec) ([]string, error) {
					assert.Equal(t, []plugin.Ownership{unfinished()}, out.owned, "the cluster must be reported before it is created")
					return nodes, tt.createErr
				},
				nodes: func(context.Context) ([]string, error) { return tt.left, tt.listErr },
			}

			got, err := createCluster(t.Context(), nodeRuntime(tt.inspectErr), drv, ref, createSpec{}, tt.retain, out)

			assert.Equal(t, tt.wantOwned, out.owned)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				if tt.listErr != nil {
					require.NotErrorIs(t, err, tt.listErr)
				}
				assert.Zero(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, acquired{Nodes: nodes, Owned: madeFrom("fake", nodes...)}, got)
		})
	}

	t.Run("a canceled create still lists the nodes", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var listed bool
		drv := fakeDriver{
			create: func(ctx context.Context, _ createSpec) ([]string, error) {
				cancel()
				return nil, ctx.Err()
			},
			nodes: func(ctx context.Context) ([]string, error) {
				listed = true
				require.NoError(t, ctx.Err())
				_, bounded := ctx.Deadline()
				assert.True(t, bounded)
				return nil, ctx.Err()
			},
		}

		_, err := createCluster(ctx, nodeRuntime(nil), drv, testRef(), createSpec{}, false, &capture{})

		require.ErrorIs(t, err, context.Canceled)
		assert.True(t, listed)
	})
}

func TestRemoveFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(path, []byte("any"), 0o600))

	require.NoError(t, removeFile(path))

	assert.NoFileExists(t, path)
	require.NoError(t, removeFile(path), "a file that is gone is not an error")
}

func TestStepEnsure(t *testing.T) {
	// The typed adapter has an Ensure method for every step, so only a call
	// shows that it passes Ensure through.
	ensurer, ok := plugin.Typed(schema, Step{}).(plugin.Ensurer)
	require.True(t, ok)

	_, err := ensurer.Ensure(t.Context(), &plugin.UpRequest{Config: []byte(`{"driver":"kind","wait":"soon"}`)}, &capture{})

	require.NotErrorIs(t, err, plugin.ErrNotImplemented)
	assert.ErrorContains(t, err, `kubernetes: wait "soon"`)
}

// stepAll is every optional part the SDK's typed adapter offers, so a test
// can call it with a raw with block.
type stepAll interface {
	plugin.Step
	plugin.Preparer
	plugin.Downer
	plugin.Exporter
}

// typed wraps s the way New does.
func typed(s Step) stepAll { return plugin.Typed(schema, s).(stepAll) } //nolint:errcheck,ireturn // the adapter implements every part

// rootlessRuntime is a fakeRuntime that reports whether its engine is
// rootless.
type rootlessRuntime struct {
	fakeRuntime

	rootless bool
	err      error

	// calls counts the Rootless calls when set.
	calls *int
}

func (r rootlessRuntime) Rootless(context.Context) (bool, error) {
	if r.calls != nil {
		*r.calls++
	}
	return r.rootless, r.err
}

func TestRootlessEngine(t *testing.T) {
	errProbe := errors.New("info failed")
	tests := []struct {
		name    string
		rt      driverRuntime
		want    bool
		wantErr error
	}{
		{name: "an engine that cannot tell is not rootless", rt: fakeRuntime{}},
		{name: "a rootless engine", rt: rootlessRuntime{rootless: true}, want: true},
		{name: "a rootful engine", rt: rootlessRuntime{}},
		{name: "a failing check is an error", rt: rootlessRuntime{err: errProbe}, wantErr: errProbe},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := rootlessEngine(t.Context(), tt.rt)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestUpSpec(t *testing.T) {
	errProbe := errors.New("info failed")
	tests := []struct {
		name      string
		driver    string
		rt        rootlessRuntime
		want      createSpec
		wantCalls int
		wantErr   error
	}{
		{
			name: "k3d on a rootless engine", driver: driverK3d, rt: rootlessRuntime{rootless: true},
			want: createSpec{Wait: time.Minute, Rootless: true}, wantCalls: 1,
		},
		{
			name: "k3d on a rootful engine", driver: driverK3d, rt: rootlessRuntime{},
			want: createSpec{Wait: time.Minute}, wantCalls: 1,
		},
		{
			name: "kind never asks the engine", driver: driverKind, rt: rootlessRuntime{rootless: true},
			want: createSpec{Wait: time.Minute},
		},
		{
			name: "minikube asks the engine", driver: driverMinikube, rt: rootlessRuntime{rootless: true},
			want: createSpec{Wait: time.Minute, Rootless: true}, wantCalls: 1,
		},
		{
			name: "a failing check is a wrapped error", driver: driverK3d, rt: rootlessRuntime{err: errProbe},
			wantCalls: 1, wantErr: errProbe,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int
			tt.rt.calls = &calls

			got, err := upSpec(t.Context(), config{Driver: tt.driver}, tt.rt, time.Minute)

			assert.Equal(t, tt.wantCalls, calls)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.ErrorContains(t, err, "kubernetes: check whether the engine is rootless")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
