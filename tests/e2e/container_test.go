//go:build e2e

package e2e

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
)

// containerRelayCUE brings up a real nginx container with an expose entry
// routed through the environment's relay (relay: true) instead of a
// published host port. web_ready proves the "expose_web" system output (a
// socks5:// upstream) is dialable through the relay's SOCKS5 gateway, the
// same way examples/kind's apiserver_ready proves builtin:kubernetes's own
// expose entries. fetch then proves the "forward_web" system output (the
// plain host:port the engine's own local forward publishes on loopback) is
// dialable directly, with no SOCKS5 awareness needed - curl runs on the
// host via builtin:exec, not inside a container.
const containerRelayCUE = `project: "%s"

env: {
	web: {
		uses:  "builtin:container"
		label: "Web Server"
		with: {
			image:  "nginx:alpine"
			expose: web: {port: 80, relay: true}
		}
	}
	web_ready: {
		uses:  "builtin:wait"
		label: "Web Ready"
		needs: ["web"]
		with: tcp: address: "${needs.web.system.expose_web}"
	}
	fetch: {
		uses:  "builtin:exec"
		label: "Fetch"
		needs: ["web", "web_ready"]
		with: up: command: ["sh", "-c", "curl -s http://${needs.web.system.forward_web}/ | grep -o 'Welcome to nginx' | head -1"]
	}
	check: {
		uses:  "builtin:exec"
		label: "Check"
		needs: ["fetch"]
		with: up: command: ["sh", "-c", "echo BODY: ${needs.fetch.out.stdout}"]
	}
}
`

// ContainerRelaySuite covers a user exposing a container port through the
// relay: builtin:container's expose.relay - an expose entry that skips
// docker --publish and reaches the container through the project's relay
// instead.
//
// Tier: e2e.
type ContainerRelaySuite struct {
	e2eSuite
}

func TestContainerRelaySuite(t *testing.T) {
	suite.Run(t, new(ContainerRelaySuite))
}

// TestRelayEntryReachesContainer proves a relay: true expose entry is
// reachable both through the relay's SOCKS5 gateway (expose_web, checked by
// web_ready) and through the engine's own host-side forward (forward_web,
// checked by fetch/check).
func (s *ContainerRelaySuite) TestRelayEntryReachesContainer() {
	s.requireDocker()

	project := s.name("kevin-e2e-container-relay")
	dir := s.project(project, containerRelayCUE)

	p := s.startKevin(dir, "-C", dir, "run")
	s.waitFor(p, stepLine("check", "ready"), defaultTimeout)

	s.Require().NoError(p.interrupt())
	code := s.waitExit(p, defaultTimeout)
	s.Equal(0, code, "output:\n%s", p.buf.String())

	logs := s.readLogs(dir)
	s.Contains(logs, "BODY: ", "check step must have run")
	s.Contains(logs, "Welcome to nginx",
		"fetch must reach the real nginx container through the forward_web host:port")
}

// socatImage is pinned by digest so a moved tag cannot change the suite.
const socatImage = "alpine/socat@sha256:5aa280c6fc5bee94dbd2bbdf2a58d30f50396eaa110be84b03636945b157ae68"

// udpEchoStep renders one socat container echoing every datagram, with its
// forward_echo address printed by an exec step for the test to dial.
func udpEchoStep(name string) string {
	return fmt.Sprintf(udpEchoStepCUE, name, strconv.Quote(socatImage))
}

const udpEchoStepCUE = `
	%[1]s: {
		uses:  "builtin:container"
		with: {
			image: %[2]s
			cmd:   ["UDP4-RECVFROM:5000,fork", "EXEC:/bin/cat"]
			expose: echo: {port: 5000, protocol: "udp", relay: true}
		}
	}
	%[1]s_addr: {
		uses:  "builtin:exec"
		needs: ["%[1]s"]
		with: up: command: ["sh", "-c", "echo UDPADDR-%[1]s=${needs.%[1]s.system.forward_echo}"]
	}
`

// renderedProject writes a project whose env is steps, an already-rendered
// CUE fragment, and returns its directory.
func (s *e2eSuite) renderedProject(project, steps string) string {
	s.pullImage(socatImage)
	dir := s.T().TempDir()
	s.writeCUE(dir, proxyBlock(s.T())+fmt.Sprintf("project: %q\n\nenv: {%s}\n", project, steps))
	return dir
}

var udpAddrRE = regexp.MustCompile(`UDPADDR-(\w+)=([0-9.]+:\d+)`)

// udpAddr reads the forward_echo address the named step's exec printed,
// waiting for the durable log to catch up with the step's ready line.
func (s *e2eSuite) udpAddr(dir, name string) string {
	var addr string
	s.Require().Eventually(func() bool {
		b, err := os.ReadFile(filepath.Join(dir, ".kevin", "logs.ndjson"))
		if err != nil {
			return false
		}
		for _, m := range udpAddrRE.FindAllStringSubmatch(string(b), -1) {
			if m[1] == name {
				addr = m[2]
				return true
			}
		}
		return false
	}, 10*time.Second, 200*time.Millisecond, "no UDPADDR line for %s", name)
	return addr
}

// TestUDPRelayRoundTripsConcurrentClients proves a udp relay: true entry
// echoes through the forward_echo port, for two clients at once.
func (s *ContainerRelaySuite) TestUDPRelayRoundTripsConcurrentClients() {
	s.requireDocker()
	s.udpRoundTrip("kevin-e2e-container-udp")
}

// udpRoundTrip runs a udp relay: true echo container and sends a datagram
// from two clients at once through its forward_echo port, with the suite's
// engine.
func (s *e2eSuite) udpRoundTrip(projectPrefix string, args ...string) {
	project := s.name(projectPrefix)
	dir := s.renderedProject(project, udpEchoStep("udp"))

	p := s.startKevin(dir, append(append([]string{"-C", dir}, args...), "run")...)
	s.waitFor(p, stepLine("udp_addr", "ready"), defaultTimeout)
	addr := s.udpAddr(dir, "udp")

	var wg sync.WaitGroup
	replies := make([]string, 2)
	for i := range replies {
		wg.Go(func() {
			var d net.Dialer
			conn, err := d.DialContext(s.T().Context(), "udp", addr)
			if err != nil {
				return
			}
			defer conn.Close() //nolint:errcheck // a UDP socket close has nothing to report
			msg := fmt.Sprintf("client-%d", i)
			buf := make([]byte, 64)
			// The relay's association may need a moment, so retry the send.
			for range 10 {
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				if _, err := conn.Write([]byte(msg)); err != nil {
					return
				}
				if n, err := conn.Read(buf); err == nil {
					replies[i] = string(buf[:n])
					return
				}
			}
		})
	}
	wg.Wait()
	// The relay fans a reply out to every client, so a client may see the other's echo.
	for i, r := range replies {
		s.Contains([]string{"client-0", "client-1"}, r, "client %d must get an echo back", i)
	}

	s.Require().NoError(p.interrupt())
	s.Equal(0, s.waitExit(p, defaultTimeout), "output:\n%s", p.buf.String())
}

// containerSetupCUE keeps a busybox container in the setup scope. The env
// step prints the container name it reads from ${setup.keep.out.name}.
const containerSetupCUE = `project: "%s"

setup: keep: {
	uses: "builtin:container"
	with: {image: "busybox:stable", cmd: ["sleep", "3600"]}
}
env: show: {
	uses:  "builtin:exec"
	needs: ["setup.keep"]
	with: up: command: ["sh", "-c", "echo SETUPNAME=${setup.keep.out.name}"]
}
`

var setupNameRE = regexp.MustCompile(`SETUPNAME=(kevin-[\w.-]+)`)

// ContainerSetupSuite covers a user keeping a container in the setup scope:
// kevin setup brings it up, kevin run reads its outputs, and kevin teardown
// removes it.
//
// Tier: e2e.
type ContainerSetupSuite struct {
	e2eSuite
}

func TestContainerSetupSuite(t *testing.T) {
	suite.Run(t, new(ContainerSetupSuite))
}

// containerAccepts reports whether docker can run a command in the named
// container.
func (s *ContainerSetupSuite) containerAccepts(name string) bool {
	return exec.CommandContext(s.T().Context(), "docker", "exec", name, "true").Run() == nil
}

// TestSetupContainerOutputsReachRunUntilTeardown proves a setup container
// outlives kevin setup, its name renders into a later kevin run, and kevin
// teardown removes it.
func (s *ContainerSetupSuite) TestSetupContainerOutputsReachRunUntilTeardown() {
	s.requireDocker()

	project := s.name("kevin-e2e-container-setup")
	dir := s.project(project, containerSetupCUE)

	tornDown := false
	s.T().Cleanup(func() {
		if tornDown {
			return
		}
		p := s.startKevin(dir, "-C", dir, "teardown")
		s.waitExit(p, defaultTimeout)
	})

	out, code := s.runToCompletion(dir, "-C", dir, "setup")
	s.Require().Equal(0, code, "kevin setup output:\n%s", out)
	s.Require().Contains(out, stepLine("keep", "ready"))

	out, code = s.runUntil(dir, stepLine("show", "ready"), "-C", dir, "run")
	s.Require().Equal(0, code, "kevin run output:\n%s", out)

	m := setupNameRE.FindStringSubmatch(s.readLogs(dir))
	s.Require().NotNil(m, "kevin run must print the setup container's name")
	name := m[1]
	s.True(s.containerAccepts(name), "the setup container must survive kevin run")

	out, code = s.runToCompletion(dir, "-C", dir, "teardown")
	tornDown = true
	s.Require().Equal(0, code, "kevin teardown output:\n%s", out)
	s.False(s.containerAccepts(name), "kevin teardown must remove the setup container")
}

// containerBuildCUE builds an image from app/Dockerfile.web with the app
// directory as the build context. The page command fetches the file baked into it.
const containerBuildCUE = `project: "%s"

env: {
	web: {
		uses: "builtin:container"
		with: {
			build: {context: "app", dockerfile: "Dockerfile.web"}
			expose: web: port: 80
		}
	}
	web_ready: {
		uses:  "builtin:wait"
		needs: ["web"]
		with: tcp: address: "${needs.web.out.host_80}"
	}
}

commands: page: {
	needs: ["web"]
	run: ["sh", "-c", "curl -s http://${needs.web.out.host_80}/baked.txt"]
}
`

// ContainerBuildSuite covers a user running a container built from a
// Dockerfile kept in a project subdirectory.
//
// Tier: e2e.
type ContainerBuildSuite struct {
	e2eSuite
}

func TestContainerBuildSuite(t *testing.T) {
	suite.Run(t, new(ContainerBuildSuite))
}

// TestBuildFromSubdirectoryServesBakedFile proves the Dockerfile in the
// build context was built and its container ran: the page the Dockerfile
// copied into the image is served.
func (s *ContainerBuildSuite) TestBuildFromSubdirectoryServesBakedFile() {
	s.requireDocker()
	s.pullImage("nginx:alpine")

	project := s.name("kevin-e2e-container-build")
	dir := s.project(project, containerBuildCUE)

	// Per-run content keeps BuildKit's layer cache from serving an earlier run's file.
	baked := "baked-by-dockerfile-" + project
	app := filepath.Join(dir, "app")
	s.Require().NoError(os.Mkdir(app, 0o750))
	s.Require().NoError(os.WriteFile(filepath.Join(app, "Dockerfile.web"),
		[]byte("FROM nginx:alpine\nCOPY --chmod=644 baked.txt /usr/share/nginx/html/baked.txt\n"), 0o600))
	s.Require().NoError(os.WriteFile(filepath.Join(app, "baked.txt"), []byte(baked+"\n"), 0o600))

	p := s.startAndWaitFor(dir, stepLine("web_ready", "ready"), defaultTimeout, "-C", dir, "run")

	out, code := s.runToCompletion(dir, "-C", dir, "do", "page")
	s.Equal(0, code, "kevin do output:\n%s", out)
	s.Contains(out, baked)

	s.Require().NoError(p.interrupt())
	s.Equal(0, s.waitExit(p, defaultTimeout), "output:\n%s", p.buf.String())
}
