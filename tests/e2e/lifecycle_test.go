//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
)

// lifecycleCUE brings up a real container (web) and a dependent (probe), so
// teardown order and --keep/crash survival are observable against real
// docker resources.
const lifecycleCUE = `project: "%s"

env: {
	web: {
		uses:  "builtin:container"
		label: "Web Server"
		with: {
			image:  "nginx:alpine"
			expose: web: {port: 80}
		}
	}
	probe: {
		uses:  "builtin:container"
		label: "Probe"
		needs: ["web"]
		with: {
			image: "busybox:stable"
			cmd:   ["sleep", "3600"]
		}
	}
}

commands: check: {
	needs: ["web", "probe"]
	run: ["sh", "-c", "docker exec \"${needs.web.out.name}\" true && docker exec \"${needs.probe.out.name}\" true"]
}
`

// LifecycleSuite covers a user running an environment with kevin run: its
// basic lifecycle. Each test needs a differently shaped run (plain, --keep,
// --debug, crashed), so this suite sets up a fresh project per test method
// rather than sharing one SetupSuite bring-up.
//
// Tier: e2e.
type LifecycleSuite struct {
	e2eSuite
}

func TestLifecycleSuite(t *testing.T) {
	suite.Run(t, new(LifecycleSuite))
}

func (s *LifecycleSuite) SetupTest() {
	s.requireDocker()
}

// TestRunPrintsAddressesAndTearsDownInReverseOrder covers the plain "kevin
// run" path: the address/hint lines, both steps reaching ready, and Ctrl-C
// removing probe before web.
func (s *LifecycleSuite) TestRunPrintsAddressesAndTearsDownInReverseOrder() {
	project := s.name("kevin-e2e-lifecycle")
	dir := s.project(project, lifecycleCUE)

	out, code := s.runUntil(dir, stepLine("probe", "ready"), "-C", dir, "run")
	s.Equal(0, code, "output:\n%s", out)

	s.NotContains(out, "\x1b[", "a piped run must not draw the live display")
	s.Contains(out, "console  http://", "must print the console address")
	s.Contains(out, "proxy    http://", "must print the proxy address")
	s.Contains(out, "export HTTP_PROXY=", "must print the shell hint")
	s.Contains(out, stepLine("web", "ready"))

	probeRemoved := strings.Index(out, stepLine("probe", "removed"))
	webRemoved := strings.Index(out, stepLine("web", "removed"))
	s.Require().NotEqual(-1, probeRemoved, "probe must be removed")
	s.Require().NotEqual(-1, webRemoved, "web must be removed")
	s.Less(probeRemoved, webRemoved, "probe (the dependent) must be torn down before web")
}

// TestDebugFlagOnATerminalUsesThePlainStream covers --debug on a terminal:
// the live display is replaced by the plain line-per-event stream, at debug
// level.
func (s *LifecycleSuite) TestDebugFlagOnATerminalUsesThePlainStream() {
	project := s.name("kevin-e2e-lifecycle-pty-debug")
	dir := s.project(project, lifecycleCUE)

	p := s.startKevinOnPTY(dir, "-C", dir, "--debug", "run")
	s.waitFor(p, stepLine("probe", "ready"), defaultTimeout)

	s.Require().NoError(p.interrupt())
	s.Equal(0, s.waitExit(p, defaultTimeout), "output:\n%q", p.buf.String())
	out := p.buf.String()

	s.NotRegexp(`\r\x1b\[\d+A\x1b\[J`, out, "--debug must not redraw the live list")
	s.Contains(out, " DEBUG ", "debug flag must produce debug-level log lines")
}

// TestKevinLogHasDebugJSONLines covers the .kevin/kevin.log file: it exists
// and carries full JSON lines at debug level even without --debug on the
// terminal.
func (s *LifecycleSuite) TestKevinLogHasDebugJSONLines() {
	project := s.name("kevin-e2e-lifecycle-log")
	dir := s.project(project, lifecycleCUE)

	_, code := s.runUntil(dir, stepLine("probe", "ready"), "-C", dir, "run")
	s.Equal(0, code)

	logPath := filepath.Join(dir, ".kevin", "kevin.log")
	data, err := os.ReadFile(logPath)
	s.Require().NoError(err, "kevin.log must exist")

	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	s.Require().NotEmpty(lines)
	sawDebug := false
	for _, line := range lines {
		s.True(strings.HasPrefix(line, "{"), "kevin.log lines must be JSON: %q", line)
		if strings.Contains(line, `"level":"DEBUG"`) {
			sawDebug = true
		}
	}
	s.True(sawDebug, "kevin.log must contain debug-level lines even without --debug on the terminal")
}

// TestKeepBlocksForInterruptAndLeavesContainers is the regression guard for
// the bug where "kevin run --keep" returned immediately instead of blocking
// for Ctrl-C: it must still be running several seconds after reaching
// ready, and on interrupt it must leave the containers running.
func (s *LifecycleSuite) TestKeepBlocksForInterruptAndLeavesContainers() {
	project := s.name("kevin-e2e-lifecycle-keep")
	dir := s.project(project, lifecycleCUE)

	p := s.startKevin(dir, "-C", dir, "run", "--keep")
	s.waitFor(p, stepLine("probe", "ready"), defaultTimeout)

	s.assertServing(p, 3*time.Second)

	s.Require().NoError(p.interrupt())
	code := s.waitExit(p, defaultTimeout)
	s.Equal(0, code, "output:\n%s", p.buf.String())

	out, code := s.runToCompletion(dir, "-C", dir, "do", "check")
	s.Equal(0, code, "kept containers must accept commands, output:\n%s", out)
}

// TestCrashLeavesContainersAndSecondRunReconciles covers a crash: a
// SIGKILL (a real crash, not Ctrl-C) leaves the containers running, and a
// second run afterward still succeeds.
func (s *LifecycleSuite) TestCrashLeavesContainersAndSecondRunReconciles() {
	project := s.name("kevin-e2e-lifecycle-crash")
	dir := s.project(project, lifecycleCUE)

	p := s.startKevin(dir, "-C", dir, "run")
	s.waitFor(p, stepLine("probe", "ready"), defaultTimeout)
	s.sigkill(p)

	out, code := s.runToCompletion(dir, "-C", dir, "do", "check")
	s.Require().Equal(0, code, "containers must accept commands after a crash, output:\n%s", out)

	out, code = s.runUntil(dir, stepLine("probe", "ready"), "-C", dir, "run")
	s.Equal(0, code, "a second run after a crash must still succeed, output:\n%s", out)
}

// TestDetachStartsInBackgroundAndStopTearsDown covers "kevin run --detach":
// the parent returns immediately with the console/proxy addresses, a
// second run against the same project fails fast, and "kevin stop" stops
// the detached environment.
func (s *LifecycleSuite) TestDetachStartsInBackgroundAndStopTearsDown() {
	project := s.name("kevin-e2e-lifecycle-detach")
	dir := s.project(project, lifecycleCUE)

	s.T().Cleanup(func() {
		out, code := s.runToCompletion(dir, "-C", dir, "stop")
		s.Equal(0, code, "detached cleanup:\n%s", out)
	})
	out, code := s.runToCompletion(dir, "-C", dir, "run", "--detach")
	s.Equal(0, code, "output:\n%s", out)
	s.Contains(out, "started in background", "must report the detached pid/log")
	s.Contains(out, "console  http://", "must still print the console address once it's up")

	out, code = s.runToCompletion(dir, "-C", dir, "run")
	s.NotEqual(0, code, "a second run against the same project must fail fast")
	s.Contains(out, "already running", "output:\n%s", out)

	s.Require().Eventually(func() bool {
		_, checkCode := s.runToCompletion(dir, "-C", dir, "do", "check")
		return checkCode == 0
	}, defaultTimeout, 200*time.Millisecond, "the detached environment must accept commands")

	out, code = s.runToCompletion(dir, "-C", dir, "stop")
	s.Equal(0, code, "output:\n%s", out)
	s.Contains(out, "stopped")
	// Only the built binary proves that the run process outlives its teardown,
	// which is what makes stop return after everything is gone.
	s.Empty(s.containerIDsForProject(project), "stop must wait for teardown")
}

// piped and dumb-terminal fallback: covered implicitly by every test above,
// since a subprocess's stdout/stderr piped into a syncBuffer is never a
// terminal, so wantsLiveUI is always false and kevin always falls back to
// the plain per-event stream that stepLine matches against.

// TestRunOnATerminalRedrawsTheStepList covers the live display: on a
// terminal kevin rewrites its step list in place with cursor-up and erase
// sequences, where a piped run (every other test here) gets plain lines.
func (s *LifecycleSuite) TestRunOnATerminalRedrawsTheStepList() {
	project := s.name("kevin-e2e-lifecycle-pty")
	dir := s.project(project, lifecycleCUE)

	p := s.startKevinOnPTY(dir, "-C", dir, "run")
	s.waitFor(p, "2 ready", defaultTimeout)

	s.Require().NoError(p.interrupt())
	s.Equal(0, s.waitExit(p, defaultTimeout), "output:\n%q", p.buf.String())
	out := p.buf.String()

	s.Regexp(`\r\x1b\[\d+A\x1b\[J`, out, "the list must be redrawn with cursor-up and erase")
	s.Contains(out, "Web Server  running", "a running step must get its own row")
	s.NotContains(out, stepLine("web", "up"), "the plain event stream must not be written alongside the live list")
}

// podmanCUE brings up a container and a dependent host command.
const podmanCUE = `project: "%s"

env: {
	web: {
		uses: "builtin:container"
		with: {
			image: "busybox:stable"
			cmd:   ["sleep", "3600"]
		}
	}
	probe: {
		uses:  "builtin:exec"
		needs: ["web"]
		with: up: command: ["true"]
	}
}
`

// PodmanSuite covers a user running an environment on Podman with kevin
// --engine podman run: steps reach ready, Ctrl-C exits 0, and the
// environment is gone.
//
// Tier: e2e.
type PodmanSuite struct {
	e2eSuite
}

func TestPodmanSuite(t *testing.T) {
	suite.Run(t, new(PodmanSuite))
}

func (s *PodmanSuite) SetupTest() {
	s.engine = podmanEngine
	s.requireDocker()
	s.pullImage("busybox:stable")
}

// TestRunReadiesInterruptsAndLeavesNothingBehind covers kevin --engine
// podman run: both steps ready, a clean exit on Ctrl-C with both steps
// removed, and the same project running again with no container of it left
// in between.
func (s *PodmanSuite) TestRunReadiesInterruptsAndLeavesNothingBehind() {
	project := s.name("kevin-e2e-podman")
	dir := s.project(project, podmanCUE)

	out, code := s.runUntil(dir, stepLine("probe", "ready"), "-C", dir, "--engine", "podman", "run")
	s.Equal(0, code, "output:\n%s", out)
	s.Contains(out, stepLine("web", "ready"))

	s.Contains(out, stepLine("probe", "removed"))
	s.Contains(out, stepLine("web", "removed"))
	s.Empty(s.containerIDsForProject(project), "no container of the project may remain")

	out, code = s.runUntil(dir, stepLine("probe", "ready"), "-C", dir, "--engine", "podman", "run")
	s.Equal(0, code, "a second run must succeed, output:\n%s", out)
}

// TestUDPRelayRoundTrips covers a udp relay: true container on Podman with
// the UDP host port range set: a datagram echoes back through forward_echo.
func (s *PodmanSuite) TestUDPRelayRoundTrips() {
	s.udpRoundTrip("kevin-e2e-podman-udp", "--engine", "podman")
}
