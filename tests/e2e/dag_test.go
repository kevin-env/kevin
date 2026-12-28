//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
)

// dagCUE mirrors examples/echo/kevin.cue: a fans out to b and c, d joins
// them, hold keeps the env up briefly, boom always fails, and e (which
// needs boom) must never start. hold's duration is shrunk from the
// example's 10s to keep the suite fast.
const dagCUE = `project: "%s"

plugins: echo: {
	cmd: %s
	config: greeting: "hello from the provider config"
}

env: {
	a: {
		uses:  "echo:echo"
		label: "Root"
		with: {
			message: "hello from a"
			outputs: greeting: "hi"
		}
	}
	b: {
		uses:  "echo:echo"
		label: "Parallel B"
		needs: ["a"]
		with: message: "b starts only after a is ready"
	}
	c: {
		uses:  "echo:echo"
		label: "Parallel C (delayed)"
		needs: ["a"]
		with: {
			message: "c runs at the same time as b"
			delay:   "300ms"
		}
	}
	d: {
		uses:  "echo:echo"
		label: "Join B+C"
		needs: ["b", "c"]
		with: message: "d waits for both b and c"
	}
	hold: {
		uses:  "builtin:wait"
		label: "Hold Open"
		needs: ["d"]
		with: duration: "1s"
	}
	boom: {
		uses:  "echo:fail"
		label: "Always Fails"
		needs: ["hold"]
	}
	e: {
		uses:  "echo:echo"
		label: "Never Runs"
		needs: ["boom"]
		with: message: "e never runs, because boom fails"
	}
}
`

// DAGSuite covers a user running a DAG: ordering, failure propagation, and
// rerunning a step with its dependents. SetupSuite runs the DAG once to
// completion and captures its output/exit code; the TestXxx methods each
// assert a different facet of that one run, except TestRerunCascade, which
// starts a run of its own.
//
// Tier: e2e.
type DAGSuite struct {
	e2eSuite

	output   string
	logs     string // .kevin/logs.ndjson: every step's own log lines
	exitCode int
}

func TestDAGSuite(t *testing.T) {
	suite.Run(t, new(DAGSuite))
}

func (s *DAGSuite) SetupSuite() {
	s.requireDocker()

	project := s.name("kevin-e2e-dag")
	dir := s.T().TempDir()
	src := fmt.Sprintf(dagCUE, project, strconv.Quote(s.echoPluginBin()))
	s.writeCUE(dir, proxyBlock(s.T())+src)

	p := s.startKevin(dir, "-C", dir, "run")

	// boom fails only after hold is up; wait for that, then confirm run
	// blocks for the interrupt instead of tearing itself down automatically
	// - this is the regression guard for the bug where a failed step made
	// the process exit 0 with no interrupt at all.
	s.waitFor(p, stepLine("boom", "failed:"), defaultTimeout)
	s.assertServing(p, time.Second)

	s.Require().NoError(p.interrupt())
	s.exitCode = s.waitExit(p, defaultTimeout)
	s.output = p.buf.String()

	logData, err := os.ReadFile(filepath.Join(dir, ".kevin", "logs.ndjson"))
	s.Require().NoError(err)
	s.logs = string(logData)
}

func (s *DAGSuite) TestFanOutFanInOrdering() {
	aReady := strings.Index(s.output, stepLine("a", "ready"))
	bUp := strings.Index(s.output, stepLine("b", "up"))
	cUp := strings.Index(s.output, stepLine("c", "up"))
	dUp := strings.Index(s.output, stepLine("d", "up"))
	bReady := strings.Index(s.output, stepLine("b", "ready"))
	cReady := strings.Index(s.output, stepLine("c", "ready"))

	s.Require().NotEqual(-1, aReady)
	s.Require().NotEqual(-1, bUp)
	s.Require().NotEqual(-1, cUp)
	s.Require().NotEqual(-1, dUp)

	s.Less(aReady, bUp, "b must start only after a is ready")
	s.Less(aReady, cUp, "c must start only after a is ready")
	s.Less(bReady, dUp, "d must wait for b")
	s.Less(cReady, dUp, "d must wait for c")
}

func (s *DAGSuite) TestENeverStarts() {
	s.NotContains(s.output, stepLine("e", "up"), "e depends on boom, which always fails, so e must never start")
}

// TestReverseTeardownOrderAfterFailure checks d, b, c, a are torn down in
// reverse dependency order. hold has no observable "removed" line of its
// own - builtin:wait implements no Down, so the engine marks it Removed in
// the console without emitting terminal text for it - but its Up (and
// boom's failure right after) already proved it came up first.
func (s *DAGSuite) TestReverseTeardownOrderAfterFailure() {
	dRemoved := strings.Index(s.output, stepLine("d", "removed"))
	bRemoved := strings.Index(s.output, stepLine("b", "removed"))
	cRemoved := strings.Index(s.output, stepLine("c", "removed"))
	aRemoved := strings.Index(s.output, stepLine("a", "removed"))

	s.Require().NotEqual(-1, dRemoved, "d must be removed")
	s.Require().NotEqual(-1, bRemoved, "b must be removed")
	s.Require().NotEqual(-1, cRemoved, "c must be removed")
	s.Require().NotEqual(-1, aRemoved, "a must be removed")

	s.Less(dRemoved, bRemoved, "d must be torn down before its dependency b")
	s.Less(dRemoved, cRemoved, "d must be torn down before its dependency c")
	s.Less(bRemoved, aRemoved, "b must be torn down before a, the root")
	s.Less(cRemoved, aRemoved, "c must be torn down before a, the root")
}

// TestExitCodeIsNonZero is the regression guard for the bug where
// cmd/kevin/main.go forced exit code 0 on any interrupt regardless of the
// actual error - a failed step must still produce a non-zero exit.
func (s *DAGSuite) TestExitCodeIsNonZero() {
	s.Equal(1, s.exitCode)
}

// TestStepOutputReachesDependent covers a step's output reaching its
// dependent. A step's own log lines never reach the terminal (see onEvent's
// comment in internal/engine/engine.go), only the console and
// .kevin/logs.ndjson, so this reads the ndjson file: a's step-level output
// (outputs: greeting: "hi") reaches b through req.Deps.
func (s *DAGSuite) TestStepOutputReachesDependent() {
	sawA := strings.Index(s.logs, "saw a:")
	s.Require().NotEqual(-1, sawA, "b or c must log the dependency output it saw from a")
	line := s.logs[sawA : sawA+200]
	s.Contains(line, "hi", "a's step-level output (outputs: greeting: \"hi\") must reach its dependent")
}

// cascadeCUE is a chain a -> b -> c of exec steps. b fails until the file
// named by its second format argument exists, which leaves c skipped. A
// dependent that never completed always joins a cascade, so once the file
// exists, rerunning a with --cascade moves b and c to ready.
const cascadeCUE = `project: "%s"

env: {
	a: {
		uses: "builtin:exec"
		with: up: command: ["true"]
	}
	b: {
		uses:  "builtin:exec"
		needs: ["a"]
		with: up: command: ["test", "-f", "%s"]
	}
	c: {
		uses:  "builtin:exec"
		needs: ["b"]
		with: up: command: ["true"]
	}
}
`

// TestRerunCascade reruns a step of a live run whose dependents b and c never
// completed. Without --cascade only the target is reported, with it the
// dependents are reported too.
func (s *DAGSuite) TestRerunCascade() {
	dir := s.T().TempDir()
	marker := filepath.Join(dir, "b-may-pass")
	s.writeCUE(dir, proxyBlock(s.T())+fmt.Sprintf(cascadeCUE, s.name("kevin-e2e-cascade"), marker))

	p := s.startKevin(dir, "-C", dir, "run")
	s.T().Cleanup(func() {
		_ = p.interrupt()
		s.waitExit(p, defaultTimeout)
	})
	s.waitFor(p, stepLine("b", "failed:"), defaultTimeout)
	s.Require().NoError(os.WriteFile(marker, nil, 0o600))

	plain, code := s.runToCompletion(dir, "-C", dir, "rerun", "a")
	s.Equal(0, code, "output:\n%s", plain)
	lines := strings.Split(strings.TrimSpace(plain), "\n")
	s.Contains(lines, "env.a ready", "output:\n%s", plain)
	s.NotContains(plain, "env.b ready", "only the target is reported without --cascade")
	s.NotContains(plain, "env.c ready", "only the target is reported without --cascade")

	cascaded, code := s.runToCompletion(dir, "-C", dir, "rerun", "a", "--cascade")
	s.Equal(0, code, "output:\n%s", cascaded)
	lines = strings.Split(strings.TrimSpace(cascaded), "\n")
	s.Contains(lines, "env.a ready", "output:\n%s", cascaded)
	s.Contains(lines, "env.b ready", "output:\n%s", cascaded)
	s.Contains(lines, "env.c ready", "output:\n%s", cascaded)
}

// groupsCUE mirrors examples/groups/kevin.cue.
const groupsCUE = `project: "%s"

plugins: echo: cmd: %s

env: {
	net: {
		uses: "echo:echo"
		with: {
			message: "network ready"
			outputs: addr: "10.0.0.1"
		}
	}
	db: {
		needs: ["net"]
		steps: {
			primary: {
				uses: "echo:echo"
				with: {
					message: "primary got ${needs.net.out.addr}"
					outputs: addr: "10.0.0.2"
				}
			}
			replica: {
				uses:  "echo:echo"
				needs: ["primary"]
				with: message: "replica got ${needs.primary.out.addr}"
			}
		}
		outputs: addr: "${needs.primary.out.addr}"
	}
	web: {
		uses:  "echo:echo"
		needs: ["db"]
		with: message: "web got ${needs.db.out.addr}"
	}
	hold: {
		uses:  "builtin:wait"
		needs: ["web"]
		with: duration: "1h"
	}
}
`

// GroupsSuite covers a user running step groups: their start order,
// computed outputs, and teardown order.
//
// Tier: e2e.
type GroupsSuite struct {
	e2eSuite
}

func TestGroupsSuite(t *testing.T) {
	suite.Run(t, new(GroupsSuite))
}

// TestGroupLifecycleOrderAndValues runs the group environment until hold is up,
// then interrupts it.
func (s *GroupsSuite) TestGroupLifecycleOrderAndValues() {
	dir := s.T().TempDir()
	s.writeCUE(dir, proxyBlock(s.T())+fmt.Sprintf(groupsCUE, s.name("kevin-e2e-groups"), strconv.Quote(s.echoPluginBin())))

	p := s.startKevin(dir, "-C", dir, "run")
	s.waitFor(p, stepLine("hold", "up"), defaultTimeout)
	s.Require().NoError(p.interrupt())
	s.Equal(0, s.waitExit(p, defaultTimeout), "output:\n%s", p.buf.String())
	out := p.buf.String()

	order := func(events ...string) {
		prev := -1
		for _, e := range events {
			i := strings.Index(out, e)
			s.Require().NotEqual(-1, i, "missing %q in output:\n%s", e, out)
			s.Greater(i, prev, "%q out of order", e)
			prev = i
		}
	}
	order(stepLine("net", "ready"), stepLine("db.primary", "up"), stepLine("db.primary", "ready"),
		stepLine("db.replica", "up"), stepLine("db.replica", "ready"), stepLine("db", "ready"),
		stepLine("web", "up"))
	order(stepLine("web", "removed"), stepLine("db.replica", "removed"),
		stepLine("db.primary", "removed"), stepLine("net", "removed"))
	s.NotContains(out, stepLine("db", "removed"), "a group has nothing of its own to tear down")
	logs := s.readLogs(dir)
	s.Contains(logs, "primary got 10.0.0.1", "a member must see its group's implicit needs")
	s.Contains(logs, "replica got 10.0.0.2", "a member must resolve a sibling's bare name to its outputs")
	s.Contains(logs, "web got 10.0.0.2", "web must read the group's computed addr output")
}
