package kubernetes

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/plugins/plugintest"
	"github.com/kevin-env/kevin/plugin"
)

func TestResolveMounts(t *testing.T) {
	in := []mount{{Host: "src", Container: "/workspace"}, {Host: "/abs", Container: "/abs", ReadOnly: true}}

	got := resolveMounts(in, "/proj")

	assert.Equal(t, []mount{
		{Host: "/proj/src", Container: "/workspace"},
		{Host: "/abs", Container: "/abs", ReadOnly: true},
	}, got)
	assert.Equal(t, "src", in[0].Host, "the input is left alone")
}

func TestDecode(t *testing.T) {
	t.Run("a with block carries the schema's defaults", func(t *testing.T) {
		cfg, err := decode(withDefaults(t, `{"driver":"kind"}`))
		require.NoError(t, err)

		assert.Equal(t, "5m", cfg.Wait, "a cluster takes minutes")
		assert.True(t, cfg.Proxy)
		assert.True(t, cfg.CoreDNS, "a pod resolves a step unless a step opts out")
		assert.True(t, cfg.TrustCA, "a pull through the proxy must verify unless a step opts out")
		assert.Empty(t, cfg.Workers, "one control plane node is enough by default")
	})

	t.Run("reports broken JSON", func(t *testing.T) {
		_, err := decode([]byte(`{`))
		require.Error(t, err)
	})

	t.Run("coredns opt-out", func(t *testing.T) {
		cfg, err := decode([]byte(`{"coredns":false}`))
		require.NoError(t, err)
		assert.False(t, cfg.CoreDNS, "a step must be able to opt out of the coredns patch")
	})

	t.Run("trust_ca opt-out", func(t *testing.T) {
		cfg, err := decode([]byte(`{"trust_ca":false}`))
		require.NoError(t, err)
		assert.False(t, cfg.TrustCA, "a step must be able to opt out of the certificate install")
	})

	t.Run("reads expose", func(t *testing.T) {
		cfg, err := decode([]byte(`{"expose":{"postgres":{"address":"postgres.default.svc:5432","host_port":15432}}}`))
		require.NoError(t, err)

		require.Len(t, cfg.Expose, 1)
		assert.Equal(t, expose{Address: "postgres.default.svc:5432", Protocol: plugin.ProtocolTCP, HostPort: 15432}, cfg.Expose["postgres"])
	})

	t.Run("reads an explicit udp expose protocol", func(t *testing.T) {
		cfg, err := decode([]byte(`{"expose":{"dns":{"address":"kube-dns.kube-system.svc:53","protocol":"udp"}}}`))
		require.NoError(t, err)

		require.Len(t, cfg.Expose, 1)
		assert.Equal(t, plugin.ProtocolUDP, cfg.Expose["dns"].Protocol)
	})

	t.Run("retain is off by default", func(t *testing.T) {
		cfg, err := decode(nil)
		require.NoError(t, err)
		assert.False(t, cfg.Retain, "a failed cluster is removed unless a step keeps it")
	})

	t.Run("reads the k3d block", func(t *testing.T) {
		cfg, err := decode([]byte(`{"driver":"k3d","k3d":{"image":"rancher/k3s:v1.34.1-k3s1"}}`))
		require.NoError(t, err)

		assert.Equal(t, "k3d", cfg.Driver)
		assert.Equal(t, "rancher/k3s:v1.34.1-k3s1", cfg.K3d.Image)
	})

	t.Run("reads the minikube options", func(t *testing.T) {
		cfg, err := decode([]byte(`{"driver":"minikube","minikube":{"kubernetes_version":"v1.33.1","base_image":"kicbase:v1","memory":"2g","cpus":2}}`))
		require.NoError(t, err)

		assert.Equal(t, "minikube", cfg.Driver)
		assert.Equal(t, minikubeConfig{KubernetesVersion: "v1.33.1", BaseImage: "kicbase:v1", Memory: "2g", CPUs: 2}, cfg.Minikube)
	})

	t.Run("reads the k3d options", func(t *testing.T) {
		cfg, err := decode([]byte(`{"driver":"k3d","k3d":{"disable":["traefik","servicelb"],"env":{"A":"1"},"memory":"2g","labels":{"team":"x"}}}`))
		require.NoError(t, err)

		assert.Equal(t, []string{"traefik", "servicelb"}, cfg.K3d.Disable)
		assert.Equal(t, map[string]string{"A": "1"}, cfg.K3d.Env)
		assert.Equal(t, "2g", cfg.K3d.Memory)
		assert.Equal(t, map[string]string{"team": "x"}, cfg.K3d.Labels)
	})

	t.Run("reads mounts", func(t *testing.T) {
		cfg, err := decode([]byte(`{"mounts":[{"host":"src","container":"/workspace"},{"host":"/d","container":"/d","readonly":true}]}`))
		require.NoError(t, err)

		assert.Equal(t, []mount{
			{Host: "src", Container: "/workspace"},
			{Host: "/d", Container: "/d", ReadOnly: true},
		}, cfg.Mounts)
	})

	t.Run("reads workers", func(t *testing.T) {
		cfg, err := decode([]byte(`{"workers":{"worker_a":{},"worker_b":{}}}`))
		require.NoError(t, err)

		assert.Equal(t, map[string]map[string]any{"worker_a": {}, "worker_b": {}}, cfg.Workers)
	})

	t.Run("reads the kind control_plane and worker passthrough", func(t *testing.T) {
		cfg, err := decode([]byte(`{"kind":{"control_plane":{"image":"a"}},"workers":{"worker_a":{"image":"b"}}}`))
		require.NoError(t, err)

		assert.Equal(t, map[string]any{"image": "a"}, cfg.Kind.ControlPlane)
		assert.Equal(t, map[string]map[string]any{"worker_a": {"image": "b"}}, cfg.Workers)
	})
}

func TestClusterName(t *testing.T) {
	assert.Equal(t, "demo-env-cluster", clusterName(config{}, "demo", plugin.ScopeEnv, "cluster"))
	assert.Equal(t, "chosen", clusterName(config{Name: "chosen"}, "demo", plugin.ScopeEnv, "cluster"),
		"an explicit name wins")

	// Two projects must not share a cluster.
	assert.NotEqual(t,
		clusterName(config{}, "one", plugin.ScopeEnv, "cluster"),
		clusterName(config{}, "two", plugin.ScopeEnv, "cluster"))

	// A setup step and an env step with one name must not share a cluster.
	assert.NotEqual(t,
		clusterName(config{}, "demo", plugin.ScopeSetup, "cluster"),
		clusterName(config{}, "demo", plugin.ScopeEnv, "cluster"))
}

func TestClusterNameLimit(t *testing.T) {
	long := strings.Repeat("a", 80)
	label := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

	tests := []struct {
		driver string
		limit  int
	}{
		{driver: driverKind, limit: 49},
		{driver: driverK3d, limit: 32},
		{driver: driverMinikube, limit: 59},
	}
	for _, tt := range tests {
		t.Run(tt.driver, func(t *testing.T) {
			cfg := config{Driver: tt.driver}
			// step is as long as makes "p-env-<step>" exactly the limit.
			step := strings.Repeat("s", tt.limit-len("p-env-"))

			assert.Equal(t, "p-env-"+step, clusterName(cfg, "p", plugin.ScopeEnv, step),
				"a name that fits is unchanged")

			over := clusterName(cfg, "p", plugin.ScopeEnv, step+"s")
			assert.Len(t, over, tt.limit)
			assert.Regexp(t, `^p-env-s+-[0-9a-f]{8}$`, over)
			assert.Equal(t, over, clusterName(cfg, "p", plugin.ScopeEnv, step+"s"), "the name is stable")

			names := []string{
				clusterName(cfg, long, plugin.ScopeEnv, "one"),
				clusterName(cfg, long, plugin.ScopeEnv, "two"),
				clusterName(cfg, long, plugin.ScopeSetup, "one"),
				clusterName(cfg, long+"a", plugin.ScopeEnv, "one"),
				clusterName(cfg, long+"-env", plugin.ScopeEnv, "one"),
				clusterName(cfg, long, plugin.ScopeEnv, "env-one"),
			}
			for i, name := range names {
				assert.LessOrEqual(t, len(name), tt.limit)
				assert.Regexp(t, label, name)
				assert.NotContains(t, names[:i], name)
			}

			cfg.Name = long
			assert.Equal(t, long, clusterName(cfg, "p", plugin.ScopeEnv, "one"), "a pinned name is exact")
		})
	}
}

func TestShortName(t *testing.T) {
	// The hash is the start of the SHA-256 of "demo\x00env\x00cluster".
	const hash = "42015fa8"

	tests := []struct {
		name  string
		in    string
		limit int
		want  string
	}{
		{name: "cuts the end", in: "demo-env-cluster", limit: 15, want: "demo-e-" + hash},
		{name: "drops a hyphen before the hash", in: "demo-env-cluster", limit: 14, want: "demo-" + hash},
		{name: "makes a DNS label", in: "_Demo.Env_Cluster", limit: 17, want: "demo-env-" + hash},
		{name: "keeps the hash alone", in: "________________", limit: 15, want: hash},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, shortName(tt.in, tt.limit, "demo", "env", "cluster"))
		})
	}
}

func TestProxyEnv(t *testing.T) {
	env := plugin.Env{ProxyEnv: map[string]string{
		"HTTP_PROXY": "http://kevin:8080",
		"NO_PROXY":   "localhost",
	}}

	t.Run("passes the environment's proxy vars through when proxy is on", func(t *testing.T) {
		assert.Equal(t, env.ProxyEnv, proxyEnv(config{Proxy: true}, env.ProxyEnv))
	})

	t.Run("nil when the step opts out", func(t *testing.T) {
		assert.Nil(t, proxyEnv(config{Proxy: false}, env.ProxyEnv))
	})

	t.Run("nil when the environment has no proxy configured", func(t *testing.T) {
		assert.Nil(t, proxyEnv(config{Proxy: true}, nil))
	})
}

// withDefaults feeds a with block to the plugin the way the engine does.
func withDefaults(t *testing.T, with string) []byte {
	t.Helper()
	return plugintest.Defaulted(t, schema, with)
}

// decode parses a with block the way the SDK does for a typed step.
func decode(data []byte) (config, error) {
	var cfg config
	if len(data) == 0 {
		return cfg, nil
	}
	err := json.Unmarshal(data, &cfg)
	return cfg, err
}
