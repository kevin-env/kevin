//go:build integration

package engine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/container/docker"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/internal/statedir"
	"github.com/kevin-env/kevin/internal/step"
)

// RelaySuite runs a full engine.Run against a real docker daemon.
//
// Tier: integration.
type RelaySuite struct {
	suite.Suite

	echoPlugin string
}

func TestRelaySuite(t *testing.T) {
	suite.Run(t, new(RelaySuite))
}

// SetupSuite builds the echo plugin and makes sure the relay image exists.
func (s *RelaySuite) SetupSuite() {
	t := s.T()
	requireRelay(t)

	bin, err := echoPlugin()
	s.Require().NoError(err)
	s.echoPlugin = bin
}

// integrationWatcher collects the events that Run writes, and cancels the
// run once a chosen line arrives.
type integrationWatcher struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	until  string
	cancel context.CancelFunc
}

func (w *integrationWatcher) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buf.Write(p)
	if w.until != "" && strings.Contains(w.buf.String(), w.until) {
		w.until = ""
		w.cancel()
	}
	return n, err
}

// writeRelayProject writes a kevin.cue that declares the echo plugin and one
// step, and returns the project directory.
func (s *RelaySuite) writeRelayProject(project string) string {
	t := s.T()
	t.Setenv(statedir.UserStateDirEnv, t.TempDir())
	removeProject(t, project)
	dir := t.TempDir()
	src := proxyBlock(t) + `plugins: echo: cmd: ` + strconv.Quote(s.echoPlugin) + `
project: ` + strconv.Quote(project) + `
env: web: {uses: "echo:echo", with: message: "hi"}
`
	s.Require().NoError(os.WriteFile(filepath.Join(dir, "kevin.cue"), []byte(src), 0o600))
	return dir
}

// TestRunStartsRelayAndCleansUpEveryResource proves that a run populates the
// environment with a relay address, and that nothing of the project
// survives after the run ends.
func (s *RelaySuite) TestRunStartsRelayAndCleansUpEveryResource() {
	t := s.T()
	project := integrationName("super")
	dir := s.writeRelayProject(project)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &integrationWatcher{until: "web              ready", cancel: cancel}

	var env step.Env
	err := Run(ctx, Options{
		Dir:    dir,
		Mode:   RunEnvironment,
		Events: w,
		OnEnvironment: func(e step.Env) {
			env = e
		},
	})
	s.Require().NoError(err)

	s.NotEmpty(env.Relay, "the environment must carry the relay address")

	names, err := dockerClient.ListByLabel(context.Background(), container.LabelProject, project)
	s.Require().NoError(err)
	s.Empty(names, "no container may carry the project label once the run ends")

	_, err = dockerClient.NetworkGateway(context.Background(), networkName(project))
	s.Require().ErrorIs(err, container.ErrNotFound, "the network must be gone once the run ends")
}

// TestRunCleansUpDependentContainers checks the engine's teardown against Docker.
//
// Tier: integration.
func TestRunCleansUpDependentContainers(t *testing.T) {
	requireRelay(t)
	name := integrationName("cleanup")
	dir := project(t, `
project: "`+name+`"
env: {
	web: {uses: "builtin:container", with: {image: "busybox:stable", cmd: ["sleep", "300"]}}
	probe: {uses: "builtin:container", needs: ["web"], with: {image: "busybox:stable", cmd: ["sleep", "300"]}}
}
`)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	ready := make(chan struct{})
	w := &integrationWatcher{until: "probe            ready", cancel: func() { close(ready) }}
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = Run(ctx, Options{Dir: dir, Mode: RunEnvironment, Events: w})
	}()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case <-ready:
	case <-done:
		t.Fatalf("run ended before probe was ready: %v", runErr)
	case <-ctx.Done():
		t.Fatalf("waiting for probe: %v", ctx.Err())
	}

	ids := make([]string, 0, 3)
	for _, stepName := range []string{"web", "probe"} {
		names, err := dockerClient.ListByLabel(ctx, container.LabelURN, container.URNLabel(name, config.ScopeEnv.String(), stepName))
		require.NoError(t, err)
		require.Len(t, names, 1, "expected one container for %s", stepName)
		info, err := dockerClient.Inspect(ctx, names[0])
		require.NoError(t, err)
		require.True(t, info.Running, "%s must be running before teardown", stepName)
		require.NotEmpty(t, info.ID)
		ids = append(ids, info.ID)
	}
	info, err := dockerClient.Inspect(ctx, "kevin-"+name+"-relay")
	require.NoError(t, err)
	require.True(t, info.Running)
	require.NotEmpty(t, info.ID)
	ids = append(ids, info.ID)

	cancel()
	<-done
	require.NoError(t, runErr)
	for _, id := range ids {
		_, inspectErr := dockerClient.Inspect(t.Context(), id)
		require.ErrorIs(t, inspectErr, container.ErrNotFound, "container %s must be removed", id)
	}
	containers, err := dockerClient.ListByLabel(t.Context(), container.LabelProject, name)
	require.NoError(t, err)
	assert.Empty(t, containers)
	_, err = dockerClient.NetworkGateway(t.Context(), networkName(name))
	assert.ErrorIs(t, err, container.ErrNotFound)
}

// TestUDPRelayPoolExhaustionFailsTheStep checks that a real relay's refusal
// propagates through the engine to the dependent step's failure.
//
// Tier: integration.
func TestUDPRelayPoolExhaustionFailsTheStep(t *testing.T) {
	requireRelay(t)
	t.Setenv(relay.UDPPoolSizeEnvVar, "1")
	t.Setenv(relay.UDPHostPortsEnvVar, "")
	dir := project(t, `
env: {
	one: {
		uses: "builtin:container"
		with: {image: "busybox:stable", cmd: ["sleep", "300"], expose: echo: {port: 5000, protocol: "udp", relay: true}}
	}
	two: {
		uses: "builtin:container"
		needs: ["one"]
		with: {image: "busybox:stable", cmd: ["sleep", "300"], expose: echo: {port: 5000, protocol: "udp", relay: true}}
	}
}
`)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	w := &integrationWatcher{}
	err := Run(ctx, Options{Dir: dir, Mode: RunEnvironment, Events: w, NoWait: true})
	require.ErrorContains(t, err, "relay refused associate")
	assert.Contains(t, w.buf.String(), "one              ready", "run error: %v", err)
	assert.Contains(t, w.buf.String(), "two              failed: local forward for echo")
	assert.Contains(t, w.buf.String(), "relay refused associate")
}

// echoPlugin is the path of the compiled echo plugin, built once.
var echoPlugin = sync.OnceValues(buildEchoPlugin)

// dockerClient inspects docker resources directly; these tests run on docker.
var dockerClient = docker.Client{}

func buildEchoPlugin() (string, error) {
	dir, err := os.MkdirTemp("", "kevin-plugin-*")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "kevin-plugin-echo")
	cmd := exec.CommandContext(context.Background(), "go", "build", "-o", bin,
		"github.com/kevin-env/kevin/cmd/kevin-plugin-echo")
	if out, buildErr := cmd.CombinedOutput(); buildErr != nil {
		return "", fmt.Errorf("build echo plugin: %w: %s", buildErr, out)
	}
	return bin, nil
}

// project writes a kevin.cue fixture, with the echo plugin and free ports,
// and returns its directory. Unless body sets its own project field, the
// project name is unique per call: reusing the directory's sequence-number
// name would recreate one Docker network back to back and hit Docker's own
// removal/recreate race.
func project(t *testing.T, body string) string {
	t.Helper()
	t.Setenv(statedir.UserStateDirEnv, t.TempDir())
	bin, err := echoPlugin()
	require.NoError(t, err)

	dir := t.TempDir()
	src := "plugins: echo: cmd: " + strconv.Quote(bin) + "\n" + proxyBlock(t)
	if !strings.Contains(body, "project:") {
		name := integrationName(config.SlugName(t.Name()))
		src += "project: " + strconv.Quote(name) + "\n"
		removeProject(t, name)
	} else if m := projectField.FindStringSubmatch(body); m != nil {
		removeProject(t, m[1])
	}
	src += body
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kevin.cue"), []byte(src), 0o600))
	return dir
}

// projectField finds the name of a quoted project field in a fixture body.
var projectField = regexp.MustCompile(`(?m)^\s*project:\s*"([^"]+)"`)

// removeProject removes, when t ends, the containers and the network that a
// run with Keep leaves behind for the project called name.
func removeProject(t *testing.T, name string) {
	t.Helper()
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		containers, err := dockerClient.ListByLabel(ctx, container.LabelProject, name)
		assert.NoError(t, err)
		for _, container := range containers {
			assert.NoError(t, dockerClient.Remove(ctx, container))
		}
		assert.NoError(t, dockerClient.NetworkRemove(ctx, networkName(name)))
	})
}

// protocolProject needs a real plugin process, but creates no daemon resources.
func protocolProject(t *testing.T, body string) string {
	t.Helper()
	t.Setenv(statedir.UserStateDirEnv, t.TempDir())
	bin, err := echoPlugin()
	require.NoError(t, err)
	return configDir(t, proxyBlock(t)+"plugins: echo: cmd: "+strconv.Quote(bin)+"\n"+body)
}

func runProtocolUntil(t *testing.T, dir, until string) (*watcher, error) {
	t.Helper()
	// A line that never comes ends the run instead of hanging the suite.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	w := &watcher{until: until, cancel: cancel}
	err := runProtocol(t, ctx, Options{Dir: dir, Mode: RunEnvironment, Events: w})
	return w, err
}

func protocolOptions(t *testing.T, opts Options) Options {
	t.Helper()
	rl := localRelay{newMocktrafficRelay(t)}
	workerMock(t, &rl.Mock)
	rl.EXPECT().Close().Return(nil).Maybe()
	opts.Runtime = localRuntime{}
	opts.StartRelay = func(context.Context, container.Containers, relay.Options) (Relay, error) { return rl, nil }
	return opts
}

func runProtocol(t *testing.T, ctx context.Context, opts Options) error {
	t.Helper()
	return Run(ctx, protocolOptions(t, opts))
}

func runProtocolAsync(t *testing.T, ctx context.Context, dir string, w *watcher) <-chan error {
	t.Helper()
	opts := protocolOptions(t, Options{Dir: dir, Mode: RunEnvironment, Events: w})
	done := make(chan error, 1)
	go func() { done <- Run(ctx, opts) }()
	return done
}

func integrationName(prefix string) string { return prefix + "-" + uuid.NewString()[:8] }
