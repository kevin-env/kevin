//go:build integration

package engine

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/internal/relay/relaytest"
	"github.com/kevin-env/kevin/internal/statedir"
	"github.com/kevin-env/kevin/internal/step"
	"github.com/kevin-env/kevin/plugin"
)

// requireRelay skips a test when Docker does not answer, then builds the
// relay image from this checkout.
func requireRelay(t *testing.T) {
	t.Helper()
	requireDocker(t)
	relaytest.UseDevImage(t, plugin.EngineDocker)
}

// TestRunPluginProtocol checks streamed events, provider configuration and type routing.
//
// Tier: integration.
func TestRunPluginProtocol(t *testing.T) {
	t.Run("renders progress and carries the environment", func(t *testing.T) {
		dir := protocolProject(t, `
env: a: {uses: "echo:echo", with: {message: "A", delay: "10ms"}}
`)
		w, err := runProtocolUntil(t, dir, "a                ready")
		require.NoError(t, err)

		assert.Contains(t, w.String(), "a                waiting", "a progress event must reach the output")

		// The engine creates the workspace before it runs any step.
		assert.DirExists(t, filepath.Join(dir, statedir.WorkspaceDir))

		// The authority must exist before a step runs, because a step receives
		// the certificate in its environment.
		assert.FileExists(t, filepath.Join(dir, statedir.WorkspaceDir, statedir.CACertFile))
	})

	t.Run("delivers provider config and metadata", func(t *testing.T) {
		consoleAddr := freeAddr(t)
		dir := protocolProject(t, `console: listen: "`+consoleAddr+`"
variables: greeting: {}
plugins: echo: config: greeting: "${vars.greeting}"
env: a: {uses: "echo:echo", with: {message: "A", secret: "wire-secret", details: [{label: "wire detail", value: "visible detail"}]}}
`)
		ctx, cancel := context.WithCancel(t.Context())
		w := &watcher{}
		done := make(chan error, 1)
		go func() {
			done <- runProtocol(t, ctx, Options{Dir: dir, Scope: config.ScopeEnv, Events: w, Vars: []string{"greeting=hello"}})
		}()
		t.Cleanup(func() { cancel(); assert.NoError(t, <-done) })
		waitForCount(t, w, "a                ready", 1, time.Minute)
		page := getPage(t, &http.Client{Timeout: time.Minute}, "http://"+consoleAddr)
		assert.Contains(t, page, "visible detail")
		assert.Contains(t, w.String(), "a                detail: wire detail")
		assert.Contains(t, page, ">secret<")
		assert.NotContains(t, page, "wire-secret")
		logs, err := os.ReadFile(filepath.Join(dir, statedir.WorkspaceDir, statedir.LogsFile))
		require.NoError(t, err)
		assert.Contains(t, string(logs), "provider greeting: hello")
	})

	t.Run("routes two step types of one plugin to one process", func(t *testing.T) {
		dir := protocolProject(t, `
env: {
	ok:   {uses: "echo:echo", with: message: "OK"}
	probe: {uses: "echo:probe", needs: ["ok"]}
	boom: {uses: "echo:fail", needs: ["probe"]}
 next: {uses: "echo:echo", needs: ["boom"]}

}
`)
		w, err := runProtocolUntil(t, dir, "boom             failed:")
		require.Error(t, err, "the fail step type must fail Up")
		assert.Contains(t, err.Error(), "the fail step always fails, on purpose",
			"the step's human-facing message must reach the terminal instead of its raw error chain")

		out := w.String()
		assert.Contains(t, out, "probe            ready")
		assert.NotContains(t, out, "probe            down")
		assert.Contains(t, out, "ok               removed")
		assert.NotContains(t, out, "boom             removed")
		assert.NotContains(t, out, "next             up")
		assert.Contains(t, out, fmt.Sprintf("%-16s %s", "ok", "ready"),
			"the echo step type must come up in the same run as the fail step type")
	})
	t.Run("NoWait leaves a populated scope", func(t *testing.T) {
		dir := protocolProject(t, `env: a: uses: "echo:echo"`)
		w := &watcher{}
		require.NoError(t, runProtocol(t, t.Context(), Options{Dir: dir, Scope: config.ScopeEnv, NoWait: true, Events: w}))
		assert.Contains(t, w.String(), "a                ready")
		assert.NotContains(t, w.String(), "removed")
	})
	t.Run("Keep leaves a populated setup scope", func(t *testing.T) {
		dir := protocolProject(t, `setup: trust: uses: "echo:echo"
env: api: uses: "echo:echo"`)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w := &watcher{until: "trust            ready", cancel: cancel}
		require.NoError(t, runProtocol(t, ctx, Options{Dir: dir, Scope: config.ScopeSetup, Keep: true, Events: w}))
		assert.Contains(t, w.String(), "trust            ready")
		assert.NotContains(t, w.String(), "api              up")
		assert.NotContains(t, w.String(), "removed")
	})
	t.Run("publishes the relay to the project template scope", func(t *testing.T) {
		dir := protocolProject(t, `env: a: {uses: "echo:echo", with: message: "relay=${project.relay}"}`)
		_, err := runProtocolUntil(t, dir, "a                ready")
		require.NoError(t, err)
		logs, err := os.ReadFile(filepath.Join(dir, statedir.WorkspaceDir, statedir.LogsFile))
		require.NoError(t, err)
		assert.Contains(t, string(logs), "relay=127.0.0.2")
	})
}

// TestRunRemovesAStepThatWasInUpAtCancellation proves a step that is still in
// Up when the run is canceled gets a Down with no outputs, because it may have
// made resources that Up never reported.
func TestRunRemovesAStepThatWasInUpAtCancellation(t *testing.T) {
	dir := protocolProject(t, `
env: {
	a:    {uses: "echo:echo", with: message: "A"}
	slow: {uses: "echo:echo", needs: ["a"], with: {message: "S", delay: "1h"}}
}
`)

	w, err := runProtocolUntil(t, dir, fmt.Sprintf("%-16s %s", "slow", "waiting"))
	require.NoError(t, err)

	out := w.String()
	assert.Contains(t, out, "slow             removed", "the interrupted step must get a Down")
	assert.Contains(t, out, "a                removed")
	logs, readErr := os.ReadFile(filepath.Join(dir, statedir.WorkspaceDir, statedir.LogsFile))
	require.NoError(t, readErr)
	assert.Contains(t, string(logs), "removing slow")
}

// TestRunCrossScopeNeeds covers an env step's needs naming a setup-scope
// step via the "setup.<name>" prefix, resolved through Export rather than
// Up - and each way that resolution can fail.
func TestRunCrossScopeNeeds(t *testing.T) {
	t.Run("delivers setup exports to Up", func(t *testing.T) {
		dir := protocolProject(t, `
setup: cluster: {uses: "echo:echo", with: {export: {greeting: "from-setup", password: "hunter2"}, export_sensitive: ["password"]}}
env: app: {uses: "echo:echo", needs: ["setup.cluster"]}
`)
		_, err := runProtocolUntil(t, dir, fmt.Sprintf("%-16s %s", "app", "ready"))
		require.NoError(t, err)

		logs, err := os.ReadFile(filepath.Join(dir, statedir.WorkspaceDir, statedir.LogsFile))
		require.NoError(t, err)
		assert.Contains(t, string(logs), "saw setup.cluster: map[export_calls:1 greeting:from-setup password:[REDACTED]]")
		assert.NotContains(t, string(logs), "hunter2")
	})

	t.Run("renders a setup step's own with block before exporting it", func(t *testing.T) {
		dir := protocolProject(t, `
setup: cluster: {uses: "echo:echo", with: export: cert: "${project.root_cert}"}
env:   app:     {uses: "echo:echo", needs: ["setup.cluster"], with: message: "${setup.cluster.out.cert}"}
`)
		w, err := runProtocolUntil(t, dir, fmt.Sprintf("%-16s %s", "app", "ready"))
		require.NoError(t, err)
		assert.Contains(t, w.String(), fmt.Sprintf("%-16s %s", "app", "ready"))

		logs, err := os.ReadFile(filepath.Join(dir, statedir.WorkspaceDir, statedir.LogsFile))
		require.NoError(t, err)
		assert.Contains(t, string(logs), "root.crt",
			"the setup step's own with block must be rendered before Export sees it, not sent as the literal ${project.root_cert} template")
	})

	t.Run("memoizes Export across concurrent consumers of the same setup step", func(t *testing.T) {
		dir := protocolProject(t, `
setup: cluster: {uses: "echo:echo", with: export: greeting: "from-setup"}
env: {
	app1: {uses: "echo:echo", needs: ["setup.cluster"], with: message: "calls=${setup.cluster.out.export_calls}"}
	app2: {uses: "echo:echo", needs: ["setup.cluster"], with: message: "calls=${setup.cluster.out.export_calls}"}
	join: {uses: "echo:echo", needs: ["app1", "app2"]}
}
`)
		w, err := runProtocolUntil(t, dir, fmt.Sprintf("%-16s %s", "join", "ready"))
		require.NoError(t, err)
		assert.Contains(t, w.String(), fmt.Sprintf("%-16s %s", "join", "ready"))

		logs, err := os.ReadFile(filepath.Join(dir, statedir.WorkspaceDir, statedir.LogsFile))
		require.NoError(t, err)
		out := string(logs)
		// Up's two concurrent consumers share one call ("calls=1", seen
		// twice); Down re-renders the same with block and, being a
		// separate, later, non-concurrent phase, correctly triggers a
		// fresh one ("calls=2", also seen twice, once per consumer) -
		// singleflight dedupes concurrent callers, it does not cache
		// across the whole run the way the previous sync.OnceValues did
		// (that caching is what let a canceled request permanently poison
		// a later, unrelated call - see TestExportCrossScopeStepRetriesAfterFailure).
		assert.Equal(t, 2, strings.Count(out, "calls=1"), "up's two consumers must share one Export call")
		assert.Equal(t, 2, strings.Count(out, "calls=2"), "down's two consumers must share their own one Export call")
		assert.NotContains(t, out, "calls=3", "no more than one Export call per phase")
	})

	t.Run("a setup step with no Exporter fails", func(t *testing.T) {
		dir := protocolProject(t, `
setup: cluster: {uses: "echo:probe"}
env:   app:     {uses: "echo:echo", needs: ["setup.cluster"]}
`)
		w, err := runProtocolUntil(t, dir, fmt.Sprintf("%-16s %s", "app", "failed:"))
		require.Error(t, err)
		assert.Contains(t, w.String(), "does not implement export")
	})
}

// TestRunLeavesTheRelayForAStillLiveOtherScope proves a "kevin setup"
// process (Keep, NoWait) leaves its relay container running once it exits,
// for a later "kevin run" to reuse - the entire point of persisting the
// relay across processes. An unconditional defer that always closed it,
// regardless of shutdown's own keep/otherScopeLive decision, would defeat
// this on every exit path.
func TestRunLeavesTheRelayForAStillLiveOtherScope(t *testing.T) {
	requireRelay(t)
	name := integrationName("relay-persist")
	dir := project(t, `
project: "`+name+`"
setup: cluster: {uses: "echo:echo"}
`)

	require.NoError(t, Run(t.Context(), Options{Dir: dir, Scope: config.ScopeSetup, Keep: true, NoWait: true}))

	_, err := dockerClient.Inspect(t.Context(), "kevin-"+name+"-relay")
	require.NoError(t, err, "kevin setup's relay must survive once the setup process exits")
	require.NoError(t, Teardown(t.Context(), Options{Dir: dir}))
	_, err = dockerClient.Inspect(t.Context(), "kevin-"+name+"-relay")
	require.ErrorIs(t, err, container.ErrNotFound, "Teardown must remove the setup relay")
	_, err = dockerClient.NetworkGateway(t.Context(), networkName(name))
	assert.ErrorIs(t, err, container.ErrNotFound, "Teardown must remove the setup network")
}

// TestTeardownRemovesEveryContainerOfTheSetupScope proves Teardown leaves
// nothing labeled with the project behind once a kept setup scope held
// container steps, not just the relay and the network.
func TestTeardownRemovesEveryContainerOfTheSetupScope(t *testing.T) {
	requireRelay(t)
	name := integrationName("setup-teardown")
	dir := project(t, `
project: "`+name+`"
setup: {
	web:   {uses: "builtin:container", with: {image: "busybox:stable", cmd: ["sleep", "300"]}}
	probe: {uses: "builtin:container", needs: ["web"], with: {image: "busybox:stable", cmd: ["sleep", "300"]}}
}
`)
	t.Cleanup(func() { assert.NoError(t, Teardown(context.WithoutCancel(t.Context()), Options{Dir: dir})) })

	require.NoError(t, Run(t.Context(), Options{Dir: dir, Scope: config.ScopeSetup, Keep: true, NoWait: true}))
	for _, stepName := range []string{"web", "probe"} {
		names, err := dockerClient.ListByLabel(t.Context(), container.LabelURN, container.URNLabel(name, config.ScopeSetup.String(), stepName))
		require.NoError(t, err)
		require.Len(t, names, 1, "the kept setup scope must leave %s running", stepName)
	}

	require.NoError(t, Teardown(t.Context(), Options{Dir: dir}))
	names, err := dockerClient.ListByLabel(t.Context(), container.LabelProject, name)
	require.NoError(t, err)
	assert.Empty(t, names, "Teardown must remove the step containers and the relay")
}

// TestTeardownResolvesSameScopeNeeds proves Teardown backfills a setup
// step's Export into another setup step's completed outputs, so a
// same-scope "needs.<name>.out.*" reference in the second step's with
// block still renders during its own Down - Teardown never calls Up, so
// nothing else would populate it.
func TestTeardownResolvesSameScopeNeeds(t *testing.T) {
	dir := protocolProject(t, `
setup: {
	cluster: {uses: "echo:echo", with: {outputs: greeting: "from-cluster", export: greeting: "from-cluster"}}
	app:     {uses: "echo:echo", needs: ["cluster"], with: message: "${needs.cluster.out.greeting}"}
}
`)
	require.NoError(t, runProtocol(t, t.Context(), Options{Dir: dir, Scope: config.ScopeSetup, Keep: true, NoWait: true}))
	require.NoError(t, Teardown(t.Context(), Options{Dir: dir, Runtime: localRuntime{}}))

	logs, err := os.ReadFile(filepath.Join(dir, statedir.WorkspaceDir, statedir.LogsFile))
	require.NoError(t, err)
	assert.Contains(t, string(logs), "from-cluster",
		"app's Down must render needs.cluster.out.greeting, not fail or see it empty")
}

// TestTeardownAfterFailedSetup proves Teardown still removes what exists when
// a setup step's Up failed and a dependent's with block reads an output that
// step never produced: the dependent is skipped, not a template error, and
// the independent steps are still removed.
func TestTeardownAfterFailedSetup(t *testing.T) {
	dir := protocolProject(t, `
setup: {
	cluster: {uses: "echo:echo", with: fail: true}
	seed:    {uses: "echo:echo", needs: ["cluster"], with: message: "${needs.cluster.out.context}"}
	other:   {uses: "echo:echo", with: message: "other"}
}
`)
	require.Error(t, runProtocol(t, t.Context(), Options{Dir: dir, Scope: config.ScopeSetup, Keep: true, NoWait: true}))

	w := &watcher{}
	require.ErrorContains(t, Teardown(t.Context(), Options{Dir: dir, Runtime: localRuntime{}, Events: w}), "teardown skipped steps: seed")
	assert.Contains(t, w.String(), "skipped: no outputs from cluster:")
	assert.Contains(t, w.String(), "other            removed")
}

// TestTeardownResolvesChainedNeeds proves Teardown exports a setup chain in
// dependency order, so a step whose own Export reads a dependency's output
// is not mistaken for one that never came up.
func TestTeardownResolvesChainedNeeds(t *testing.T) {
	dir := protocolProject(t, `
setup: {
	a: {uses: "echo:echo", with: {outputs: x: "from-a", export: x: "from-a"}}
	b: {uses: "echo:echo", needs: ["a"], with: {outputs: y: "from-b", export: y: "${needs.a.out.x}"}}
	c: {uses: "echo:echo", needs: ["b"], with: message: "${needs.b.out.y}"}
}
`)
	require.NoError(t, runProtocol(t, t.Context(), Options{Dir: dir, Scope: config.ScopeSetup, Keep: true, NoWait: true}))

	w := &watcher{}
	require.NoError(t, Teardown(t.Context(), Options{Dir: dir, Runtime: localRuntime{}, Events: w}))
	assert.NotContains(t, w.String(), "skipped")
	assert.Contains(t, w.String(), "c                removed")
}

// TestRunShutdownAfterPartialBringUp pins Run's shutdown after a step's Up
// failed: it removes the steps that came up and reports no template error
// for the dependent that never ran.
func TestRunShutdownAfterPartialBringUp(t *testing.T) {
	dir := protocolProject(t, `
env: {
	a:    {uses: "echo:echo", with: message: "A"}
	boom: {uses: "echo:echo", needs: ["a"], with: fail: true}
	next: {uses: "echo:echo", needs: ["boom"], with: message: "${needs.boom.out.x}"}
}
`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &watcher{}
	done := runProtocolAsync(t, ctx, dir, w)
	waitForCount(t, w, "boom             failed:", 1, 30*time.Second)

	cancel()
	err := <-done
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "no such key")
	assert.Contains(t, w.String(), "a                removed")
}

// TestRunRerunReExecutesAStepAndFillsInSkippedDependents proves the
// console's rerun endpoint reaches run.RerunStep end to end. A dependent
// that a failure left skipped shows as skipped on the page; a direct rerun
// (cascade=false) re-executes its target even though echoStep never
// declares itself idempotent - direct targeting always runs, regardless of
// the idempotent flag; a cascading rerun of the failed step (cascade=true)
// sweeps the skipped dependent back in, attempting it again rather than
// leaving it stuck on the original failure.
func TestRunRerunReExecutesAStepAndFillsInSkippedDependents(t *testing.T) {
	consoleAddr := freeAddr(t)
	dir := protocolProject(t, `
console: listen: "`+consoleAddr+`"
env: {
	a:    {uses: "echo:echo", with: message: "A"}
	boom: {uses: "echo:echo", needs: ["a"], with: fail: true}
	next: {uses: "echo:echo", needs: ["boom"], with: message: "never"}
}
`)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &watcher{}
	done := runProtocolAsync(t, ctx, dir, w)

	waitForCount(t, w, "boom             failed:", 1, 30*time.Second)

	client := &http.Client{Timeout: time.Minute}
	consoleURL := "http://" + consoleAddr

	page := getPage(t, client, consoleURL)
	assert.Contains(t, page, `id="step-next"`)
	assert.Contains(t, page, "state-skipped", "a dependent of a failed step must show as skipped")

	postRerun(t, client, consoleURL, "a", false)
	waitForCount(t, w, "a                ready", 2, 5*time.Second)

	postRerun(t, client, consoleURL, "boom", true)
	waitForCount(t, w, "boom             failed:", 2, 5*time.Second)
	assert.NotContains(t, w.String(), "next             up", "next must never actually run")

	cancel()
	require.Error(t, <-done)
}

// TestRunRerunWhileAnotherStepIsStillUp proves a rerun sees a dependency's
// real output even while some unrelated step is still blocked inside its
// own Up call. r.completed used to land in bulk only once every step in
// the walk returned, so a rerun requested during that window saw no prior
// output for anything - not just the still-running step - and marked its
// target Skipped instead of actually rerunning it.
func TestRunRerunWhileAnotherStepIsStillUp(t *testing.T) {
	consoleAddr := freeAddr(t)
	dir := protocolProject(t, `
console: listen: "`+consoleAddr+`"
env: {
	a:    {uses: "echo:echo", with: message: "A"}
	b:    {uses: "echo:echo", needs: ["a"], with: message: "B"}
	hold: {uses: "echo:echo", needs: ["b"], with: delay: "3s"}
}
`)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &watcher{}
	done := runProtocolAsync(t, ctx, dir, w)

	// hold is now blocked inside its own 3s Up call - the walk that used to
	// be the only source of r.completed has not returned yet.
	waitForCount(t, w, fmt.Sprintf("%-16s %s", "hold", "up"), 1, 10*time.Second)

	client := &http.Client{Timeout: time.Minute}
	postRerun(t, client, "http://"+consoleAddr, "b", false)
	waitForCount(t, w, fmt.Sprintf("%-16s %s", "b", "ready"), 2, 3*time.Second)

	cancel()
	<-done //nolint:errcheck // the exit error after cancel is not under test
}

// TestRunRemovesAnOrphanContainer proves reap finds a container a crashed
// plugin left behind by its labels alone, and removes it.
func TestRunRemovesAnOrphanContainer(t *testing.T) {
	requireRelay(t)

	name := integrationName("reap")
	dir := project(t, `
project: "`+name+`"
env: {}
`)

	orphan := "kevin-" + name + "-orphan"
	t.Cleanup(func() { assert.NoError(t, dockerClient.Remove(context.WithoutCancel(t.Context()), orphan)) })
	_, err := dockerClient.Run(t.Context(), container.RunSpec{
		Image: "busybox:stable",
		Name:  orphan,
		Cmd:   []string{"sleep", "300"},
		Labels: map[string]string{
			container.LabelProject: name,
			container.LabelURN:     container.URNLabel(name, config.ScopeEnv.String(), "orphan"),
		},
	})
	require.NoError(t, err)

	// The environment is announced after the reap, so canceling there ends
	// the run without a clock racing the relay start.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &watcher{}
	require.NoError(t, Run(ctx, Options{
		Dir:           dir,
		Scope:         config.ScopeEnv,
		Events:        w,
		OnEnvironment: func(step.Env) { cancel() },
	}))

	names, err := dockerClient.ListByLabel(t.Context(), container.LabelProject, name)
	require.NoError(t, err)
	assert.Empty(t, names, "the orphan must be gone")

	_, err = dockerClient.Inspect(t.Context(), orphan)
	require.ErrorIs(t, err, container.ErrNotFound)

	assert.Contains(t, w.String(), orphan,
		"the report must name the container, not its ID")
}

// TestRunRemovesTheNetworkWhenRelayFailsToStart proves that Run cleans up the
// docker network it already created even when a later startup step - here,
// the relay - fails before any step ever comes up. Without this, Run
// returned the bare error and left the network behind: nothing ever reaps
// it, since each failed run used a fresh, one-off project name.
func TestRunRemovesTheNetworkWhenRelayFailsToStart(t *testing.T) {
	requireDocker(t)
	t.Setenv(relay.ImageEnvVar, "INVALID/UPPERCASE:tag")

	projectName := integrationName("relay-failure")
	dir := project(t, `
project: "`+projectName+`"
env: a: {uses: "echo:echo", with: message: "A"}
`)
	require.Error(t, runEnv(t, dir))

	_, err := dockerClient.NetworkGateway(t.Context(), networkName(projectName))
	require.ErrorIs(t, err, container.ErrNotFound,
		"Run must remove the network it created when the relay never starts")
}

// TestRunStopsTheRelayWhenStartupFailsAfterwards proves the same cleanup
// reaches a relay that already started: here the console's own listener
// fails to bind (its address is already taken) after the relay is up but
// before Run commits to its steady state, so shutdown must stop the
// still-running relay before reap removes the network - a relay left
// attached would make that removal fail.
func TestRunStopsTheRelayWhenStartupFailsAfterwards(t *testing.T) {
	requireRelay(t)

	var lc net.ListenConfig
	busy, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = busy.Close() })

	bin, err := echoPlugin()
	require.NoError(t, err)

	projectName := integrationName("console-failure")
	_, gatewayPort, err := net.SplitHostPort(freeAddr(t))
	require.NoError(t, err)
	t.Setenv(statedir.UserStateDirEnv, t.TempDir())
	removeProject(t, projectName)
	dir := configDir(t, "plugins: echo: cmd: "+strconv.Quote(bin)+"\n"+
		"project: "+strconv.Quote(projectName)+"\n"+
		"proxy: {listen: "+strconv.Quote(freeAddr(t))+", gateway_port: "+gatewayPort+", egress: deny: true}\n"+
		"console: listen: "+strconv.Quote(busy.Addr().String())+"\n"+
		`env: a: {uses: "echo:echo", with: message: "A"}`+"\n")

	require.Error(t, runEnv(t, dir))

	_, err = dockerClient.Inspect(t.Context(), "kevin-"+projectName+"-relay")
	require.ErrorIs(t, err, container.ErrNotFound, "Run must stop the relay it already started")

	_, err = dockerClient.NetworkGateway(t.Context(), networkName(projectName))
	require.ErrorIs(t, err, container.ErrNotFound, "Run must remove the network once the relay is stopped")
}

// TestStartProxyGatewayPort proves that opts.GatewayPort is used as-is for
// the gateway listener, and that a port already in use fails outright
// rather than falling back to a different one.
func TestStartProxyGatewayPort(t *testing.T) {
	t.Run("uses the requested port", func(t *testing.T) {
		requireDocker(t)

		t.Setenv(statedir.UserStateDirEnv, t.TempDir())
		cfg := &config.Config{Project: integrationName("gwport"), Dir: t.TempDir()}
		_, authority, err := prepare(t.Context(), cfg, dockerClient, IPv6Auto)
		require.NoError(t, err)
		network := networkName(cfg.Project)
		t.Cleanup(func() {
			_ = dockerClient.NetworkRemove(context.WithoutCancel(t.Context()), network)
		})

		gateway, err := dockerClient.NetworkGateway(t.Context(), network)
		require.NoError(t, err)

		// Reserve a free port on the gateway address, then free it again -
		// startProxy is asked to bind exactly that port back.
		probe := bindGatewayPort(t, gateway.V4)
		wantPort := mustPort(t, probe.Addr().String())
		require.NoError(t, probe.Close())

		server, err := startProxy(t.Context(), dockerClient, authority, proxyOptions{
			Network:     network,
			Listen:      "127.0.0.1:0",
			GatewayPort: wantPort,
			Domain:      "kevin.test",
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = server.Close() })

		assert.Equal(t, wantPort, mustPort(t, server.gatewayAddr))
	})
}

// TestRunRejectsInvalidPluginConfiguration covers the ways Run fails once a
// real plugin process has answered Info: a schema violation, a plugin that
// names itself differently, and a workspace that cannot be created.
//
// Tier: integration.
func TestRunRejectsInvalidPluginConfiguration(t *testing.T) {
	t.Run("rejects config the plugin schema does not allow", func(t *testing.T) {
		dir := protocolProject(t, `
env: a: {uses: "echo:echo", with: nonsense: true}
`)

		w := &watcher{}
		err := Run(t.Context(), Options{
			Dir:    dir,
			Scope:  config.ScopeEnv,
			Events: w,
		})
		require.ErrorIs(t, err, config.ErrInvalid)
		assert.Contains(t, err.Error(), "env.a.with")
		assert.Empty(t, w.String(), "no step can run when the environment is not valid")
	})

	t.Run("reports a plugin name mismatch", func(t *testing.T) {
		bin, err := echoPlugin()
		require.NoError(t, err)
		dir := configDir(t, proxyBlock(t)+"plugins: notecho: cmd: "+strconv.Quote(bin)+"\nenv: a: uses: \"notecho:echo\"\n")

		err = runEnv(t, dir)
		require.ErrorIs(t, err, launcher.ErrNameMismatch)
		assert.Contains(t, err.Error(), "notecho")
	})
}
