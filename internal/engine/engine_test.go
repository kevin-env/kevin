package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/plugins/builtin"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/proxy"
	"github.com/kevin-env/kevin/internal/relay/relaytest"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/statedir"
	"github.com/kevin-env/kevin/internal/step"
	"github.com/kevin-env/kevin/plugin"
)

// proxyBlock is a "proxy: {listen: ..., gateway_port: ..., egress: deny:
// ...}\nconsole: listen: ...\n" CUE snippet naming freshly reserved, free
// ports and a deny default, not concrete values - proxy.listen,
// proxy.gateway_port, console.listen, and proxy.egress.deny all carry no
// schema default, so every fixture that reaches config.Config() needs
// these, but a body that sets its own value for any of the four must
// still be able to unify its concrete value over this block's default
// instead of conflicting with it.
func proxyBlock(t *testing.T) string {
	t.Helper()
	_, gatewayPort, err := net.SplitHostPort(freeAddr(t))
	require.NoError(t, err)
	return "proxy: {listen: string | *" + strconv.Quote(freeAddr(t)) + ", gateway_port: int | *" + gatewayPort + ", egress: deny: bool | *true}\n" +
		"console: listen: string | *" + strconv.Quote(freeAddr(t)) + "\n"
}

// watcher collects the engine output. When the environment is up, watcher
// cancels the run. Thus a test needs no timer.
type watcher struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	until   string
	cancel  context.CancelFunc
	changed chan struct{}
}

func (w *watcher) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buf.Write(p)
	if w.changed != nil {
		close(w.changed)
		w.changed = nil
	}
	if w.until != "" && strings.Contains(w.buf.String(), w.until) {
		w.until = ""
		w.cancel()
	}
	return n, err
}

func (w *watcher) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// getVia issues a GET request to rawURL through client.
func getVia(t *testing.T, client *http.Client, rawURL string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	return client.Do(req)
}

// freeAddr finds a free TCP port and returns its address. A race remains
// between the close and the caller's bind, but the risk is small enough for a
// test.
func freeAddr(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

// waitForCount waits until w contains at least n occurrences of substr.
// A timeout below minWait is raised to it: a wait ends the moment its line
// appears, so a long one costs nothing, and a short one only fails on a busy host.
func waitForCount(t *testing.T, w *watcher, substr string, n int, timeout time.Duration) {
	t.Helper()
	const minWait = 3 * time.Minute
	timer := time.NewTimer(max(timeout, minWait))
	defer timer.Stop()
	for {
		w.mu.Lock()
		if strings.Count(w.buf.String(), substr) >= n {
			w.mu.Unlock()
			return
		}
		if w.changed == nil {
			w.changed = make(chan struct{})
		}
		changed := w.changed
		w.mu.Unlock()
		select {
		case <-changed:
		case <-timer.C:
			require.FailNowf(t, "output wait timed out", "waiting for %dx %q; got:\n%s", n, substr, w.String())
		}
	}
}

func TestWaitForCount(t *testing.T) {
	t.Run("reads existing output", func(t *testing.T) {
		w := &watcher{}
		_, err := w.Write([]byte("a ready\nb ready"))
		require.NoError(t, err)
		waitForCount(t, w, "ready", 2, time.Second)
	})

	t.Run("waits across partial writes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := &watcher{}
			done := make(chan struct{})
			go func() {
				synctest.Wait()
				for _, chunk := range []string{"ready", " rea"} {
					_, err := w.Write([]byte(chunk))
					assert.NoError(t, err)
					synctest.Wait()
					select {
					case <-done:
						assert.Fail(t, "returned before the second occurrence")
					default:
					}
				}
				_, err := w.Write([]byte("dy"))
				assert.NoError(t, err)
			}()
			waitForCount(t, w, "ready", 2, time.Second)
			close(done)
		})
	})
}

// getPage fetches the console's page over base.
func getPage(t *testing.T, client *http.Client, base string) string {
	t.Helper()
	resp, err := getVia(t, client, base+"/")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(body)
}

// postRerun calls the console's rerun endpoint for step, the same request the
// sidebar's Rerun buttons send.
func postRerun(t *testing.T, client *http.Client, base, step string, cascade bool) {
	t.Helper()
	form := url.Values{"cascade": {strconv.FormatBool(cascade)}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		base+"/steps/"+step+"/rerun", strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
}

// configDir writes src as a kevin.cue in a fresh temporary directory, and
// returns the directory. Unlike project, it adds nothing of its own - a case
// that must control every field of the config (a nonexistent plugin binary,
// a reserved namespace) uses this instead.
func configDir(t *testing.T, src string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kevin.cue"), []byte(src), 0o600))
	return dir
}

// runEnv runs dir's environment in the env scope with no events sink, for a
// case that only checks the returned error.
func runEnv(t *testing.T, dir string) error {
	t.Helper()
	return Run(t.Context(), Options{Dir: dir, Mode: RunEnvironment})
}

// TestMain points relay.Ref at relaytest.Tag for every test in this
// package: Run always starts a relay, and internal/version.VERSION in this
// checkout still names the last real release, so the unoverridden default
// would resolve to that released image instead of the one a test builds
// from source with relaytest.UseDevImage - silently talking to a relay that
// predates whatever relay-side change is still unreleased on this branch.
// Setting this here, once, covers every test that calls Run() even
// indirectly, not just the ones that remember to call requireRelay first.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "plugin" && os.Args[2] == "run" && os.Args[3] == "builtin" {
		plugin.Serve(builtin.Provider())
		return
	}
	_ = os.Setenv("KEVIN_RELAY_IMAGE", relaytest.Tag)
	os.Exit(m.Run())
}

func TestRerunStep(t *testing.T) {
	t.Run("rejects an unknown step without recording it", func(t *testing.T) {
		store := session.NewStore()
		r := &run{
			store: store,
			cfg:   &config.Config{Env: map[string]config.Step{"web": {}}},
			graph: envGraph(map[string]config.Step{"web": {}}, nil),
		}

		err := r.RerunStep(t.Context(), "nope", false)

		require.ErrorIs(t, err, session.ErrUnknownStep)
		assert.Empty(t, store.Snapshot().Steps)
	})
}

func TestWarnDenied(t *testing.T) {
	start := time.Now()
	newRun := func(requests ...session.Request) (*run, *bytes.Buffer) {
		var events bytes.Buffer
		store := session.NewStore()
		for _, req := range requests {
			store.Record(req)
		}
		return &run{store: store, events: &events}, &events
	}

	t.Run("names each denied host once", func(t *testing.T) {
		r, events := newRun(
			session.Request{Time: start.Add(time.Second), Denied: true, Host: "registry-1.docker.io"},
			session.Request{Time: start.Add(2 * time.Second), Denied: true, Host: "registry-1.docker.io"},
			session.Request{Time: start.Add(3 * time.Second), Denied: true, Host: "auth.docker.io"},
		)

		r.warnDenied(t.Context(), "cluster", start)

		out := events.String()
		assert.Contains(t, out, "the proxy denied requests to registry-1.docker.io, auth.docker.io while cluster was starting")
		assert.Contains(t, out, "proxy.egress.allow")
	})

	t.Run("ignores requests that were allowed or came before start", func(t *testing.T) {
		r, events := newRun(
			session.Request{Time: start.Add(-time.Second), Denied: true, Host: "stale.example.com"},
			session.Request{Time: start.Add(time.Second), Host: "allowed.example.com"},
		)

		r.warnDenied(t.Context(), "cluster", start)

		assert.Empty(t, events.String())
	})

	t.Run("a canceled run is not a denial problem", func(t *testing.T) {
		r, events := newRun(session.Request{Time: start.Add(time.Second), Denied: true, Host: "registry-1.docker.io"})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		r.warnDenied(ctx, "cluster", start)

		assert.Empty(t, events.String())
	})
}

// TestExportCrossScopeStepRetriesAfterFailure proves a failed
// exportCrossScopeStep call - such as one whose context a dropped
// console/MCP rerun request canceled mid-flight - never poisons a later,
// independent call for the same setup step. singleflight.Group forgets a
// call once it completes, unlike the sync.OnceValues this once used, which
// would have cached the failure for the rest of the run.
func TestExportCrossScopeStepRetriesAfterFailure(t *testing.T) {
	plugin := newMockstepPlugin(t)
	plugin.EXPECT().Export(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, _ step.ExportRequest) (step.ExportResult, error) {
			if err := ctx.Err(); err != nil {
				return step.ExportResult{}, err
			}
			return step.ExportResult{Out: output.Map{"greeting": {String: "from-setup"}}}, nil
		})
	cfg := &config.Config{Setup: map[string]config.Step{"cluster": {Uses: config.StepRef{Plugin: "echo", Step: "echo"}}}}
	r := &run{
		cfg:     cfg,
		graph:   graphOf(t, cfg),
		plugins: map[string]stepPlugin{"echo": plugin},
		caps:    map[string]launcher.Info{"echo": {Steps: []launcher.StepInfo{{Name: "echo", Export: true}}}},
		env:     step.Env{},
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := r.exportCrossScopeStep(canceledCtx, "cluster")
	require.Error(t, err, "a canceled context must fail the call")

	exported, err := r.exportCrossScopeStep(t.Context(), "cluster")
	require.NoError(t, err, "a later call with a healthy context must not see the earlier failure")
	assert.Equal(t, output.Value{String: "from-setup"}, exported.Outputs["greeting"])
}

// TestRunRejectsInvalidConfiguration covers the ways Run fails before any
// plugin runs or docker is touched: a plugin that will not start, a reserved
// namespace, an unknown plugin, a missing file, an unwritable workspace.
func TestRunRejectsInvalidConfiguration(t *testing.T) {
	t.Run("reports a plugin that will not start", func(t *testing.T) {
		dir := configDir(t, proxyBlock(t)+`
plugins: echo: cmd: "/nonexistent/kevin-plugin-echo"
env: a: uses: "echo:echo"
`)
		err := runEnv(t, dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "echo")
	})

	t.Run("starts only the plugins that steps reference", func(t *testing.T) {
		dir := configDir(t, proxyBlock(t)+`
plugins: {
	echo:    cmd: "/nonexistent/kevin-plugin-echo"
	unused: cmd: "/nonexistent/kevin-plugin-unused"
}
env: a: uses: "echo:echo"
`)
		err := runEnv(t, dir)
		require.Error(t, err, "echo still fails to start, and that failure must reach the caller")
		assert.Contains(t, err.Error(), "echo")
		assert.NotContains(t, err.Error(), "unused",
			"a declared plugin that no step references must never start")
	})

	t.Run("a run without a mode", func(t *testing.T) {
		err := Run(t.Context(), Options{})

		require.ErrorContains(t, err, "needs a mode")
	})

	t.Run("rejects a reserved namespace before launching anything", func(t *testing.T) {
		dir := configDir(t, proxyBlock(t)+`
plugins: "kevin": cmd: "echo"
env: a: uses: "kevin:thing"
`)
		err := runEnv(t, dir)
		require.ErrorIs(t, err, config.ErrReservedNamespace,
			"a reserved namespace must fail before the engine ever launches the entry")
	})

	t.Run("rejects a step naming an undeclared plugin", func(t *testing.T) {
		dir := configDir(t, proxyBlock(t)+`
env: a: uses: "nope:echo"
`)
		require.ErrorIs(t, runEnv(t, dir), config.ErrUnknownPlugin)
	})

	t.Run("reports a missing config file", func(t *testing.T) {
		require.ErrorIs(t, runEnv(t, t.TempDir()), config.ErrNotFound)
	})

	// "reports a workspace creation failure" forces MkdirAll to fail: a file
	// sits where the workspace directory must go.
	t.Run("reports a workspace creation failure", func(t *testing.T) {
		dir := configDir(t, proxyBlock(t)+"env: {}\n")
		require.NoError(t, os.WriteFile(filepath.Join(dir, statedir.WorkspaceDir), []byte("not a directory"), 0o600))

		err := runEnv(t, dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), statedir.WorkspaceDir)
	})
}

// TestRunOnEvent covers what Run's real plugins never trigger through the
// black-box scenarios above: a progress event with a nonzero total. The echo
// fixture plugin always reports Total: 0.
func TestRunOnEvent(t *testing.T) {
	tests := []struct {
		name string
		ev   func(step.Events)
		want string
	}{
		{
			// A log line goes to the console and the durable log file, not
			// the terminal writer.
			name: "a log line",
			ev:   func(e step.Events) { e.Log("stdout", "hello", time.Time{}) },
			want: "",
		},
		{
			name: "progress with no total",
			ev:   func(e step.Events) { e.Progress("waiting", 0, 0) },
			want: fmt.Sprintf("%-16s %s\n", "step", "waiting"),
		},
		{
			name: "progress with a total",
			ev:   func(e step.Events) { e.Progress("copying", 3, 10) },
			want: fmt.Sprintf("%-16s %s\n", "step", "copying (3/10)"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			r := &run{
				events:  &buf,
				store:   session.NewStore(),
				stepLog: slog.New(slog.DiscardHandler),
			}
			tt.ev(r.onEvent(envID("step")))
			assert.Equal(t, tt.want, buf.String())
		})
	}
}

func TestProxyEnvKeepsInternalTrafficOffTheProxy(t *testing.T) {
	env := proxyEnv("172.18.0.2:3128", "kevin-demo", []string{"web", "api"})

	endpoint := "http://172.18.0.2:3128"
	assert.Equal(t, endpoint, env["HTTP_PROXY"])
	assert.Equal(t, endpoint, env["HTTPS_PROXY"])
	assert.Equal(t, env["HTTP_PROXY"], env["http_proxy"], "some images read the lowercase name only")

	// A workload reaches the proxy through the relay, and no name of the host
	// takes part.
	assert.NotContains(t, env["NO_PROXY"], "host.docker.internal")

	for _, direct := range []string{"localhost", "127.0.0.1", "kevin-demo", ".svc", ".cluster.local"} {
		assert.Contains(t, env["NO_PROXY"], direct,
			"%s must not loop back through the proxy", direct)
	}

	// A step reaches another by step name on the docker network. The proxy
	// runs outside that network and cannot resolve the name.
	for _, step := range []string{"web", "api"} {
		assert.Contains(t, env["NO_PROXY"], step,
			"a workload must reach step %q directly", step)
	}
	assert.Equal(t, env["NO_PROXY"], env["no_proxy"])
}

func TestNetworkNameCarriesTheProject(t *testing.T) {
	assert.Equal(t, "kevin-demo", networkName("demo"))
	assert.NotEqual(t, networkName("a"), networkName("b"))
}

func TestEnvironment(t *testing.T) {
	cfg := &config.Config{Project: "demo", Dir: t.TempDir(), Domain: "kevin.test"}
	live := &liveServices{ProxyAddr: "127.0.0.1:8080", ConsoleAddr: "127.0.0.1:9090", Relay: "10.0.0.2:1", RelayProxy: "10.0.0.2:3128"}

	t.Run("a session adds only the live fields", func(t *testing.T) {
		bare := environment(cfg, step.EnginePodman, nil)
		full := environment(cfg, step.EnginePodman, live)

		assert.Empty(t, bare.HTTPProxyAddr)
		assert.Empty(t, bare.ProxyEnv)
		assert.Equal(t, "127.0.0.1:8080", full.HTTPProxyAddr)
		assert.Equal(t, "10.0.0.2:1", full.Relay)

		full.HTTPProxyAddr, full.ConsoleAddr, full.ProxyEnv, full.Relay = "", "", nil, ""
		assert.Equal(t, bare, full)
	})

	t.Run("names no scope, and a request names its node's", func(t *testing.T) {
		env := environment(cfg, step.EnginePodman, nil)

		assert.False(t, env.Scope.Valid(), "Configure applies to both scopes")
		assert.Equal(t, step.EnginePodman, env.Engine)
		assert.Equal(t, networkName("demo"), env.Network)
		r := &run{env: env}
		assert.Equal(t, config.ScopeSetup, r.envFor(config.StepID{Scope: config.ScopeSetup, Name: "a"}).Scope)
	})
}

// gatewayRuntime is a gatewayLookup double whose network has a fixed gateway.
type gatewayRuntime struct {
	gateway    container.Gateway
	gatewayErr error
}

func (g gatewayRuntime) NetworkGateway(context.Context, string) (container.Gateway, error) {
	return g.gateway, g.gatewayErr
}

// freeLoopbackAddr returns a loopback address that nothing listens on.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

// bindGatewayPort reserves a free port on the gateway address and reports
// it, or skips the test - Docker Desktop's VM on macOS/Windows makes the
// gateway address unbindable from the host at all (EADDRNOTAVAIL), the
// same case startProxy itself falls back on.
func bindGatewayPort(t *testing.T, gateway netip.Addr) net.Listener {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", net.JoinHostPort(gateway.String(), "0"))
	if err != nil && errors.Is(err, syscall.EADDRNOTAVAIL) {
		t.Skip("the gateway address is not bindable from the host here:", err)
	}
	require.NoError(t, err)
	return ln
}

// mustPort parses the port out of addr, failing the test if it doesn't.
func mustPort(t *testing.T, addr string) int {
	t.Helper()
	_, portStr, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	return port
}

func TestEventsWriter(t *testing.T) {
	t.Run("prefers a caller-supplied writer", func(t *testing.T) {
		w := &os.File{}
		assert.Same(t, w, eventsWriter(Options{Events: w}, true),
			"a caller-supplied writer wins even when termui would otherwise own the terminal")
		assert.Same(t, w, eventsWriter(Options{Events: w}, false))
	})

	t.Run("discards when live and unset", func(t *testing.T) {
		assert.Equal(t, io.Discard, eventsWriter(Options{}, true),
			"termui's live block already shows this information")
	})

	t.Run("falls back to stderr when not live", func(t *testing.T) {
		assert.Equal(t, os.Stderr, eventsWriter(Options{}, false))
	})
}

func TestInputsFor(t *testing.T) {
	backend := []step.Container{{ID: "abc", Name: "kevin-demo-backend"}}
	cluster := []step.Container{{ID: "def", Name: "kevin-demo-cluster-worker"}}
	app := envID("app")

	t.Run("a same-scope need with containers contributes an entry", func(t *testing.T) {
		r := &run{}
		r.state.SetContainers(envID("backend"), backend)
		r.state.SetSystem(envID("backend"), output.Map{"forward_http": {String: "127.0.0.1:1"}})

		got := r.inputsFor(app, map[config.StepID]output.Map{envID("backend"): {"k": {String: "v"}}})
		assert.Equal(t, map[string]output.Map{"backend": {"k": {String: "v"}}}, got.Needs)
		assert.Empty(t, got.Setup)
		assert.Equal(t, map[string]output.Map{"backend": {"forward_http": {String: "127.0.0.1:1"}}}, got.System)
		assert.Equal(t, []step.StepContainers{{Scope: config.ScopeEnv, Step: "backend", Containers: backend}}, got.Containers)
	})

	t.Run("a same-scope need with no containers contributes nothing", func(t *testing.T) {
		r := &run{}
		got := r.inputsFor(app, map[config.StepID]output.Map{envID("waiter"): {}})
		assert.Empty(t, got.Containers)
	})

	t.Run("a setup need of an env node keeps the setup scope", func(t *testing.T) {
		r := &run{}
		setup := config.StepID{Scope: config.ScopeSetup, Name: "cluster"}
		r.state.SetContainers(setup, cluster)
		got := r.inputsFor(app, map[config.StepID]output.Map{setup: {"name": {String: "c"}}})
		assert.Empty(t, got.Needs)
		assert.Equal(t, map[string]output.Map{"cluster": {"name": {String: "c"}}}, got.Setup)
		assert.Equal(t, map[string]output.Map{"setup.cluster": {"name": {String: "c"}}}, got.wireDeps())
		assert.Equal(t, []step.StepContainers{{Scope: config.ScopeSetup, Step: "cluster", Containers: cluster}}, got.Containers)
	})

	t.Run("a dependency absent from deps contributes nothing", func(t *testing.T) {
		r := &run{}
		r.state.SetContainers(envID("backend"), backend)
		r.state.SetSystem(envID("backend"), output.Map{"forward_http": {String: "127.0.0.1:1"}})
		assert.Equal(t, nodeInputs{}, r.inputsFor(app, nil))
	})
}

func TestClearFaults(t *testing.T) {
	t.Run("clearFaults on a step that applied none never touches the relay", func(t *testing.T) {
		// r.relay is nil here - a call into it would panic, proving
		// clearFaults returns before dereferencing it when there is
		// nothing recorded for name.
		r := &run{}
		r.clearFaults(t.Context(), envID("never-applied-anything"))
	})
}

type fakeForward struct{ closed int }

func (f *fakeForward) Addr() net.Addr { return &net.TCPAddr{} }
func (f *fakeForward) Close() error   { f.closed++; return nil }

func TestCloseStepForwards(t *testing.T) {
	t.Run("closeStepForwards closes only that step's forwards", func(t *testing.T) {
		r := &run{}
		web, db := &fakeForward{}, &fakeForward{}
		r.addForward(envID("web"), web)
		r.addForward(envID("db"), db)

		r.closeStepForwards(envID("web"))
		assert.Equal(t, 1, web.closed)
		assert.Equal(t, 0, db.closed)

		require.NoError(t, r.closeForwards())
		assert.Equal(t, 1, web.closed, "a closed forward is not closed again")
		assert.Equal(t, 1, db.closed)
	})
}

func TestMergeStepProperty(t *testing.T) {
	ref := config.StepRef{Plugin: "echo", Step: "echo"}

	t.Run("adds a required step string property", func(t *testing.T) {
		out, err := mergeStepProperty([]byte(`{"type":"object","properties":{"sql":{"type":"string"}},"required":["sql"]}`), ref)
		require.NoError(t, err)

		var doc struct {
			Properties map[string]struct {
				Type string `json:"type"`
			} `json:"properties"`
			Required []string `json:"required"`
		}
		require.NoError(t, json.Unmarshal(out, &doc))
		assert.Equal(t, "string", doc.Properties["step"].Type)
		assert.Equal(t, "string", doc.Properties["sql"].Type, "the plugin's own properties stay")
		assert.ElementsMatch(t, []string{"sql", "step"}, doc.Required)
	})

	t.Run("builds a schema when the plugin declares none", func(t *testing.T) {
		out, err := mergeStepProperty(nil, ref)
		require.NoError(t, err)
		var doc struct {
			Required []string `json:"required"`
		}
		require.NoError(t, json.Unmarshal(out, &doc))
		assert.Equal(t, []string{"step"}, doc.Required)
	})
}

type mockFailureRecorder struct{ errors chan string }

func (*mockFailureRecorder) Logf(string, ...any) {}
func (r *mockFailureRecorder) Errorf(format string, args ...any) {
	r.errors <- fmt.Sprintf(format, args...)
}
func (*mockFailureRecorder) FailNow() { panic("underlying FailNow called") }

func TestWorkerMockFailure(t *testing.T) {
	recorder := &mockFailureRecorder{errors: make(chan string, 1)}
	var m mock.Mock
	workerMock(recorder, &m)
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		m.MethodCalled("unexpected")
	}()
	select {
	case recovered := <-done:
		assert.Equal(t, "unexpected mock call", recovered)
		select {
		case message := <-recorder.errors:
			assert.Contains(t, message, "unexpected")
		default:
			t.Error("mock failure was not reported")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("unexpected mock call did not return")
	}
}

type workerMockT struct{ mock.TestingT }

func (workerMockT) FailNow() { panic("unexpected mock call") }

func workerMock(t mock.TestingT, mocks ...*mock.Mock) {
	for _, m := range mocks {
		m.Test(workerMockT{t})
	}
}

// newUpRun builds a run whose single step "a" uses the given plugin, relay
// and route table, with no process, proxy or docker daemon behind them.
func newUpRun(t *testing.T, plugin stepPlugin, routes routeTable, rl trafficRelay) *run {
	t.Helper()
	if m, ok := plugin.(*mockstepPlugin); ok {
		workerMock(t, &m.Mock)
	}
	if m, ok := routes.(*mockrouteTable); ok {
		workerMock(t, &m.Mock)
	}
	if m, ok := rl.(*mocktrafficRelay); ok {
		workerMock(t, &m.Mock)
	}
	steps := map[string]config.Step{"a": {Uses: config.StepRef{Plugin: "echo", Step: "echo"}}}
	r := &run{
		cfg:     &config.Config{Env: steps},
		graph:   envGraph(steps, nil),
		plugins: map[string]stepPlugin{"echo": plugin},
		proxy:   routes,
		relay:   rl,
		env:     step.Env{},
		events:  io.Discard,
		stepLog: slog.New(slog.DiscardHandler),
	}
	r.store = session.NewStore()
	require.NoError(t, r.registerSteps(r.store))
	return r
}

// configuredRun reads a real environment file but isolates step execution from
// the plugin protocol and the container daemon.
func configuredRun(t *testing.T, body string) (*run, *mockstepPlugin) {
	t.Helper()
	dir := configDir(t, proxyBlock(t)+"plugins: echo: cmd: \"unused\"\nenv: {}\n"+body)
	file, err := config.Load(dir, "", nil)
	require.NoError(t, err)
	require.NoError(t, file.Validate(map[string]config.PluginSchemas{"echo": {Steps: map[string][]byte{"echo": []byte(`#Config: {...}`)}}}))
	cfg, err := file.Config()
	require.NoError(t, err)
	plugin := newMockstepPlugin(t)
	routes := newMockrouteTable(t)
	rl := newMocktrafficRelay(t)
	workerMock(t, &plugin.Mock, &routes.Mock, &rl.Mock)
	routes.EXPECT().SetEgress(mock.Anything, mock.Anything).Return().Maybe()
	routes.EXPECT().SetRoutes(mock.Anything, mock.Anything).Return().Maybe()
	routes.EXPECT().ClearStep(mock.Anything).Return().Maybe()
	r := &run{
		cfg: cfg, graph: graphOf(t, cfg),
		plugins: map[string]stepPlugin{"echo": plugin}, proxy: routes,
		relay: rl, store: session.NewStore(), events: io.Discard,
		stepLog: slog.New(slog.DiscardHandler), project: statedir.For(dir, "").Vars(),
		caps: map[string]launcher.Info{"echo": {Steps: []launcher.StepInfo{{Name: "echo", Down: true}}}},
	}
	require.NoError(t, r.registerSteps(r.store))
	return r, plugin
}

func TestMaxParallel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, plugin := configuredRun(t, `engine: max_parallel: 1
env: {a: uses: "echo:echo", b: uses: "echo:echo", c: {uses: "echo:echo", needs: ["a", "b"]}}`)
		entered := make(chan string, 3)
		release := make(chan struct{})
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
			entered <- req.Step
			<-release
			return step.Result{}, nil
		}).Times(3)
		done := make(chan error, 1)
		go func() { done <- r.up(t.Context()) }()
		first := <-entered
		assert.Contains(t, []string{"a", "b"}, first)
		synctest.Wait()
		select {
		case name := <-entered:
			require.FailNowf(t, "steps overlap", "%s and %s", name, first)
		default:
		}
		release <- struct{}{}
		second := <-entered
		assert.NotEqual(t, first, second)
		assert.Contains(t, []string{"a", "b"}, second)
		synctest.Wait()
		select {
		case name := <-entered:
			require.FailNowf(t, "steps overlap", "%s and %s", name, second)
		default:
		}
		release <- struct{}{}
		assert.Equal(t, "c", <-entered)
		release <- struct{}{}
		require.NoError(t, <-done)
	})
}

func TestDownRendering(t *testing.T) {
	r, plugin := configuredRun(t, `env: {a: uses: "echo:echo", b: {uses: "echo:echo", needs: ["a"], with: message: "bye ${needs.a.out.greeting}"}}`)
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
		if req.Step == "a" {
			return step.Result{Outputs: output.Map{"greeting": {String: "hi"}}}, nil
		}
		return step.Result{}, nil
	}).Times(2)
	plugin.EXPECT().Down(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.DownRequest, _ step.Events) error {
		if req.Step == "b" {
			assert.JSONEq(t, `{"message":"bye hi"}`, string(req.Config))
		}
		return nil
	}).Times(2)
	require.NoError(t, r.up(t.Context()))
	require.NoError(t, r.down(t.Context(), config.ScopeEnv))
}

func TestProjectRendering(t *testing.T) {
	r, plugin := configuredRun(t, `env: a: {uses: "echo:echo", with: message: "cert=${project.root_cert}"}`)
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
		assert.JSONEq(t, `{"message":`+strconv.Quote("cert="+statedir.ForUser().RootCert())+"}", string(req.Config))
		return step.Result{}, nil
	}).Once()
	require.NoError(t, r.up(t.Context()))
}

func TestStepInputsOutputs(t *testing.T) {
	r, plugin := configuredRun(t, `env: {a: {uses: "echo:echo", with: {message: "A", secret: "sh0uldb3hidden"}}, b: {uses: "echo:echo", needs: ["a"], with: message: "hello ${needs.a.out.greeting}"}}`)
	r.caps["echo"] = launcher.Info{Steps: []launcher.StepInfo{{Name: "echo", Schema: []byte(`#Config: {message?: string, secret?: string @sensitive()}`)}}}
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{Outputs: output.Map{"greeting": {String: "hi"}}}, nil).Times(2)
	require.NoError(t, r.up(t.Context()))
	rows := r.store.Snapshot().Steps
	require.Len(t, rows, 2)
	assert.Equal(t, []session.Detail{{Label: "greeting", Value: "hi", Copyable: true}}, rows[0].Outputs)
	assert.Equal(t, []session.Detail{{Label: "message", Value: "A", Copyable: true}, {Label: "secret", Value: "sh0uldb3hidden", Sensitive: true}}, rows[0].Inputs)
	assert.Equal(t, []session.Detail{{Label: "message", Value: "hello hi", Copyable: true}}, rows[1].Inputs)
	page := consolePage(t, r)
	assert.Contains(t, page, `title="hello hi"`)
	assert.Contains(t, page, `title="hi"`)
	assert.Contains(t, page, ">secret<")
	assert.NotContains(t, page, "sh0uldb3hidden")
}

func TestVariables(t *testing.T) {
	r, plugin := configuredRun(t, `variables: {greeting: default: "bye", token: sensitive: true}
env: a: {uses: "echo:echo", with: {message: "${vars.greeting}", export: token: "${vars.token}"}}`)
	require.NoError(t, r.cfg.ResolveVariables(config.VariableInputs{Set: []string{"token=s3cr3t-token"}}))
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
		assert.JSONEq(t, `{"message":"bye","export":{"token":"s3cr3t-token"}}`, string(req.Config))
		return step.Result{}, nil
	}).Once()
	require.NoError(t, r.up(t.Context()))
	assert.Equal(t, []session.Detail{{Label: "export", Value: `{"token":"s3cr3t-token"}`, Sensitive: true}, {Label: "message", Value: "bye", Copyable: true}}, r.store.Snapshot().Steps[0].Inputs)
	page := consolePage(t, r)
	assert.Contains(t, page, `title="bye"`)
	assert.Contains(t, page, ">export<")
	assert.NotContains(t, page, "s3cr3t-token")
}

func TestRunScope(t *testing.T) {
	r, plugin := configuredRun(t, `setup: trust: {uses: "echo:echo", with: message: "installing"}
env: api: {uses: "echo:echo", with: message: "serving"}`)
	r.graph = r.graph.scope(config.ScopeSetup)
	r.store = session.NewStore()
	require.NoError(t, r.registerSteps(r.store))
	plugin.EXPECT().Ensure(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
		assert.Equal(t, "trust", req.Step)
		assert.JSONEq(t, `{"message":"installing"}`, string(req.Config))
		return step.Result{}, nil
	}).Once()
	require.NoError(t, r.up(t.Context()))
}

func TestRunFailure(t *testing.T) {
	r, plugin := configuredRun(t, `env: {a: uses: "echo:echo", boom: {uses: "echo:echo", needs: ["a"]}, next: {uses: "echo:echo", needs: ["boom"]}}`)
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
		if req.Step == "boom" {
			return step.Result{}, assert.AnError
		}
		assert.Equal(t, "a", req.Step)
		return step.Result{}, nil
	}).Times(2)
	plugin.EXPECT().Down(mock.Anything, mock.MatchedBy(func(req step.DownRequest) bool { return req.Step == "a" || req.Step == "boom" }), mock.Anything).Return(nil).Twice()
	require.Error(t, r.up(t.Context()))
	require.Error(t, r.finalStepErr())
	require.NoError(t, r.down(t.Context(), config.ScopeEnv))
	rows := r.store.Snapshot().Steps
	assert.Equal(t, session.Removed, rows[0].State)
	assert.Equal(t, session.Removed, rows[1].State, "a failed Up may have left something behind, so it gets a Down")
	assert.Equal(t, session.Skipped, rows[2].State)
}

func TestStepDetails(t *testing.T) {
	r, plugin := configuredRun(t, `env: a: uses: "echo:echo"`)
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{Details: []step.Detail{{Label: "admin password", Value: output.Value{String: "hunter2"}, Copyable: true}}}, nil).Times(2)
	require.NoError(t, r.up(t.Context()))
	before := r.store.Snapshot().Steps[0].Details
	require.Len(t, before, 1)
	require.NoError(t, r.RerunStep(t.Context(), "a", false))
	assert.Equal(t, before, r.store.Snapshot().Steps[0].Details)
}

func TestExportRendering(t *testing.T) {
	r, plugin := configuredRun(t, `env: {a: uses: "echo:echo", b: {uses: "echo:echo", needs: ["a"], with: export: greeting: "${needs.a.out.greeting}"}}`)
	r.caps["echo"] = launcher.Info{Steps: []launcher.StepInfo{{Name: "echo", Export: true}}}
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{Outputs: output.Map{"greeting": {String: "hi"}}}, nil).Times(2)
	require.NoError(t, r.up(t.Context()))
	plugin.EXPECT().Export(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.ExportRequest) (step.ExportResult, error) {
		assert.Equal(t, "b", req.Step)
		assert.JSONEq(t, `{"export":{"greeting":"hi"}}`, string(req.Config))
		return step.ExportResult{Out: output.Map{"greeting": {String: "hi"}}}, nil
	}).Once()
	out, err := r.Export(t.Context(), "b")
	require.NoError(t, err)
	assert.Equal(t, "hi", out["greeting"].String)
}

func consolePage(t *testing.T, r *run) string {
	t.Helper()
	recorder := httptest.NewRecorder()
	r.newMux(r.cfg, t.TempDir(), newEgressProxy(t), nil).ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	require.Equal(t, http.StatusOK, recorder.Code)
	return recorder.Body.String()
}

// graphOf builds the execution graph of cfg, for a run a test builds by hand.
func graphOf(t *testing.T, cfg *config.Config) *executionGraph {
	t.Helper()
	g, err := newExecutionGraph(cfg)
	require.NoError(t, err)
	return g
}

// addEnvStep adds the env step name to a run built by newUpRun.
func addEnvStep(r *run, name string, s config.Step) {
	r.cfg.Env[name] = s
	r.graph = envGraph(r.cfg.Env, nil)
}

// lifecycleCaps declares echo:echo with Prepare, Ensure and Down.
func lifecycleCaps() map[string]launcher.Info {
	return map[string]launcher.Info{"echo": {Steps: []launcher.StepInfo{{Name: "echo", Prepare: true, Ensure: true, Down: true}}}}
}

// callLog records plugin calls from the walk's goroutines.
type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *callLog) add(call string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, call)
}

func (l *callLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

func TestCombinedRun(t *testing.T) {
	r, plugin := configuredRun(t, `setup: db: {uses: "echo:echo", with: message: "db"}
env: app: {uses: "echo:echo", needs: ["setup.db"], with: message: "host=${setup.db.out.host}"}`)
	r.caps = lifecycleCaps()
	var log callLog
	plugin.EXPECT().Prepare(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest) (step.PrepareResult, error) {
		log.add("prepare " + req.Env.Scope.String() + "." + req.Step)
		return step.PrepareResult{}, nil
	}).Times(2)
	plugin.EXPECT().Ensure(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
		log.add("ensure " + req.Env.Scope.String() + "." + req.Step)
		return step.Result{Outputs: output.Map{"host": {String: "db.internal"}}}, nil
	}).Once()
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
		log.add("up " + req.Env.Scope.String() + "." + req.Step)
		assert.JSONEq(t, `{"message":"host=db.internal"}`, string(req.Config), "the setup output of this run, with no Export")
		assert.Equal(t, output.Map{"host": {String: "db.internal"}}, req.Deps["setup.db"])
		return step.Result{}, nil
	}).Once()

	require.NoError(t, r.up(t.Context()))

	assert.Equal(t, []string{"prepare setup.db", "ensure setup.db", "prepare env.app", "up env.app"}, log.all())
	for _, s := range r.store.Snapshot().Steps {
		assert.Equal(t, session.Ready, s.State, s.ID())
	}
}

func TestEnvDoesNotWaitForSetup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, plugin := configuredRun(t, `setup: slow: uses: "echo:echo"
env: free: uses: "echo:echo"`)
		r.caps = lifecycleCaps()
		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, nil).Times(2)
		setupRunning := make(chan struct{})
		release := make(chan struct{})
		envStarted := make(chan struct{})
		plugin.EXPECT().Ensure(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
			close(setupRunning)
			<-release
			return step.Result{}, nil
		}).Once()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(context.Context, step.UpRequest, step.Events) (step.Result, error) {
			close(envStarted)
			return step.Result{}, nil
		}).Once()
		done := make(chan error, 1)
		go func() { done <- r.up(t.Context()) }()

		<-setupRunning
		<-envStarted
		close(release)
		require.NoError(t, <-done)
	})
}

func TestCombinedRunFailure(t *testing.T) {
	r, plugin := configuredRun(t, `setup: {bad: uses: "echo:echo", ok: uses: "echo:echo"}
env: {dep: {uses: "echo:echo", needs: ["setup.bad"]}, free: uses: "echo:echo"}`)
	r.caps = lifecycleCaps()
	plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, nil).Times(3)
	plugin.EXPECT().Ensure(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
		if req.Step == "bad" {
			return step.Result{}, assert.AnError
		}
		return step.Result{}, nil
	}).Times(2)
	plugin.EXPECT().Up(mock.MatchedBy(func(context.Context) bool { return true }), mock.MatchedBy(func(req step.UpRequest) bool { return req.Step == "free" }), mock.Anything).Return(step.Result{}, nil).Once()

	require.ErrorIs(t, r.up(t.Context()), assert.AnError)

	states := make(map[config.StepID]session.State)
	for _, s := range r.store.Snapshot().Steps {
		states[s.ID()] = s.State
	}
	assert.Equal(t, map[config.StepID]session.State{
		{Scope: config.ScopeSetup, Name: "bad"}: session.Failed,
		{Scope: config.ScopeSetup, Name: "ok"}:  session.Ready,
		envID("dep"):                            session.Skipped,
		envID("free"):                           session.Ready,
	}, states)
}

func TestSameNameAcrossScopes(t *testing.T) {
	r, plugin := configuredRun(t, `setup: web: uses: "echo:echo"
env: web: uses: "echo:echo"`)
	r.caps = lifecycleCaps()
	routes := newMockrouteTable(t)
	workerMock(t, &routes.Mock)
	r.proxy = routes
	for _, scope := range []string{"setup", "env"} {
		routes.EXPECT().SetEgress(scope+".web", []string{scope + ".example.com"}).Return().Times(2)
		routes.EXPECT().SetRoutes(scope+".web", []proxy.Route{{Host: scope + ".test", Upstream: "127.0.0.1:1"}}).Return().Times(2)
	}
	plugin.EXPECT().Prepare(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest) (step.PrepareResult, error) {
		return step.PrepareResult{EgressAllow: []string{req.Env.Scope.String() + ".example.com"}}, nil
	}).Times(4)
	result := func(req step.UpRequest) step.Result {
		scope := req.Env.Scope.String()
		return step.Result{
			Outputs: output.Map{"v": {String: scope}},
			Routes:  []step.Route{{Host: scope + ".test", Upstream: step.Upstream{Addr: "127.0.0.1:1"}}},
		}
	}
	plugin.EXPECT().Ensure(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
		return result(req), nil
	}).Times(2)
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
		return result(req), nil
	}).Times(2)
	setup := config.StepID{Scope: config.ScopeSetup, Name: "web"}

	require.NoError(t, r.up(t.Context()))
	assert.Equal(t, map[config.StepID]output.Map{setup: {"v": {String: "setup"}}, envID("web"): {"v": {String: "env"}}}, r.state.Current())

	require.NoError(t, r.RerunStep(t.Context(), "setup.web", false), "a setup rerun goes through Ensure")
	require.NoError(t, r.RerunStep(t.Context(), "env.web", false), "an env rerun goes through Up")
	require.ErrorIs(t, r.RerunStep(t.Context(), "web", false), config.ErrAmbiguousSelector)
	assert.Equal(t, map[config.StepID]output.Map{setup: {"v": {String: "setup"}}, envID("web"): {"v": {String: "env"}}}, r.state.Current())
}

func TestMaxParallelAcrossScopes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, plugin := configuredRun(t, `engine: max_parallel: 1
setup: s: uses: "echo:echo"
env: e: uses: "echo:echo"`)
		r.caps = lifecycleCaps()
		plugin.EXPECT().Prepare(mock.Anything, mock.Anything).Return(step.PrepareResult{}, nil).Times(2)
		entered := make(chan string, 2)
		release := make(chan struct{})
		call := func(_ context.Context, req step.UpRequest, _ step.Events) (step.Result, error) {
			entered <- req.Env.Scope.String()
			<-release
			return step.Result{}, nil
		}
		plugin.EXPECT().Ensure(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(call).Once()
		plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(call).Once()
		done := make(chan error, 1)
		go func() { done <- r.up(t.Context()) }()

		first := <-entered
		synctest.Wait()
		select {
		case second := <-entered:
			assert.Failf(t, "steps overlap", "%s and %s", first, second)
		default:
		}
		release <- struct{}{}
		second := <-entered
		assert.NotEqual(t, first, second)
		release <- struct{}{}
		require.NoError(t, <-done)
	})
}
