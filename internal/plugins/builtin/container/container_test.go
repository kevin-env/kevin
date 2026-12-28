package container

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/cuecontext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/container/podman"
	"github.com/kevin-env/kevin/internal/plugins/plugintest"
	"github.com/kevin-env/kevin/internal/uerr"
	"github.com/kevin-env/kevin/plugin"
)

func TestSchemaCarriesTheEmbeddedSchema(t *testing.T) {
	schema := schema

	assert.Contains(t, string(schema), "#Config")
}

func TestSchemaValidation(t *testing.T) {
	ctx := cuecontext.New()
	v := ctx.CompileBytes(schema, cue.Filename("container/schema.cue"))
	require.NoError(t, v.Err())
	config := v.LookupPath(cue.ParsePath("#Config"))

	validate := func(with string) error {
		return config.Unify(ctx.CompileString(with)).Validate(cue.Concrete(true))
	}

	t.Run("accepts image alone", func(t *testing.T) {
		require.NoError(t, validate(`{image: "nginx"}`))
	})

	t.Run("accepts build alone", func(t *testing.T) {
		require.NoError(t, validate(`{build: {context: "./api"}}`))
	})

	t.Run("accepts pull with image", func(t *testing.T) {
		require.NoError(t, validate(`{image: "nginx", pull: true}`))
	})

	t.Run("rejects image with build", func(t *testing.T) {
		require.Error(t, validate(`{image: "nginx", build: {context: "."}}`))
	})

	t.Run("rejects neither image nor build", func(t *testing.T) {
		require.Error(t, validate(`{cmd: ["true"]}`))
	})

	t.Run("rejects pull with build", func(t *testing.T) {
		require.Error(t, validate(`{build: {context: "."}, pull: true}`))
	})

	t.Run("rejects a build with no context", func(t *testing.T) {
		require.Error(t, validate(`{build: {target: "dev"}}`))
	})

	t.Run("checks the cpus and memory formats", func(t *testing.T) {
		require.NoError(t, validate(`{image: "nginx", cpus: "1.5", memory: "512m"}`))
		require.Error(t, validate(`{image: "nginx", cpus: "lots"}`))
		require.Error(t, validate(`{image: "nginx", memory: "512mb"}`))
	})
}

func TestContainerName(t *testing.T) {
	t.Run("starts with the project, scope and step", func(t *testing.T) {
		assert.Regexp(t, `^kevin-demo-env-api-[0-9a-f]{8}$`, containerName("demo", plugin.ScopeEnv, "api"))
	})

	t.Run("differs between scopes for one step name", func(t *testing.T) {
		assert.NotEqual(t, containerName("demo", plugin.ScopeSetup, "db"), containerName("demo", plugin.ScopeEnv, "db"))
		assert.NotEqual(t, imageTag("demo", plugin.ScopeSetup, "db"), imageTag("demo", plugin.ScopeEnv, "db"))
	})

	t.Run("differs when only the hyphen split moves", func(t *testing.T) {
		assert.NotEqual(t, containerName("a", plugin.ScopeEnv, "b-c"), containerName("a-b", plugin.ScopeEnv, "c"))
	})
}

func TestDecode(t *testing.T) {
	t.Run("a with block carries the schema's defaults", func(t *testing.T) {
		cfg, err := decode(withDefaults(t, `{"image":"nginx"}`))
		require.NoError(t, err)

		assert.True(t, cfg.Proxy)
		assert.Equal(t, "30s", cfg.StartTimeout)
	})

	t.Run("reads every field", func(t *testing.T) {
		cfg, err := decode([]byte(`{
			"image": "nginx:alpine",
			"pull": true,
			"cmd": ["nginx"],
			"env": {"A": "1"},
			"ports": ["8080:80"],
			"volumes": ["/a:/b"],
			"proxy": false,
			"egress": ["example.com"],
			"start_timeout": "5s"
		}`))
		require.NoError(t, err)

		assert.Equal(t, "nginx:alpine", cfg.Image)
		assert.True(t, cfg.Pull)
		assert.Equal(t, []string{"nginx"}, cfg.Cmd)
		assert.Equal(t, map[string]string{"A": "1"}, cfg.Env)
		assert.Equal(t, []string{"8080:80"}, cfg.Ports)
		assert.Equal(t, []string{"/a:/b"}, cfg.Volumes)
		assert.False(t, cfg.Proxy)
		assert.Equal(t, []string{"example.com"}, cfg.Egress)
		assert.Equal(t, "5s", cfg.StartTimeout)
	})

	t.Run("reads user, workdir, and limits", func(t *testing.T) {
		cfg, err := decode([]byte(`{
			"image": "nginx:alpine",
			"user": "1000:1000",
			"workdir": "/app",
			"cpus": "1.5",
			"memory": "512m"
		}`))
		require.NoError(t, err)

		assert.Equal(t, "1000:1000", cfg.User)
		assert.Equal(t, "/app", cfg.Workdir)
		assert.Equal(t, "1.5", cfg.CPUs)
		assert.Equal(t, "512m", cfg.Memory)
	})

	t.Run("reads expose", func(t *testing.T) {
		cfg, err := decode([]byte(`{
			"image": "postgres:16",
			"expose": {
				"postgres": {"port": 5432, "protocol": "tcp", "host_port": 15432},
				"dns": {"port": 53, "protocol": "udp"}
			}
		}`))
		require.NoError(t, err)

		require.Len(t, cfg.Expose, 2)
		assert.Equal(t, expose{Port: 5432, Protocol: plugin.ProtocolTCP, HostPort: 15432}, cfg.Expose["postgres"])
		assert.Equal(t, expose{Port: 53, Protocol: plugin.ProtocolUDP}, cfg.Expose["dns"])
	})

	t.Run("defaults expose protocol to tcp", func(t *testing.T) {
		cfg, err := decode([]byte(`{"image": "postgres:16", "expose": {"postgres": {"port": 5432}}}`))
		require.NoError(t, err)

		require.Len(t, cfg.Expose, 1)
		assert.Equal(t, plugin.ProtocolTCP, cfg.Expose["postgres"].Protocol)
	})

	t.Run("reports broken JSON", func(t *testing.T) {
		_, err := decode([]byte(`{`))
		require.Error(t, err)
	})

	t.Run("accepts relay combined with udp", func(t *testing.T) {
		cfg, err := decode([]byte(`{"image": "postgres:16", "expose": {"dns": {"port": 53, "protocol": "udp", "relay": true}}}`))
		require.NoError(t, err)
		assert.True(t, cfg.Expose["dns"].Relay)
		assert.Equal(t, plugin.ProtocolUDP, cfg.Expose["dns"].Protocol)
	})
}

func TestBuildEnv(t *testing.T) {
	tests := []struct {
		name   string
		cfg    config
		capath string
		want   map[string]string
	}{
		{
			name:   "the CA arrives",
			cfg:    config{Proxy: true, Env: map[string]string{"APP": "1"}},
			capath: "/home/user/.kevin/root.crt",
			want:   map[string]string{"APP": "1", "SSL_CERT_FILE": caPath},
		},
		{
			name:   "a step variable wins over SSL_CERT_FILE",
			cfg:    config{Proxy: true, Env: map[string]string{"SSL_CERT_FILE": "/elsewhere"}},
			capath: "/home/user/.kevin/root.crt",
			want:   map[string]string{"SSL_CERT_FILE": "/elsewhere"},
		},
		{
			name:   "proxy false keeps the step environment alone",
			cfg:    config{Proxy: false, Env: map[string]string{"APP": "1"}},
			capath: "/home/user/.kevin/root.crt",
			want:   map[string]string{"APP": "1"},
		},
		{
			name:   "no CA means no SSL_CERT_FILE",
			cfg:    config{Proxy: true},
			capath: "",
			want:   map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildEnv(tt.cfg, &plugin.UpRequest{Env: plugin.Env{CAPath: tt.capath}})
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("does not change the step config", func(t *testing.T) {
		cfg := config{Proxy: true, Env: map[string]string{"APP": "1"}}

		buildEnv(cfg, &plugin.UpRequest{Env: plugin.Env{CAPath: "/home/user/.kevin/root.crt"}})

		assert.Equal(t, map[string]string{"APP": "1"}, cfg.Env, "the config map must stay untouched")
	})
}

func TestOutputs(t *testing.T) {
	t.Run("ip comes from the shared network, not from bridge", func(t *testing.T) {
		info := container.Container{
			IPs:   map[string]string{"kevin-demo": "172.20.0.3", "bridge": "172.17.0.2"},
			Ports: map[string]string{"80/tcp": "127.0.0.1:8080"},
		}

		got := outputs("9f2c4a", "kevin-demo-api", info, "kevin-demo")

		assert.Equal(t, map[string]string{
			"id":      "9f2c4a",
			"name":    "kevin-demo-api",
			"ip":      "172.20.0.3",
			"host_80": "127.0.0.1:8080",
		}, got, "ip must come from the shared network, not from bridge")
	})

	t.Run("without an address on the shared network", func(t *testing.T) {
		got := outputs("a", "c", container.Container{IPs: map[string]string{}}, "kevin-demo")

		assert.Equal(t, map[string]string{"id": "a", "name": "c"}, got)
	})
}

func TestTrimProto(t *testing.T) {
	assert.Equal(t, "80", trimProto("80/tcp"))
	assert.Equal(t, "53", trimProto("53/udp"))
	assert.Equal(t, "80", trimProto("80"))
}

func TestPublishSpec(t *testing.T) {
	tests := []struct {
		name string
		e    expose
		want string
	}{
		{name: "ephemeral tcp", e: expose{Port: 5432, Protocol: plugin.ProtocolTCP}, want: "127.0.0.1::5432"},
		{name: "pinned tcp", e: expose{Port: 5432, Protocol: plugin.ProtocolTCP, HostPort: 15432}, want: "127.0.0.1:15432:5432"},
		{name: "ephemeral udp", e: expose{Port: 53, Protocol: plugin.ProtocolUDP}, want: "127.0.0.1::53/udp"},
		{name: "pinned udp", e: expose{Port: 53, Protocol: plugin.ProtocolUDP, HostPort: 5353}, want: "127.0.0.1:5353:53/udp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, publishSpec(tt.e))
		})
	}
}

func TestExposedPorts(t *testing.T) {
	t.Run("collects every published port, sorted by name", func(t *testing.T) {
		cfg := config{Expose: map[string]expose{
			"postgres": {Port: 5432, Protocol: plugin.ProtocolTCP},
			"dns":      {Port: 53, Protocol: plugin.ProtocolUDP},
		}}
		info := container.Container{Ports: map[string]string{
			"5432/tcp": "127.0.0.1:49001",
			"53/udp":   "127.0.0.1:49002",
		}}

		got, err := exposedPorts(cfg, info, "db", "", nil)
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Equal(t, plugin.ExposedPort{Name: "dns", Protocol: plugin.ProtocolUDP, Upstream: plugin.Upstream{Addr: "127.0.0.1:49002"}}, got[0])
		assert.Equal(t, plugin.ExposedPort{Name: "postgres", Protocol: plugin.ProtocolTCP, Upstream: plugin.Upstream{Addr: "127.0.0.1:49001"}}, got[1])
	})

	t.Run("reports an unpublished port", func(t *testing.T) {
		cfg := config{Expose: map[string]expose{"postgres": {Port: 5432, Protocol: plugin.ProtocolTCP}}}

		_, err := exposedPorts(cfg, container.Container{Ports: map[string]string{}}, "db", "", nil)

		require.ErrorIs(t, err, ErrNoPort)
		assert.Contains(t, err.Error(), "5432")
		assert.Equal(t, "the container isn't listening on tcp 5432 - check the image actually exposes it, or fix the expose block",
			uerr.Display(err))
	})

	t.Run("builds a socks5 upstream for a relay entry", func(t *testing.T) {
		cfg := config{Expose: map[string]expose{"postgres": {Port: 5432, Protocol: plugin.ProtocolTCP, Relay: true}}}

		got, err := exposedPorts(cfg, container.Container{}, "db", "127.0.0.1:54321", nil)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, plugin.ExposedPort{Name: "postgres", Protocol: plugin.ProtocolTCP, Upstream: plugin.Upstream{Relay: &plugin.RelayTarget{Relay: "127.0.0.1:54321", Target: "db:5432"}}}, got[0])
	})

	t.Run("reports a relay entry with no relay address", func(t *testing.T) {
		cfg := config{Expose: map[string]expose{"postgres": {Port: 5432, Protocol: plugin.ProtocolTCP, Relay: true}}}

		_, err := exposedPorts(cfg, container.Container{}, "db", "", nil)

		require.ErrorIs(t, err, ErrNoRelay)
	})

	t.Run("builds a relay+udp entry with the relay's pool addresses", func(t *testing.T) {
		cfg := config{Expose: map[string]expose{"dns": {Port: 53, Protocol: plugin.ProtocolUDP, Relay: true}}}
		udpAddrs := map[int]string{40000: "127.0.0.1:41000"}

		got, err := exposedPorts(cfg, container.Container{}, "db", "127.0.0.1:54321", udpAddrs)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, plugin.ExposedPort{
			Name: "dns", Protocol: plugin.ProtocolUDP,
			Upstream: plugin.Upstream{Relay: &plugin.RelayTarget{Relay: "127.0.0.1:54321", Target: "db:53"}}, RelayUDPAddrs: udpAddrs,
		}, got[0])
	})

	t.Run("reports a relay+udp entry with no udp pool", func(t *testing.T) {
		cfg := config{Expose: map[string]expose{"dns": {Port: 53, Protocol: plugin.ProtocolUDP, Relay: true}}}

		_, err := exposedPorts(cfg, container.Container{}, "db", "127.0.0.1:54321", nil)

		require.ErrorIs(t, err, ErrNoRelayUDPPool)
	})
}

func TestBuildPorts(t *testing.T) {
	cfg := config{
		Ports: []string{"8080:80"},
		Expose: map[string]expose{
			"postgres": {Port: 5432, Protocol: plugin.ProtocolTCP},
			"cache":    {Port: 6379, Protocol: plugin.ProtocolTCP, Relay: true},
		},
	}

	got := buildPorts(cfg)

	assert.Equal(t, []string{"8080:80", "127.0.0.1::5432"}, got, "a relay entry never gets a docker --publish spec")
}

// noopEmitter drops logs and progress. It keeps the ownership entries, and
// onOwn, when set, sees each one as it is reported.
type noopEmitter struct {
	owned []plugin.Ownership
	onOwn func(plugin.Ownership)
}

func (*noopEmitter) Log(string, string)            {}
func (*noopEmitter) Progress(string, int64, int64) {}

func (e *noopEmitter) Own(entry plugin.Ownership) {
	e.owned = append(e.owned, entry)
	if e.onOwn != nil {
		e.onOwn(entry)
	}
}

// fakeRuntime is a hand-written engineRuntime double. It lets a test drive
// Up/Down's orchestration logic (deadlines, exit codes, call order) without
// a running docker daemon.
type fakeRuntime struct {
	run     func(ctx context.Context, spec container.RunSpec) (string, error)
	remove  func(ctx context.Context, name string) error
	inspect func(ctx context.Context, name string) (container.Container, error)
	build   func(ctx context.Context, spec container.BuildSpec, out io.Writer) error
	start   func(ctx context.Context, id string) error

	// imageID answers ImageID. Without it, every image has the ID testImageID.
	imageID func(ctx context.Context, image string) (string, error)
}

// testImageID is the ID of every image of a fakeRuntime that sets no imageID.
const testImageID = "sha256:img"

func (f fakeRuntime) ImageID(ctx context.Context, image string) (string, error) {
	if f.imageID == nil {
		return testImageID, nil
	}
	return f.imageID(ctx, image)
}

func (f fakeRuntime) Start(ctx context.Context, id string) error {
	if f.start == nil {
		return nil
	}
	return f.start(ctx, id)
}

func (f fakeRuntime) Build(ctx context.Context, spec container.BuildSpec, out io.Writer) error {
	if f.build == nil {
		return nil
	}
	return f.build(ctx, spec, out)
}

func (f fakeRuntime) Run(ctx context.Context, spec container.RunSpec) (string, error) {
	return f.run(ctx, spec)
}

func (f fakeRuntime) Remove(ctx context.Context, name string) error {
	if f.remove == nil {
		return nil
	}
	return f.remove(ctx, name)
}

func (f fakeRuntime) Inspect(ctx context.Context, name string) (container.Container, error) {
	if f.inspect == nil {
		return container.Container{}, container.ErrNotFound
	}
	return f.inspect(ctx, name)
}

func (fakeRuntime) Save(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

// useFakeRuntime substitutes rt for the real engine selection for the
// duration of the test.
func useFakeRuntime(t *testing.T, rt engineRuntime) {
	t.Helper()
	orig := newRuntime
	newRuntime = func(plugin.Env) engineRuntime { return rt }
	t.Cleanup(func() { newRuntime = orig })
}

func TestNewRuntime(t *testing.T) {
	t.Run("podman resolves to the podman runtime", func(t *testing.T) {
		rt := newRuntime(plugin.Env{Engine: plugin.EnginePodman})
		assert.IsType(t, podman.Client{}, rt)
	})
}

func TestPrepare(t *testing.T) {
	tests := []struct {
		name string
		with string
		want []string
	}{
		{name: "reports the egress hosts of the with block", with: `{"image":"nginx","egress":["registry.example.com","*.example.com"]}`, want: []string{"registry.example.com", "*.example.com"}},
		{name: "a with block with no egress reports none", with: `{"image":"nginx"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := typed(Container{}).Prepare(t.Context(), &plugin.UpRequest{Type: "x", Config: []byte(tt.with)})

			require.NoError(t, err)
			assert.Equal(t, tt.want, got.EgressAllow)
		})
	}

	t.Run("declares the key of the step's container", func(t *testing.T) {
		got, err := typed(Container{}).Prepare(t.Context(), &plugin.UpRequest{
			Step:   "web",
			Env:    plugin.Env{Project: "demo", Scope: plugin.ScopeSetup},
			Config: withDefaults(t, `{"image":"nginx"}`),
		})

		require.NoError(t, err)
		assert.Equal(t, []string{"container/" + containerName("demo", plugin.ScopeSetup, "web")}, got.OwnershipKeys)
	})
}

func TestUpWithFakeEngine(t *testing.T) {
	t.Run("removes any leftover container before it runs a new one", func(t *testing.T) {
		var calls []string
		useFakeRuntime(t, fakeRuntime{
			remove: func(context.Context, string) error {
				calls = append(calls, "remove")
				return nil
			},
			run: func(context.Context, container.RunSpec) (string, error) {
				calls = append(calls, "run")
				return "abc123", nil
			},
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{Running: true}, nil
			},
		})

		_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "web",
			Config: withDefaults(t, `{"image":"nginx"}`),
		}, &noopEmitter{})
		require.NoError(t, err)
		assert.Equal(t, []string{"remove", "run"}, calls, "Up must remove a leftover container before it runs a new one")
	})

	t.Run("propagates a run failure without inspecting again", func(t *testing.T) {
		inspected := false
		useFakeRuntime(t, fakeRuntime{
			run: func(context.Context, container.RunSpec) (string, error) {
				return "", assert.AnError
			},
			inspect: func(context.Context, string) (container.Container, error) {
				if inspected {
					assert.Fail(t, "Up must not inspect a container that never ran")
				}
				inspected = true
				return container.Container{}, container.ErrNotFound
			},
		})

		_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "web",
			Config: withDefaults(t, `{"image":"nginx"}`),
		}, &noopEmitter{})
		require.ErrorIs(t, err, assert.AnError)
	})

	t.Run("rejects a start_timeout that is not a duration", func(t *testing.T) {
		_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "api",
			Config: withDefaults(t, `{"image":"nginx","start_timeout":"soon"}`),
		}, &noopEmitter{})

		require.ErrorContains(t, err, "start_timeout")
	})

	t.Run("fails when the container exits before it reports running", func(t *testing.T) {
		useFakeRuntime(t, fakeRuntime{
			run: func(context.Context, container.RunSpec) (string, error) { return "abc123", nil },
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{Exited: true, ExitCode: 3}, nil
			},
		})

		_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "boom",
			Config: withDefaults(t, `{"image":"nginx","start_timeout":"5s"}`),
		}, &noopEmitter{})
		require.ErrorIs(t, err, ErrExited)
		assert.Contains(t, err.Error(), "code 3")
	})

	t.Run("fails when the container exits with code 0", func(t *testing.T) {
		useFakeRuntime(t, fakeRuntime{
			run: func(context.Context, container.RunSpec) (string, error) { return "abc123", nil },
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{Exited: true}, nil
			},
		})

		_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "done",
			Config: withDefaults(t, `{"image":"nginx","start_timeout":"5s"}`),
		}, &noopEmitter{})
		require.ErrorIs(t, err, ErrExited)
		assert.Contains(t, err.Error(), "code 0")
	})

	t.Run("gives up once the start_timeout deadline passes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			useFakeRuntime(t, fakeRuntime{
				run: func(context.Context, container.RunSpec) (string, error) { return "abc123", nil },
				inspect: func(context.Context, string) (container.Container, error) {
					// Never running, never exited: the container is stuck starting up.
					return container.Container{}, nil
				},
			})

			start := time.Now()
			_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
				Step:   "stuck",
				Config: withDefaults(t, `{"image":"nginx","start_timeout":"20ms"}`),
			}, &noopEmitter{})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Less(t, time.Since(start), 2*time.Second, "Up must give up at the deadline, not hang")
		})
	})

	t.Run("a slow image pull does not count against the start_timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			useFakeRuntime(t, fakeRuntime{
				run: func(context.Context, container.RunSpec) (string, error) {
					// Run pulls the image first, and the pull takes longer than start_timeout.
					time.Sleep(100 * time.Millisecond)
					return "abc123", nil
				},
				inspect: func(ctx context.Context, _ string) (container.Container, error) {
					// Like the real engine, fail when the deadline has passed.
					if err := ctx.Err(); err != nil {
						return container.Container{}, err
					}
					return container.Container{Running: true}, nil
				},
			})

			_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
				Step:   "slowpull",
				Config: withDefaults(t, `{"image":"nginx","start_timeout":"20ms"}`),
			}, &noopEmitter{})
			require.NoError(t, err)
		})
	})

	t.Run("passes user, workdir, and limits to the engine", func(t *testing.T) {
		var gotSpec container.RunSpec
		useFakeRuntime(t, fakeRuntime{
			run: func(_ context.Context, spec container.RunSpec) (string, error) {
				gotSpec = spec
				return "abc123", nil
			},
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{Running: true}, nil
			},
		})

		_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "api",
			Config: withDefaults(t, `{"image":"nginx","user":"1000:1000","workdir":"/app","cpus":"1.5","memory":"512m"}`),
		}, &noopEmitter{})
		require.NoError(t, err)

		assert.Equal(t, "1000:1000", gotSpec.User)
		assert.Equal(t, "/app", gotSpec.Workdir)
		assert.Equal(t, "1.5", gotSpec.CPUs)
		assert.Equal(t, "512m", gotSpec.Memory)
	})

	t.Run("routes a relay entry through the relay instead of publishing it", func(t *testing.T) {
		var gotSpec container.RunSpec
		useFakeRuntime(t, fakeRuntime{
			run: func(_ context.Context, spec container.RunSpec) (string, error) {
				gotSpec = spec
				return "abc123", nil
			},
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{Running: true}, nil
			},
		})

		result, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step: "db",
			Env:  plugin.Env{RelaySOCKS5Addr: "127.0.0.1:54321"},
			Config: withDefaults(t, `{"image":"postgres:16","expose":{
				"postgres": {"port": 5432, "relay": true}
			}}`),
		}, &noopEmitter{})
		require.NoError(t, err)

		assert.Empty(t, gotSpec.Ports, "a relay entry must never appear in the docker --publish list")
		require.Len(t, result.ExposedPorts, 1)
		assert.Equal(t, plugin.ExposedPort{
			Name: "postgres", Protocol: plugin.ProtocolTCP,
			Upstream: plugin.Upstream{Relay: &plugin.RelayTarget{Relay: "127.0.0.1:54321", Target: "db:5432"}},
		}, result.ExposedPorts[0])
	})

	t.Run("routes a relay+udp entry through the relay's udp pool", func(t *testing.T) {
		useFakeRuntime(t, fakeRuntime{
			run: func(context.Context, container.RunSpec) (string, error) { return "abc123", nil },
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{Running: true}, nil
			},
		})

		result, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step: "db",
			Env: plugin.Env{
				RelaySOCKS5Addr:     "127.0.0.1:54321",
				RelaySOCKS5UDPAddrs: map[int]string{40000: "127.0.0.1:41000"},
			},
			Config: withDefaults(t, `{"image":"coredns","expose":{
				"dns": {"port": 53, "protocol": "udp", "relay": true}
			}}`),
		}, &noopEmitter{})
		require.NoError(t, err)

		require.Len(t, result.ExposedPorts, 1)
		assert.Equal(t, plugin.ExposedPort{
			Name: "dns", Protocol: plugin.ProtocolUDP,
			Upstream:      plugin.Upstream{Relay: &plugin.RelayTarget{Relay: "127.0.0.1:54321", Target: "db:53"}},
			RelayUDPAddrs: map[int]string{40000: "127.0.0.1:41000"},
		}, result.ExposedPorts[0])
	})

	t.Run("reports the container as its one Containers entry", func(t *testing.T) {
		useFakeRuntime(t, fakeRuntime{
			run: func(context.Context, container.RunSpec) (string, error) { return "abc123", nil },
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{Running: true, NetnsPath: "/proc/123/ns/net"}, nil
			},
		})

		result, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "web",
			Env:    plugin.Env{Project: "demo", Scope: plugin.ScopeEnv},
			Config: withDefaults(t, `{"image":"nginx"}`),
		}, &noopEmitter{})
		require.NoError(t, err)
		require.Len(t, result.Containers, 1)
		assert.Equal(t, plugin.ContainerInfo{
			ID: "abc123", Name: containerName("demo", plugin.ScopeEnv, "web"), NetnsPath: "/proc/123/ns/net",
		}, result.Containers[0])
	})
}

func TestUpBuild(t *testing.T) {
	t.Run("builds the image, then runs the built tag", func(t *testing.T) {
		var calls []string
		var gotBuild container.BuildSpec
		var gotRun container.RunSpec
		useFakeRuntime(t, fakeRuntime{
			build: func(_ context.Context, spec container.BuildSpec, out io.Writer) error {
				calls = append(calls, "build")
				gotBuild = spec
				_, _ = io.WriteString(out, "step 1/2\n")
				return nil
			},
			run: func(_ context.Context, spec container.RunSpec) (string, error) {
				calls = append(calls, "run")
				gotRun = spec
				return "abc123", nil
			},
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{Running: true}, nil
			},
		})
		emitter := &noopEmitter{}

		_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step: "api",
			Env:  plugin.Env{Project: "Demo", Scope: plugin.ScopeEnv, ProjectDir: "/proj"},
			Config: withDefaults(t, `{"build":{
				"context": "./api",
				"dockerfile": "Dockerfile.dev",
				"args": {"GO_VERSION": "1.25"},
				"target": "dev"
			}}`),
		}, emitter)
		require.NoError(t, err)

		assert.Equal(t, []string{"build", "run"}, calls)
		assert.Equal(t, container.BuildSpec{
			Context:    "/proj/api",
			Dockerfile: "/proj/api/Dockerfile.dev",
			Tag:        "kevin-demo-env-api:latest",
			Args:       map[string]string{"GO_VERSION": "1.25"},
			Target:     "dev",
			Labels:     gotRun.Labels,
		}, gotBuild)
		assert.Equal(t, "kevin-demo-env-api:latest", gotRun.Image)
		assert.Equal(t, "Demo:env:api", gotRun.Labels[container.LabelURN])
		assert.Equal(t, "Demo", gotRun.Labels[container.LabelProject])
	})

	t.Run("defaults the Dockerfile and keeps an absolute context", func(t *testing.T) {
		var gotBuild container.BuildSpec
		useFakeRuntime(t, fakeRuntime{
			build: func(_ context.Context, spec container.BuildSpec, _ io.Writer) error {
				gotBuild = spec
				return nil
			},
			run: func(context.Context, container.RunSpec) (string, error) { return "abc123", nil },
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{Running: true}, nil
			},
		})

		_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "api",
			Env:    plugin.Env{Project: "demo", ProjectDir: "/proj"},
			Config: withDefaults(t, `{"build":{"context":"/abs/src"}}`),
		}, &noopEmitter{})
		require.NoError(t, err)

		assert.Equal(t, "/abs/src", gotBuild.Context)
		assert.Equal(t, "/abs/src/Dockerfile", gotBuild.Dockerfile)
	})

	t.Run("keeps an absolute Dockerfile", func(t *testing.T) {
		var gotBuild container.BuildSpec
		useFakeRuntime(t, fakeRuntime{
			build: func(_ context.Context, spec container.BuildSpec, _ io.Writer) error {
				gotBuild = spec
				return nil
			},
			run: func(context.Context, container.RunSpec) (string, error) { return "abc123", nil },
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{Running: true}, nil
			},
		})

		_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "api",
			Env:    plugin.Env{Project: "demo", ProjectDir: "/proj"},
			Config: withDefaults(t, `{"build":{"context":".","dockerfile":"/etc/df"}}`),
		}, &noopEmitter{})
		require.NoError(t, err)

		assert.Equal(t, "/etc/df", gotBuild.Dockerfile)
	})

	t.Run("does not run a container when the build fails", func(t *testing.T) {
		ran := false
		useFakeRuntime(t, fakeRuntime{
			build: func(context.Context, container.BuildSpec, io.Writer) error { return io.ErrUnexpectedEOF },
			run: func(context.Context, container.RunSpec) (string, error) {
				ran = true
				return "abc123", nil
			},
		})

		_, err := typed(Container{}).Up(t.Context(), &plugin.UpRequest{
			Step:   "api",
			Env:    plugin.Env{Project: "demo", ProjectDir: "/proj"},
			Config: withDefaults(t, `{"build":{"context":"."}}`),
		}, &noopEmitter{})
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		assert.False(t, ran)
	})
}

func TestDownWithFakeEngine(t *testing.T) {
	for _, scope := range []plugin.Scope{plugin.ScopeSetup, plugin.ScopeEnv} {
		down := &plugin.DownRequest{Step: "web", Env: plugin.Env{Project: "demo", Scope: scope}}
		name := containerName("demo", scope, "web")

		t.Run("removes the container under the name in the "+scope.String()+" scope, whoever made it", func(t *testing.T) {
			var removed string
			useFakeRuntime(t, fakeRuntime{
				inspect: func(context.Context, string) (container.Container, error) {
					return container.Container{ID: "abc123"}, nil
				},
				remove: func(_ context.Context, name string) error {
					removed = name
					return nil
				},
			})

			require.NoError(t, typed(Container{}).Down(t.Context(), down, &noopEmitter{}))
			assert.Equal(t, name, removed)
		})

		t.Run("an absent container is not an error in the "+scope.String()+" scope", func(t *testing.T) {
			useFakeRuntime(t, fakeRuntime{
				inspect: func(context.Context, string) (container.Container, error) {
					return container.Container{}, container.ErrNotFound
				},
				remove: func(context.Context, string) error { t.Fatal("must not remove"); return nil },
			})

			require.NoError(t, typed(Container{}).Down(t.Context(), down, &noopEmitter{}))
		})

		t.Run("an inspect failure is an error in the "+scope.String()+" scope", func(t *testing.T) {
			useFakeRuntime(t, fakeRuntime{
				inspect: func(context.Context, string) (container.Container, error) {
					return container.Container{}, assert.AnError
				},
				remove: func(context.Context, string) error { t.Fatal("must not remove"); return nil },
			})

			require.ErrorIs(t, typed(Container{}).Down(t.Context(), down, &noopEmitter{}), assert.AnError)
		})
	}
}

func TestExportWithFakeEngine(t *testing.T) {
	t.Run("reports the container name and outputs", func(t *testing.T) {
		useFakeRuntime(t, fakeRuntime{
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{ID: "abc123", Running: true, IPs: map[string]string{"net": "10.0.0.2"}}, nil
			},
		})

		result, err := typed(Container{}).Export(t.Context(), &plugin.ExportRequest{
			Step: "web",
			Env:  plugin.Env{Project: "demo", Scope: plugin.ScopeEnv, Network: "net"},
		})
		require.NoError(t, err)
		assert.Equal(t, containerName("demo", plugin.ScopeEnv, "web"), result.Out["name"].Reveal())
		assert.Equal(t, "abc123", result.Out["id"].Reveal())
		assert.Equal(t, "10.0.0.2", result.Out["ip"].Reveal())
		require.Len(t, result.Containers, 1)
		assert.Equal(t, "abc123", result.Containers[0].ID)
		assert.Equal(t, containerName("demo", plugin.ScopeEnv, "web"), result.Containers[0].Name)
	})

	t.Run("fails when the container is not running", func(t *testing.T) {
		useFakeRuntime(t, fakeRuntime{
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{Running: false}, nil
			},
		})

		_, err := typed(Container{}).Export(t.Context(), &plugin.ExportRequest{Step: "web"})
		require.ErrorIs(t, err, ErrNotRunning)
	})

	t.Run("fails when the container was never created", func(t *testing.T) {
		useFakeRuntime(t, fakeRuntime{
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{}, container.ErrNotFound
			},
		})

		_, err := typed(Container{}).Export(t.Context(), &plugin.ExportRequest{Step: "web"})
		require.ErrorIs(t, err, container.ErrNotFound)
	})
}

// hostPortPattern matches an address on the loopback with any port.
const hostPortPattern = `^127\.0\.0\.1:[0-9]+$`

// withDefaults feeds a with block to the plugin the way the engine does.
func withDefaults(t *testing.T, with string) []byte {
	t.Helper()
	return plugintest.Defaulted(t, schema, with)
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
func typed(s Container) stepAll { return plugin.Typed(schema, s).(stepAll) } //nolint:errcheck,ireturn // the adapter implements every part

// decode parses a with block the way the SDK does for a typed step.
func decode(data []byte) (config, error) {
	var cfg config
	if len(data) == 0 {
		return cfg, nil
	}
	err := json.Unmarshal(data, &cfg)
	return cfg, err
}

// TestBringUpWithFakeEngine covers what Up and Ensure do the same, in both
// scopes: reuse a container that matches, replace any other one.
func TestBringUpWithFakeEngine(t *testing.T) {
	calls := map[string]func(context.Context, *plugin.UpRequest, plugin.Emitter) (*plugin.Result, error){
		"Up":     typed(Container{}).Up,
		"Ensure": ensurer(t).Ensure,
	}
	for _, scope := range []plugin.Scope{plugin.ScopeSetup, plugin.ScopeEnv} {
		for method, call := range calls {
			t.Run(method+" in the "+scope.String()+" scope", func(t *testing.T) {
				testBringUp(t, scope, call)
			})
		}
	}

	t.Run("the fingerprint ignores session addresses and tracks settings", func(t *testing.T) {
		req := bringUpRequest(t, plugin.ScopeSetup)
		cfg, err := decode(req.Config)
		require.NoError(t, err)
		other := bringUpRequest(t, plugin.ScopeSetup)
		other.Env.Relay, other.Env.Network = "10.9.9.9", "other"
		assert.Equal(t, fingerprint(cfg, req), fingerprint(cfg, other))
		cfg.Env = map[string]string{"A": "2"}
		assert.NotEqual(t, bringUpSpec(t, req), fingerprint(cfg, req))
	})
}

func bringUpRequest(t *testing.T, scope plugin.Scope) *plugin.UpRequest {
	t.Helper()
	return &plugin.UpRequest{
		Step:   "db",
		Env:    plugin.Env{Project: "demo", Scope: scope, Network: "net"},
		Config: withDefaults(t, `{"image":"postgres:17","env":{"A":"1"}}`),
	}
}

// bringUpSpec is the settings hash of the request.
func bringUpSpec(t *testing.T, req *plugin.UpRequest) string {
	t.Helper()
	cfg, err := decode(req.Config)
	require.NoError(t, err)
	return fingerprint(cfg, req)
}

func testBringUp(t *testing.T, scope plugin.Scope, call func(context.Context, *plugin.UpRequest, plugin.Emitter) (*plugin.Result, error)) {
	t.Helper()
	req := bringUpRequest(t, scope)
	name := containerName("demo", scope, "db")
	// existing is a container that matches the step, unless a test changes it.
	existing := func(running bool) container.Container {
		return container.Container{
			ID: "abc123", Running: running, Exited: !running, ImageID: testImageID,
			Labels: map[string]string{container.LabelSpec: bringUpSpec(t, req)},
		}
	}
	// replaces runs the call against the container, which it must remove by
	// name and replace with a new one, and returns what the call logged.
	replaces := func(t *testing.T, rt fakeRuntime, current container.Container) string {
		t.Helper()
		var calls []string
		first := true
		rt.inspect = func(context.Context, string) (container.Container, error) {
			if first {
				first = false
				return current, nil
			}
			return container.Container{ID: "new456", Running: true}, nil
		}
		rt.remove = func(_ context.Context, removed string) error {
			assert.Equal(t, name, removed)
			calls = append(calls, "remove")
			return nil
		}
		rt.run = func(_ context.Context, spec container.RunSpec) (string, error) {
			calls = append(calls, "run")
			assert.Equal(t, bringUpSpec(t, req), spec.Labels[container.LabelSpec])
			return "new456", nil
		}
		useFakeRuntime(t, rt)
		out := &recordingEmitter{}

		res, err := call(t.Context(), req, out)

		require.NoError(t, err)
		assert.Equal(t, []string{"remove", "run"}, calls)
		assert.Equal(t, "new456", res.Outputs["id"].Reveal())
		assert.Empty(t, res.Ownership)
		return strings.Join(out.logs, "\n")
	}

	t.Run("creates a missing container without removing anything", func(t *testing.T) {
		var calls []string
		first := true
		useFakeRuntime(t, fakeRuntime{
			remove: func(context.Context, string) error { calls = append(calls, "remove"); return nil },
			run: func(_ context.Context, spec container.RunSpec) (string, error) {
				calls = append(calls, "run")
				assert.Equal(t, bringUpSpec(t, req), spec.Labels[container.LabelSpec])
				return "abc123", nil
			},
			inspect: func(context.Context, string) (container.Container, error) {
				if first {
					first = false
					return container.Container{}, container.ErrNotFound
				}
				return container.Container{Running: true}, nil
			},
		})

		_, err := call(t.Context(), req, &noopEmitter{})

		require.NoError(t, err)
		assert.Equal(t, []string{"run"}, calls)
	})

	t.Run("reuses a running container that matches", func(t *testing.T) {
		useFakeRuntime(t, fakeRuntime{
			inspect: func(context.Context, string) (container.Container, error) { return existing(true), nil },
			remove:  func(context.Context, string) error { t.Fatal("must not remove"); return nil },
			run:     func(context.Context, container.RunSpec) (string, error) { t.Fatal("must not run"); return "", nil },
			start:   func(context.Context, string) error { t.Fatal("must not start"); return nil },
		})
		out := &recordingEmitter{}

		res, err := call(t.Context(), req, out)

		require.NoError(t, err)
		assert.Equal(t, "abc123", res.Outputs["id"].Reveal())
		assert.Contains(t, out.logs, "reusing "+name)
		assert.Empty(t, res.Ownership)
	})

	t.Run("starts a stopped container that matches by ID", func(t *testing.T) {
		started := ""
		running := false
		useFakeRuntime(t, fakeRuntime{
			inspect: func(context.Context, string) (container.Container, error) { return existing(running), nil },
			start:   func(_ context.Context, id string) error { started, running = id, true; return nil },
			remove:  func(context.Context, string) error { t.Fatal("must not remove"); return nil },
		})

		_, err := call(t.Context(), req, &noopEmitter{})

		require.NoError(t, err)
		assert.Equal(t, "abc123", started)
	})

	t.Run("replaces a container with other settings", func(t *testing.T) {
		current := existing(true)
		current.Labels[container.LabelSpec] = "old"
		assert.Contains(t, replaces(t, fakeRuntime{}, current), "replacing "+name+": its settings changed")
	})

	t.Run("replaces a container that kevin did not create", func(t *testing.T) {
		assert.Contains(t, replaces(t, fakeRuntime{}, container.Container{ID: "x", Running: true}), "replacing "+name+": kevin did not create it")
	})

	t.Run("replaces a stopped container with other settings", func(t *testing.T) {
		current := existing(false)
		current.Labels[container.LabelSpec] = "old"
		replaces(t, fakeRuntime{start: func(context.Context, string) error { t.Fatal("must not start"); return nil }}, current)
	})

	t.Run("replaces a container made from another image", func(t *testing.T) {
		current := existing(true)
		current.ImageID = "sha256:old"
		assert.Contains(t, replaces(t, fakeRuntime{}, current), "its image changed")
	})

	t.Run("replaces a container whose image the engine cannot show", func(t *testing.T) {
		rt := fakeRuntime{imageID: func(context.Context, string) (string, error) { return "", assert.AnError }}
		out := replaces(t, rt, existing(true))
		assert.Contains(t, out, "replacing "+name+": its image is not available")
		assert.NotContains(t, out, assert.AnError.Error())
	})

	t.Run("asks for the image that the step names", func(t *testing.T) {
		var asked string
		useFakeRuntime(t, fakeRuntime{
			inspect: func(context.Context, string) (container.Container, error) { return existing(true), nil },
			imageID: func(_ context.Context, image string) (string, error) { asked = image; return testImageID, nil },
		})

		_, err := call(t.Context(), req, &noopEmitter{})

		require.NoError(t, err)
		assert.Equal(t, "postgres:17", asked)
	})

	t.Run("a failing removal is an error and creates nothing", func(t *testing.T) {
		current := existing(true)
		current.Labels[container.LabelSpec] = "old"
		useFakeRuntime(t, fakeRuntime{
			inspect: func(context.Context, string) (container.Container, error) { return current, nil },
			remove:  func(context.Context, string) error { return assert.AnError },
			run:     func(context.Context, container.RunSpec) (string, error) { t.Fatal("must not run"); return "", nil },
		})

		_, err := call(t.Context(), req, &noopEmitter{})

		require.ErrorIs(t, err, assert.AnError)
	})

	t.Run("an inspect failure is an error, not a creation", func(t *testing.T) {
		useFakeRuntime(t, fakeRuntime{
			inspect: func(context.Context, string) (container.Container, error) {
				return container.Container{}, assert.AnError
			},
			remove: func(context.Context, string) error { t.Fatal("must not remove"); return nil },
			run:    func(context.Context, container.RunSpec) (string, error) { t.Fatal("must not run"); return "", nil },
		})

		_, err := call(t.Context(), req, &noopEmitter{})

		require.ErrorIs(t, err, assert.AnError)
	})
}

// recordingEmitter is a noopEmitter that keeps what the step logs.
type recordingEmitter struct {
	noopEmitter

	logs []string
}

func (e *recordingEmitter) Log(_, line string) { e.logs = append(e.logs, line) }

// ensurer is the step's Ensure, as the SDK's typed adapter exposes it.
func ensurer(t *testing.T) plugin.Ensurer { //nolint:ireturn // the adapter is the SDK contract
	t.Helper()
	e, ok := plugin.Typed(schema, Container{}).(plugin.Ensurer)
	require.True(t, ok)
	return e
}
