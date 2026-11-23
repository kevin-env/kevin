//go:build e2e

// Package e2e drives the compiled kevin binary as a subprocess, black-box,
// against user flows, the way a user runs them. It imports no kevin package.
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/creack/pty"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

// TestMain unsets the variables that point git at a repository, so the git
// children of a test run on their own directory even when go test is
// started from inside a git hook or rebase. It also points DOCKER_CONFIG at
// a proxy-free copy of the host's Docker configuration for this process.
func TestMain(m *testing.M) {
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_COMMON_DIR"} {
		_ = os.Unsetenv(name)
	}
	hostDockerConfig = os.Getenv("DOCKER_CONFIG")
	dockerDir, err := isolatedDockerConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dockerDir)
	os.Exit(code)
}

// hostDockerConfig is the host's Docker configuration directory, recorded by
// [isolatedDockerConfig]. The relay image build uses it unchanged.
var hostDockerConfig string

// isolatedDockerConfig points DOCKER_CONFIG, for this process only, at a
// copy of the host's Docker configuration without its "proxies" key. It
// returns the copy's directory, which the caller removes.
func isolatedDockerConfig() (string, error) {
	source := os.Getenv("DOCKER_CONFIG")
	if source == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("e2e: find the docker config: %w", err)
		}
		source = filepath.Join(home, ".docker")
	}
	dir, err := os.MkdirTemp("", "kevin-e2e-docker-")
	if err != nil {
		return "", fmt.Errorf("e2e: mkdir temp: %w", err)
	}
	if err := copyDockerConfig(source, dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := os.Setenv("DOCKER_CONFIG", dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("e2e: set DOCKER_CONFIG: %w", err)
	}
	hostDockerConfig = source
	return dir, nil
}

// copyDockerConfig links every entry of source into dir except config.json,
// which it rewrites without "proxies". A missing source yields an empty
// configuration, "{}".
func copyDockerConfig(source, dir string) error {
	source, err := filepath.Abs(source)
	if err != nil {
		return fmt.Errorf("e2e: resolve the docker config: %w", err)
	}
	entries, err := os.ReadDir(source)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("e2e: read the docker config: %w", err)
	}
	for _, entry := range entries {
		if entry.Name() == "config.json" {
			continue
		}
		if err = os.Symlink(filepath.Join(source, entry.Name()), filepath.Join(dir, entry.Name())); err != nil {
			return fmt.Errorf("e2e: link the docker config: %w", err)
		}
	}

	config := map[string]json.RawMessage{}
	data, err := os.ReadFile(filepath.Join(source, "config.json"))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("e2e: read the docker config: %w", err)
	}
	if len(data) > 0 {
		if err = json.Unmarshal(data, &config); err != nil {
			return fmt.Errorf("e2e: parse the docker config: %w", err)
		}
	}
	// The Docker CLI injects "proxies" as proxy variables into every container,
	// which breaks the intercept and no-proxy flows.
	delete(config, "proxies")
	data, err = json.Marshal(config)
	if err != nil {
		return fmt.Errorf("e2e: encode the docker config: %w", err)
	}
	if err = os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600); err != nil {
		return fmt.Errorf("e2e: write the docker config: %w", err)
	}
	return nil
}

// defaultTimeout bounds every subprocess run. A hang fails the test loudly,
// with whatever output was captured, instead of blocking forever - this is
// the guard for the kind of regression that let "kevin run --keep" return
// without ever blocking for Ctrl-C.
const defaultTimeout = 2 * time.Minute

// stopGrace is how long stop waits for a kevin process to tear down after
// SIGINT before it kills the process.
const stopGrace = 30 * time.Second

// clusterStopGrace is stopGrace for a process that owns a cluster, whose
// teardown deletes nodes and networks.
const clusterStopGrace = 5 * time.Minute

// relayDevTag is the relay image every suite runs against.
const relayDevTag = "kevin-relay:dev"

var (
	kevinBinOnce      = sync.OnceValues(buildKevin)
	echoPluginBinOnce = sync.OnceValues(buildEchoPlugin)
	relayDevImageOnce = sync.OnceValues(buildRelayDevImage)
	// relayPodmanImageOnce builds the same image into podman's own store.
	relayPodmanImageOnce = sync.OnceValues(func() (string, error) { return buildRelayImage("podman") })
)

// podmanEngine is the e2eSuite.engine value of a suite that runs on Podman.
const podmanEngine = "podman"

// podmanRelayImage is relayDevTag as podman names it: podman qualifies a
// local tag with localhost/.
const podmanRelayImage = "localhost/" + relayDevTag

// buildRelayDevImage cross-compiles kevin-relay for linux/GOARCH and builds
// it into kevin-relay:dev, the same way build/main.go's relay-image gnob
// target does - reimplemented here, self-contained, so "go test -tags e2e"
// needs no gnob bootstrap first.
//
// This is required, not optional, whenever internal/relay's own
// version-derived default (relay.Image) would otherwise resolve to the
// ghcr.io image matching this checkout's internal/version/VERSION - a real
// released tag that predates whatever relay change is still unreleased on
// this branch. kevinEnv injects it for every suite for exactly
// this reason: any builtin:container or builtin:kubernetes step registers for
// capture unconditionally, so any suite bringing either up depends on the
// relay actually matching this checkout's control protocol, not the last
// released one.
func buildRelayDevImage() (string, error) {
	return buildRelayImage("docker")
}

// buildRelayImage is [buildRelayDevImage] for the container CLI named by cli
// ("docker" or "podman").
func buildRelayImage(cli string) (string, error) {
	dir, err := os.MkdirTemp("", "kevin-e2e-relay-image")
	if err != nil {
		return "", fmt.Errorf("e2e: mkdir temp: %w", err)
	}
	defer os.RemoveAll(dir) //nolint:errcheck // best effort cleanup of a temp directory

	bin := filepath.Join(dir, "linux", runtime.GOARCH, "kevin-relay")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return "", err
	}

	build := exec.CommandContext(context.Background(), "go", "build", "-o", bin, "./cmd/kevin-relay")
	build.Dir = repoRoot()
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("e2e: build kevin-relay: %w: %s", err, out)
	}

	const tag = relayDevTag
	dockerBuild := exec.CommandContext(context.Background(), cli, "build",
		"-f", filepath.Join(repoRoot(), "build", "relay.Dockerfile"),
		"--build-arg", "TARGETARCH="+runtime.GOARCH,
		"-t", tag, dir)
	dockerBuild.Env = append(os.Environ(), "DOCKER_CONFIG="+hostDockerConfig)
	if out, err := dockerBuild.CombinedOutput(); err != nil {
		return "", fmt.Errorf("e2e: %s build kevin-relay image: %w: %s", cli, err, out)
	}
	return tag, nil
}

// hasEnvKey reports whether env already carries a "key=..." entry, so
// kevinEnv's own default doesn't shadow a caller that deliberately
// wants a different relay image (an older release, say).
func hasEnvKey(env []string, key string) bool {
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok && k == key {
			return true
		}
	}
	return false
}

// repoRoot locates the repository root from this file's own path, so the
// go build subprocesses below work regardless of the test binary's working
// directory.
func repoRoot() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		panic("e2e: cannot locate the repository root")
	}
	return filepath.Join(filepath.Dir(file), "..", "..")
}

func buildKevin() (string, error) {
	return buildBinary("kevin", "github.com/kevin-env/kevin/cmd/kevin")
}

func buildEchoPlugin() (string, error) {
	return buildBinary("kevin-plugin-echo", "github.com/kevin-env/kevin/cmd/kevin-plugin-echo")
}

// buildBinary builds pkg into a fresh temp dir, the same way
// buildEchoPluginForIntegration does in internal/engine/integration_test.go.
// Building here rather than shelling out to "gnob build" keeps "go test
// -tags e2e ./tests/e2e/..." self-contained.
func buildBinary(name, pkg string) (string, error) {
	dir, err := os.MkdirTemp("", "kevin-e2e-"+name)
	if err != nil {
		return "", fmt.Errorf("e2e: mkdir temp: %w", err)
	}
	bin := filepath.Join(dir, name)
	cmd := exec.CommandContext(context.Background(), "go", "build", "-cover", "-covermode=atomic", "-o", bin, pkg)
	cmd.Dir = repoRoot()
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("e2e: build %s: %w: %s", pkg, err, out)
	}
	return bin, nil
}

// syncBuffer is a concurrency-safe growable buffer: the subprocess writes to
// it from its own goroutine while the test polls it from another.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Contains(s string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Contains(b.buf.String(), s)
}

// stepLine builds the exact text engine.emit writes for a step transition
// ("%-16s %s\n" in internal/engine/engine.go), so tests can wait for or
// search the plain event stream without guessing at padding.
func stepLine(step, status string) string {
	return fmt.Sprintf("%-16s %s", step, status)
}

// kevinProc is a running kevin subprocess: its combined output and its exit,
// observable any number of times without consuming either.
type kevinProc struct {
	cmd    *exec.Cmd
	buf    *syncBuffer
	waitCh chan struct{} // closed once cmd.Wait returns
	err    error         // valid once waitCh is closed
	grace  time.Duration // how long stop waits after SIGINT; zero means stopGrace
}

// interrupt tolerates a process that exited before teardown reached it.
func (p *kevinProc) interrupt() error {
	err := p.cmd.Process.Signal(syscall.SIGINT)
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

// stop interrupts p so that it tears down, then kills it if it is still
// running after its grace period. It does nothing once p has exited.
func (p *kevinProc) stop() {
	select {
	case <-p.waitCh:
		return
	default:
	}
	_ = p.interrupt()
	grace := p.grace
	if grace == 0 {
		grace = stopGrace
	}
	select {
	case <-p.waitCh:
	case <-time.After(grace):
		_ = p.cmd.Process.Kill()
		<-p.waitCh
	}
}

// e2eSuite is the base every section's suite embeds, for the harness
// helpers shared across all of them.
type e2eSuite struct {
	suite.Suite

	names       map[string]string
	cleaned     map[string]bool
	dockerReady bool

	// engine names the container engine a suite runs on: "" for Docker, or
	// [podmanEngine].
	engine string

	// removeProject replaces [removeProjectResources], so a unit test needs no
	// docker daemon.
	removeProject func(project string)
}

// name gives a fixture one identity throughout this suite invocation.
func (s *e2eSuite) name(base string) string {
	if s.names == nil {
		s.names = make(map[string]string)
	}
	if name, ok := s.names[base]; ok {
		return name
	}
	var id [4]byte
	_, err := rand.Read(id[:])
	s.Require().NoError(err)
	name := fmt.Sprintf("%s-%x", base, id)
	s.names[base] = name
	return name
}

// kevinBin returns the path to the kevin binary, built once for the whole
// run.
func (s *e2eSuite) kevinBin() string {
	bin, err := kevinBinOnce()
	s.Require().NoError(err)
	return bin
}

// echoPluginBin returns the path to the kevin-plugin-echo binary, built
// once for the whole run.
func (s *e2eSuite) echoPluginBin() string {
	bin, err := echoPluginBinOnce()
	s.Require().NoError(err)
	return bin
}

// requireDocker skips the test when no docker daemon answers. It shells
// directly to docker rather than importing internal/container/docker, since this
// package stays black-box.
func (s *e2eSuite) requireDocker() {
	s.T().Helper()
	if s.dockerReady {
		return
	}
	if s.engine == podmanEngine {
		if out, err := exec.CommandContext(context.Background(), "podman", "info").CombinedOutput(); err != nil {
			s.T().Skip("podman is not available:", err, string(out))
		}
		_, err := relayPodmanImageOnce()
		s.Require().NoError(err)
		s.dockerReady = true
		return
	}
	if out, err := exec.CommandContext(context.Background(), "docker", "info").CombinedOutput(); err != nil {
		s.T().Skip("docker is not available:", err, string(out))
	}
	_, err := relayDevImageOnce()
	s.Require().NoError(err)
	s.dockerReady = true
}

// cli is the container CLI the suite's engine uses.
func (s *e2eSuite) cli() string {
	if s.engine == "" {
		return "docker"
	}
	return s.engine
}

// pullImage keeps registry latency outside the step readiness budget.
func (s *e2eSuite) pullImage(image string) {
	s.T().Helper()
	if exec.CommandContext(s.T().Context(), s.cli(), "image", "inspect", image).Run() == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.T().Context(), 10*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, s.cli(), "pull", image).CombinedOutput()
	s.Require().NoError(err, "pull %s:\n%s", image, out)
}

// cleanupCluster deletes the cluster name through its driver after the test,
// failing the test only when the delete fails and the cluster is still
// listed. A driver binary that is absent has nothing to delete.
func (s *e2eSuite) cleanupCluster(driver, name, dir string) {
	const k3dNameLimit = 32
	var remove, list, env []string
	switch driver {
	case "kind":
		remove, list = []string{"kind", "delete", "cluster", "--name", name}, []string{"kind", "get", "clusters"}
	case "k3d":
		s.Require().LessOrEqual(len(name), k3dNameLimit, "k3d rejects cluster names over %d characters", k3dNameLimit)
		remove, list = []string{"k3d", "cluster", "delete", name}, []string{"k3d", "cluster", "list", "--no-headers"}
	case "minikube":
		env = []string{"MINIKUBE_HOME=" + filepath.Join(dir, ".kevin", "minikube", name, ".minikube")}
		// Plain "profile list" exits non-zero when no profile exists.
		remove, list = []string{"minikube", "delete", "-p", name}, []string{"minikube", "profile", "list", "-o", "json"}
	default:
		s.Require().FailNow("unknown cluster driver", driver)
	}
	s.T().Cleanup(func() {
		if _, err := exec.LookPath(remove[0]); err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), clusterStopGrace)
		defer cancel()
		run := func(argv []string) (string, error) {
			cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
			cmd.Env = append(os.Environ(), env...)
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		out, err := run(remove)
		if err == nil {
			return
		}
		if listed, listErr := run(list); listErr == nil && !strings.Contains(listed, name) {
			return
		}
		s.NoError(err, "cleanup %s %s:\n%s", driver, name, out)
	})
}

// project writes cueSrc, with project spliced in as its %s verb, to a fresh
// temp dir's kevin.cue and returns the dir. proxy.listen,
// proxy.gateway_port, and console.listen carry no schema default, so
// project prepends proxyBlock's freshly reserved ports as defaults,
// letting cueSrc's own fields (if any) still unify their concrete values
// in over them.
func (s *e2eSuite) project(project, cueSrc string) string {
	dir := s.T().TempDir()
	s.writeCUE(dir, proxyBlock(s.T())+fmt.Sprintf(cueSrc, project))
	return dir
}

// Docker's ephemeral port allocator can ignore ports held by host listeners.
type (
	portBand struct{ low, high int }
	bands    struct{ udp, tcp portBand }
)

func portBands() bands {
	low := 32768
	if runtime.GOOS != "linux" {
		return bandsBelow(low)
	}
	data, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		return bandsBelow(low)
	}
	fields := strings.Fields(string(data))
	if len(fields) != 2 {
		return bandsBelow(low)
	}
	n, err := strconv.Atoi(fields[0])
	if err == nil && n > 0 {
		low = min(low, n)
	}
	return bandsBelow(low)
}

func bandsBelow(low int) bands {
	top := min(32000, low)
	udpLow := max(1024, top-12000)
	return bands{udp: portBand{udpLow, udpLow + 999}, tcp: portBand{udpLow + 1000, top - 1}}
}

func listenBand(ctx context.Context, low, high, start int) (net.Listener, error) {
	if low < 1 || high > 65535 || low > high {
		return nil, fmt.Errorf("e2e: invalid port band %d-%d", low, high)
	}
	var lc net.ListenConfig
	for i := range high - low + 1 {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("e2e: select TCP port: %w", err)
		}
		port := low + (start+i)%(high-low+1)
		ln, err := lc.Listen(ctx, "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			return ln, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return nil, fmt.Errorf("e2e: listen on port %d: %w", port, err)
		}
	}
	return nil, fmt.Errorf("e2e: no free TCP port in %d-%d", low, high)
}

func bandListener(t *testing.T) net.Listener {
	t.Helper()
	b := portBands()
	low, high := b.tcp.low, b.tcp.high
	require.GreaterOrEqual(t, high-low+1, 1000, "ephemeral range starts too low for e2e port bands")
	ln, err := listenBand(t.Context(), low, high, mathrand.IntN(high-low+1))
	require.NoError(t, err)
	return ln
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln := bandListener(t)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func testServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	return &httptest.Server{Listener: bandListener(t), Config: &http.Server{Handler: handler}}
}

func TestPortBand(t *testing.T) {
	t.Run("in band", func(t *testing.T) {
		b := portBands()
		low, high := b.tcp.low, b.tcp.high
		ln, err := listenBand(t.Context(), low, high, 0)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, ln.Close()) })
		addr, ok := ln.Addr().(*net.TCPAddr)
		require.True(t, ok)
		port := addr.Port
		require.GreaterOrEqual(t, port, low)
		require.LessOrEqual(t, port, high)
	})
	t.Run("skips held port", func(t *testing.T) {
		b := portBands().tcp
		for port := b.low; port < b.high; port++ {
			first, err := listenBand(t.Context(), port, port, 0)
			if err != nil {
				continue
			}
			ln, err := listenBand(t.Context(), port, port+1, 0)
			if err != nil {
				require.NoError(t, first.Close())
				continue
			}
			addr, ok := ln.Addr().(*net.TCPAddr)
			require.True(t, ok)
			require.Equal(t, port+1, addr.Port)
			require.NoError(t, ln.Close())
			require.NoError(t, first.Close())
			return
		}
		require.Fail(t, "no adjacent free ports")
	})
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := listenBand(ctx, 21000, 21001, 0)
		require.ErrorIs(t, err, context.Canceled)
	})
	t.Run("band bounds", func(t *testing.T) {
		for _, low := range []int{32768, 20000, 3024} {
			b := bandsBelow(low)
			require.Less(t, b.udp.high, b.tcp.low)
			require.Less(t, b.tcp.high, low)
			require.Equal(t, 1000, b.udp.high-b.udp.low+1)
		}
		b := bandsBelow(3023)
		require.Less(t, b.tcp.high-b.tcp.low+1, 1000)
	})
	t.Run("empty band", func(t *testing.T) {
		_, err := listenBand(t.Context(), 2, 1, 0)
		require.Error(t, err)
	})
}

// proxyBlock is a "proxy: {listen: ..., gateway_port: ..., egress: deny:
// ...}\nconsole: listen: ...\n" CUE snippet naming freshly reserved, free
// ports and a deny default, not concrete values - proxy.listen,
// proxy.gateway_port, console.listen, and proxy.egress.deny all carry no
// schema default, but a kevin.cue fixture that sets its own value for any
// of these four must still be able to unify its concrete value over this
// block's default instead of conflicting with it.
func proxyBlock(t *testing.T) string {
	t.Helper()
	_, gatewayPort, err := net.SplitHostPort(freeAddr(t))
	require.NoError(t, err)
	return "proxy: {listen: string | *" + strconv.Quote(freeAddr(t)) + ", gateway_port: int | *" + gatewayPort + ", egress: deny: bool | *true}\n" +
		"console: listen: string | *" + strconv.Quote(freeAddr(t)) + "\n"
}

// writeCUE writes src to dir/kevin.cue. Callers that need more than one
// substitution in their template (a project name and a built plugin path,
// say) render src themselves and call this directly instead of [project].
func (s *e2eSuite) writeCUE(dir, src string) {
	s.writeCUEFile(dir, "kevin.cue", src)
}

// writeCUEFile writes src to dir/name - for a named environment file
// (staging.kevin.cue) or a dotfile variant alongside the default kevin.cue -
// and registers cleanup of the project it names. A named environment's
// resources carry the project name suffixed with the environment's own.
func (s *e2eSuite) writeCUEFile(dir, name, src string) {
	t := s.T()
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600))
	match := projectRE.FindStringSubmatch(src)
	if len(match) == 0 {
		return
	}
	s.cleanupProject(match[1])
	if env := strings.TrimSuffix(name, ".kevin.cue"); env != "" && env != name {
		s.removeAtCleanup(match[1] + "-" + env)
	}
}

var projectRE = regexp.MustCompile(`project:\s*"([^"]+)"`)

// owns reports whether project is a name this suite made with [e2eSuite.name].
func (s *e2eSuite) owns(project string) bool {
	for _, name := range s.names {
		if name == project {
			return true
		}
	}
	return false
}

// cleanupProject removes the containers and network of project when the test
// ends, as a backstop for a test that fails before kevin's own teardown. It
// fails the test for a project this suite does not own.
func (s *e2eSuite) cleanupProject(project string) {
	s.Require().True(s.owns(project), "cleanup requires an invocation-owned project: %s", project)
	s.removeAtCleanup(project)
}

// removeAtCleanup registers the removal of project once, however many times
// it is asked for.
func (s *e2eSuite) removeAtCleanup(project string) {
	if s.cleaned == nil {
		s.cleaned = make(map[string]bool)
	}
	if s.cleaned[project] {
		return
	}
	s.cleaned[project] = true
	s.T().Cleanup(func() {
		remove := s.removeProject
		if remove == nil {
			remove = func(project string) { removeProjectResources(s.cli(), project) }
		}
		remove(project)
	})
}

// removeProjectResources force-removes every container labeled with project
// and its network, through the container CLI named by cli.
func removeProjectResources(cli, project string) {
	// t's own context is already done by the time Cleanup funcs run.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ids, _ := exec.CommandContext(ctx, cli, "ps", "-aq", "--filter", "label=kevin.project="+project).Output()
	for id := range strings.FieldsSeq(string(ids)) {
		_ = exec.CommandContext(ctx, cli, "rm", "-f", id).Run()
	}
	_ = exec.CommandContext(ctx, cli, "network", "rm", "kevin-"+project).Run()
}

// containerIDsForProject lists every container (running or not) labeled
// kevin.project=project.
func (s *e2eSuite) containerIDsForProject(project string) []string {
	s.T().Helper()
	out, err := exec.CommandContext(context.Background(), s.cli(), "ps", "-aq", "--filter", "label=kevin.project="+project).CombinedOutput()
	s.Require().NoError(err, "listing project containers: %s", out)
	return strings.Fields(string(out))
}

// requireNoKindCluster fails when kind still lists a cluster whose name
// contains name. It logs and checks nothing when the kind binary is absent.
func (s *e2eSuite) requireNoKindCluster(name string) {
	s.T().Helper()
	if _, err := exec.LookPath("kind"); err != nil {
		s.T().Log("kind not on PATH, skipping the cluster-removed check")
		return
	}
	out, err := exec.CommandContext(context.Background(), "kind", "get", "clusters").CombinedOutput()
	s.Require().NoError(err, "output:\n%s", out)
	s.NotContains(string(out), name, "the kind cluster must be deleted")
}

// startKevin starts the kevin binary against dir with args, streaming
// combined stdout+stderr into the process's buffer.
func (s *e2eSuite) startKevin(dir string, args ...string) *kevinProc {
	return s.startKevinWithEnv(dir, nil, args...)
}

// startKevinWithEnv is [e2eSuite.startKevin] with extraEnv appended to the
// subprocess's environment - for KEVIN_ENV or an env var a CEL expression
// reads.
func (s *e2eSuite) startKevinWithEnv(dir string, extraEnv []string, args ...string) *kevinProc {
	t := s.T()
	t.Helper()

	if slices.Contains(args, "run") || slices.Contains(args, "setup") {
		s.requireDocker()
	}
	buf := &syncBuffer{}
	cmd := exec.CommandContext(context.Background(), s.kevinBin(), args...)
	cmd.Dir = dir
	cmd.Stdout = buf
	cmd.Stderr = buf
	cmd.Env = s.kevinEnv(dir, extraEnv)
	require.NoError(t, cmd.Start(), "start kevin")
	return s.watch(cmd, buf)
}

// startClusterKevin is [e2eSuite.startKevin] for a process that owns a
// cluster, which stop gives [clusterStopGrace] to tear down.
func (s *e2eSuite) startClusterKevin(dir string, args ...string) *kevinProc {
	p := s.startKevin(dir, args...)
	p.grace = clusterStopGrace
	return p
}

// startKevinOnPTY is [e2eSuite.startKevin] with kevin's stdio on a
// pseudo-terminal, so it draws its live display instead of the plain
// event stream. p.buf holds the raw bytes, escape sequences included.
func (s *e2eSuite) startKevinOnPTY(dir string, args ...string) *kevinProc {
	t := s.T()
	t.Helper()

	s.requireDocker()
	cmd := exec.CommandContext(context.Background(), s.kevinBin(), args...)
	cmd.Dir = dir
	cmd.Env = s.kevinEnv(dir, nil)
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	require.NoError(t, err, "start kevin on a pty")

	buf := &syncBuffer{}
	go func() {
		_, _ = io.Copy(buf, ptmx)
	}()
	t.Cleanup(func() { _ = ptmx.Close() })
	return s.watch(cmd, buf)
}

// newChromeTab starts a headless Chrome with extra allocator options and
// returns one tab as a context, closed when the test ends. KEVIN_E2E_CHROME
// names the browser binary to use instead of the one chromedp finds. The test
// skips when this machine has no usable Chrome.
func (s *e2eSuite) newChromeTab(extra ...chromedp.ExecAllocatorOption) context.Context {
	t := s.T()
	t.Helper()

	opts := append(slices.Clone(chromedp.DefaultExecAllocatorOptions[:]), chromedp.Headless)
	if path := os.Getenv("KEVIN_E2E_CHROME"); path != "" {
		opts = append(opts, chromedp.ExecPath(path))
	}
	alloc, cancelAlloc := chromedp.NewExecAllocator(t.Context(), append(opts, extra...)...)
	t.Cleanup(cancelAlloc)
	tab, cancelTab := chromedp.NewContext(alloc)
	t.Cleanup(cancelTab)
	tab, cancelTimeout := context.WithTimeout(tab, 2*time.Minute)
	t.Cleanup(cancelTimeout)
	if err := chromedp.Do(tab); err != nil {
		t.Skipf("no usable Chrome: %v", err)
	}
	return tab
}

// spkiHash is the base64 SHA-256 of the first certificate's public key in
// pem, the form Chrome's --ignore-certificate-errors-spki-list takes.
func spkiHash(t *testing.T, pemData []byte) string {
	t.Helper()
	block, _ := pem.Decode(pemData)
	require.NotNil(t, block, "root.crt must be PEM")
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// kevinEnv is the environment a kevin subprocess runs in: this process's
// own, the relay image override, a KEVIN_USER_STATE_DIR under dir, and
// extraEnv, which wins over all of them.
func (s *e2eSuite) kevinEnv(dir string, extraEnv []string) []string {
	t := s.T()
	t.Helper()

	b := portBands()
	udpLow, udpHigh := b.udp.low, b.udp.high
	require.GreaterOrEqual(t, b.tcp.high-b.tcp.low+1, 1000, "ephemeral range starts too low for e2e port bands")
	env := append(os.Environ(), "NO_COLOR=1", "KEVIN_USER_STATE_DIR="+filepath.Join(dir, ".e2e-user-state"))
	// Podman rejects a host port range published to a single container port.
	if s.engine != podmanEngine {
		env = append(env, fmt.Sprintf("KEVIN_RELAY_UDP_HOST_PORTS=%d-%d", udpLow, udpHigh))
	}
	if !hasEnvKey(extraEnv, "KEVIN_RELAY_IMAGE") {
		image := relayDevTag
		if s.engine == podmanEngine {
			image = podmanRelayImage
		}
		env = append(env, "KEVIN_RELAY_IMAGE="+image)
	}
	return append(env, extraEnv...)
}

// watch tracks a started cmd's exit and stops it when the test ends.
func (s *e2eSuite) watch(cmd *exec.Cmd, buf *syncBuffer) *kevinProc {
	p := &kevinProc{cmd: cmd, buf: buf, waitCh: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.waitCh)
	}()
	s.T().Cleanup(p.stop)
	return p
}

// running reports whether p's process has not yet exited.
func (s *e2eSuite) running(p *kevinProc) bool {
	select {
	case <-p.waitCh:
		return false
	default:
		return true
	}
}

// assertServing fails unless p's console answers before and after duration
// while p keeps running uninterrupted.
func (s *e2eSuite) assertServing(p *kevinProc, duration time.Duration) {
	s.T().Helper()
	var console string
	for _, row := range addrRE.FindAllStringSubmatch(p.buf.String(), -1) {
		if row[1] == "console" {
			console = row[2]
		}
	}
	s.Require().NotEmpty(console, p.buf.String())
	resp := httpGet(s.T(), &http.Client{Timeout: 5 * time.Second}, "http://"+console+"/")
	s.Require().Equal(http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	select {
	case <-p.waitCh:
		s.Require().FailNow("kevin exited instead of waiting for an interrupt", p.buf.String())
	case <-time.After(duration):
	}
	resp = httpGet(s.T(), &http.Client{Timeout: 5 * time.Second}, "http://"+console+"/")
	s.Require().Equal(http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
}

// startAndWaitFor starts kevin once and waits for positive readiness.
func (s *e2eSuite) startAndWaitFor(dir, until string, timeout time.Duration, args ...string) *kevinProc {
	s.T().Helper()
	p := s.startKevin(dir, args...)
	s.waitFor(p, until, timeout)
	return p
}

// waitFor blocks until p's output contains until, or timeout elapses -
// failing the test on the timeout rather than hanging.
func (s *e2eSuite) waitFor(p *kevinProc, until string, timeout time.Duration) {
	t := s.T()
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if p.buf.Contains(until) {
			return
		}
		if !s.running(p) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !p.buf.Contains(until) {
		t.Fatalf("timed out waiting for %q, output:\n%s", until, p.buf.String())
	}
}

// waitExit blocks on p's exit, failing the test on a hard timeout rather
// than hanging forever - the guard against exactly the kind of hang the
// "kevin run --keep" regression produced.
func (s *e2eSuite) waitExit(p *kevinProc, timeout time.Duration) int {
	t := s.T()
	t.Helper()

	select {
	case <-p.waitCh:
		return exitCodeOf(p.err)
	case <-time.After(timeout):
		_ = p.cmd.Process.Kill()
		<-p.waitCh
		t.Fatalf("kevin did not exit within %s, output:\n%s", timeout, p.buf.String())
		return -1
	}
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode()
	}
	return -1
}

// runUntil starts kevin against dir with args, waits for until to appear in
// its combined output, sends SIGINT, and waits for exit.
func (s *e2eSuite) runUntil(dir, until string, args ...string) (string, int) {
	p := s.startKevin(dir, args...)
	s.waitFor(p, until, defaultTimeout)
	s.Require().NoError(p.interrupt(), "send SIGINT")
	code := s.waitExit(p, defaultTimeout)
	return p.buf.String(), code
}

// runToCompletion starts kevin against dir with args and waits for it to
// exit on its own - for one-shot commands (validate, init, plugin list,
// setup) that don't need an interrupt.
func (s *e2eSuite) runToCompletion(dir string, args ...string) (string, int) {
	p := s.startKevin(dir, args...)
	code := s.waitExit(p, defaultTimeout)
	return p.buf.String(), code
}

// runToCompletionWithEnv is [e2eSuite.runToCompletion] with extraEnv
// appended to the subprocess's environment.
func (s *e2eSuite) runToCompletionWithEnv(dir string, extraEnv []string, args ...string) (string, int) {
	p := s.startKevinWithEnv(dir, extraEnv, args...)
	code := s.waitExit(p, defaultTimeout)
	return p.buf.String(), code
}

// readLogs reads dir's durable step log (.kevin/logs.ndjson).
func (s *e2eSuite) readLogs(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, ".kevin", "logs.ndjson"))
	s.Require().NoError(err)
	return string(b)
}

// sigkill sends SIGKILL to p and waits for it to die - for the
// crash-resilience test, a real crash rather than a clean Ctrl-C.
func (s *e2eSuite) sigkill(p *kevinProc) {
	_ = p.cmd.Process.Signal(syscall.SIGKILL)
	s.waitExit(p, defaultTimeout)
}

// newCertPool parses pem (a project's root.crt) into a cert pool.
func newCertPool(pem []byte) *x509.CertPool {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		panic("e2e: root.crt did not parse as PEM")
	}
	return pool
}

// proxyHTTPClient is the Go equivalent of curl --proxy --cacert: it routes
// every request through proxyAddr and trusts only pool.
func proxyHTTPClient(proxyAddr string, pool *x509.CertPool) *http.Client {
	proxyURL, err := url.Parse("http://" + proxyAddr)
	if err != nil {
		panic(err)
	}
	return &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		Proxy:           http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{RootCAs: pool},
	}}
}

// httpGet issues a GET through client with a real context, so callers stay
// noctx-clean without doing this boilerplate themselves.
func httpGet(t *testing.T, client *http.Client, target string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	return resp
}

// readAll reads r fully, failing the test on error.
func readAll(t *testing.T, r io.Reader) string {
	t.Helper()
	body, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(body)
}

func TestKevinProc(t *testing.T) {
	t.Run("stop ends a running process", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), "sleep", "60")
		require.NoError(t, cmd.Start())
		p := &kevinProc{cmd: cmd, buf: &syncBuffer{}, waitCh: make(chan struct{})}
		go func() {
			p.err = cmd.Wait()
			close(p.waitCh)
		}()

		p.stop()
		select {
		case <-p.waitCh:
		default:
			require.Fail(t, "a running process must be stopped")
		}
		p.stop()
	})

	t.Run("interrupt tolerates an exited process", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), "true")
		require.NoError(t, cmd.Run())
		p := &kevinProc{cmd: cmd}
		require.NoError(t, p.interrupt())
	})
}

func TestCopyDockerConfig(t *testing.T) {
	t.Run("drops proxies and keeps the rest", func(t *testing.T) {
		source := t.TempDir()
		hostConfig := `{"auths":{"r.example":{"auth":"x"}},"credsStore":"s","currentContext":"c","proxies":{"default":{"httpProxy":"http://p"}}}`
		require.NoError(t, os.WriteFile(filepath.Join(source, "config.json"), []byte(hostConfig), 0o600))
		require.NoError(t, os.Mkdir(filepath.Join(source, "contexts"), 0o755))
		dir := t.TempDir()

		require.NoError(t, copyDockerConfig(source, dir))

		got, err := os.ReadFile(filepath.Join(dir, "config.json"))
		require.NoError(t, err)
		var config map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(got, &config))
		require.NotContains(t, config, "proxies")
		for _, key := range []string{"auths", "credsStore", "currentContext"} {
			require.Contains(t, config, key)
		}
		target, err := os.Readlink(filepath.Join(dir, "contexts"))
		require.NoError(t, err)
		require.Equal(t, filepath.Join(source, "contexts"), target)
		orig, err := os.ReadFile(filepath.Join(source, "config.json"))
		require.NoError(t, err)
		require.JSONEq(t, hostConfig, string(orig), "the host's own file must not change")
	})

	t.Run("missing source gives an empty config", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, copyDockerConfig(filepath.Join(t.TempDir(), "absent"), dir))
		got, err := os.ReadFile(filepath.Join(dir, "config.json"))
		require.NoError(t, err)
		require.JSONEq(t, `{}`, string(got))
	})
}

func TestIsolatedDockerConfig(t *testing.T) {
	source := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "config.json"), []byte(`{"auths":{},"proxies":{"default":{}}}`), 0o600))
	t.Setenv("DOCKER_CONFIG", source)
	previous := hostDockerConfig
	t.Cleanup(func() { hostDockerConfig = previous })

	dir, err := isolatedDockerConfig()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	require.Equal(t, dir, os.Getenv("DOCKER_CONFIG"))
	require.Equal(t, source, hostDockerConfig)
	got, err := os.ReadFile(filepath.Join(dir, "config.json"))
	require.NoError(t, err)
	require.NotContains(t, string(got), "proxies")
}

func TestSuiteNames(t *testing.T) {
	s := &e2eSuite{}
	s.SetT(t)
	first := s.name("kevin-e2e-x")
	require.Equal(t, first, s.name("kevin-e2e-x"), "one base keeps one name for the suite")
	other := &e2eSuite{}
	other.SetT(t)
	require.NotEqual(t, first, other.name("kevin-e2e-x"), "another run gets another name")
	require.Regexp(t, `^kevin-e2e-x-[0-9a-f]{8}$`, first)
}

func TestCleanupRegistration(t *testing.T) {
	var removed []string
	s := &e2eSuite{removeProject: func(project string) { removed = append(removed, project) }}
	s.SetT(t)
	project := s.name("kevin-e2e-reg")

	t.Run("named environment", func(t *testing.T) {
		s.SetT(t)
		s.writeCUEFile(t.TempDir(), "staging.kevin.cue", `project: "`+project+`"`)
		s.writeCUEFile(t.TempDir(), ".kevin.cue", `project: "`+project+`"`)
	})
	require.ElementsMatch(t, []string{project, project + "-staging"}, removed, "each project and environment is removed once")

	s.SetT(t)
	require.True(t, s.owns(project))
	require.False(t, s.owns("kevin-e2e-reg"), "the base name is not the owned name")
	require.False(t, s.owns("kevin-e2e-other-00000000"), "a name another run made is refused")
}
