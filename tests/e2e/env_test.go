//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
)

// oneStepCUE is a minimal single-step echo DAG - no Docker resource, so the
// named-environment and CEL tests stay fast and need no container.
const oneStepCUE = `project: "%s"

plugins: echo: cmd: %s

env: a: {
	uses:  "echo:echo"
	label: "A"
	with: message: %s
}
`

// EnvSuite covers running named environments, supplying variables, inspecting
// a run, and passing cross-step values (CEL expressions).
//
// Tier: e2e.
type EnvSuite struct {
	e2eSuite
}

func TestEnvSuite(t *testing.T) {
	suite.Run(t, new(EnvSuite))
}

// writeOneStep renders oneStepCUE with a literal (already-quoted) message
// expression and writes it to dir/kevin.cue.
func (s *EnvSuite) writeOneStep(dir, project, message string) {
	src := fmt.Sprintf(oneStepCUE, project, strconv.Quote(s.echoPluginBin()), strconv.Quote(message))
	s.writeCUE(dir, proxyBlock(s.T())+src)
}

// TestNamedEnvironmentState covers --env: the named file is picked up over
// the unnamed one, and state lands under .kevin/<name>/.
func (s *EnvSuite) TestNamedEnvironmentState() {
	dir := s.T().TempDir()
	src := fmt.Sprintf(oneStepCUE, s.name("kevin-e2e-named-state"), strconv.Quote(s.echoPluginBin()), strconv.Quote("hi"))
	s.writeCUEFile(dir, "staging.kevin.cue", proxyBlock(s.T())+src)

	out, code := s.runUntil(dir, stepLine("a", "ready"), "-C", dir, "--env", "staging", "run")
	s.Equal(0, code, "output:\n%s", out)

	_, err := os.Stat(filepath.Join(dir, ".kevin", "staging", "logs.ndjson"))
	s.Require().NoError(err, "state must land under .kevin/staging/")
}

// TestTwoNamedEnvironmentsRunSimultaneously covers running the default and a
// named environment from the same directory at once, without colliding.
func (s *EnvSuite) TestTwoNamedEnvironmentsRunSimultaneously() {
	dir := s.T().TempDir()
	s.writeOneStep(dir, s.name("kevin-e2e-simul-default"), "default env")
	src := fmt.Sprintf(oneStepCUE, s.name("kevin-e2e-simul-staging"), strconv.Quote(s.echoPluginBin()), strconv.Quote("staging env"))
	s.writeCUEFile(dir, "staging.kevin.cue", proxyBlock(s.T())+src)
	require := s.Require()

	p1 := s.startKevin(dir, "-C", dir, "run")
	p2 := s.startKevin(dir, "-C", dir, "--env", "staging", "run")
	// Both start against an empty user-state directory and generate its root
	// CA at once, which is not atomic in internal/pki/ca/ca.go. A failure here
	// that mentions the CA is that known product bug, not a harness defect.
	s.T().Cleanup(func() {
		if s.T().Failed() {
			s.T().Logf("KNOWN PRODUCT BUG if either output names the CA root (internal/pki/ca root generation race):\ndefault:\n%s\nstaging:\n%s", p1.buf.String(), p2.buf.String())
		}
	})

	s.waitFor(p1, stepLine("a", "ready"), defaultTimeout)
	s.waitFor(p2, stepLine("a", "ready"), defaultTimeout)

	require.NoError(p1.interrupt())
	require.NoError(p2.interrupt())
	s.Equal(0, s.waitExit(p1, defaultTimeout), "output:\n%s", p1.buf.String())
	s.Equal(0, s.waitExit(p2, defaultTimeout), "output:\n%s", p2.buf.String())

	_, err := os.Stat(filepath.Join(dir, ".kevin", "logs.ndjson"))
	s.Require().NoError(err)
	_, err = os.Stat(filepath.Join(dir, ".kevin", "staging", "logs.ndjson"))
	s.Require().NoError(err)
}

// TestVariablesAndRunInspection supplies variables from each supported source
// and inspects the running and stopped environment through the CLI.
func (s *EnvSuite) TestVariablesAndRunInspection() {
	dir := s.T().TempDir()
	src := fmt.Sprintf(`project: %q
plugins: echo: cmd: %s
variables: {
  from_default: default: "default-value"
  from_file: default: "default-value"
  from_env: default: "default-value"
  from_flag: default: "default-value"
}
env: a: {uses: "echo:echo", with: message: "${vars.from_default} ${vars.from_file} ${vars.from_env} ${vars.from_flag}"}
`, s.name("kevin-e2e-variables"), strconv.Quote(s.echoPluginBin()))
	s.writeCUE(dir, proxyBlock(s.T())+src)
	varFile := filepath.Join(dir, "values.env")
	s.Require().NoError(os.WriteFile(varFile, []byte("from_file=file-value\nfrom_env=file-value\nfrom_flag=file-value\n"), 0o600))

	p := s.startKevinWithEnv(dir, []string{"KEVIN_VAR_FROM_ENV=env-value", "KEVIN_VAR_FROM_FLAG=env-value"},
		"-C", dir, "run", "--var-file", varFile, "--var", "from_flag=flag-value")
	s.waitFor(p, stepLine("a", "ready"), defaultTimeout)
	out, code := s.runToCompletion(dir, "-C", dir, "status")
	s.Require().Equal(0, code, "output:\n%s", out)
	s.Regexp(`(?m)^a\s+ready\b`, out)

	out, code = s.runToCompletion(dir, "-C", dir, "logs", "a")
	s.Require().Equal(0, code, "output:\n%s", out)
	s.Contains(out, "default-value file-value env-value flag-value")
	s.Require().NoError(p.interrupt())
	s.Require().Equal(0, s.waitExit(p, defaultTimeout), "output:\n%s", p.buf.String())
	out, code = s.runToCompletion(dir, "-C", dir, "logs")
	s.Require().Equal(0, code, "output:\n%s", out)
	s.Contains(out, "default-value file-value env-value flag-value")
	out, code = s.runToCompletion(dir, "-C", dir, "status")
	s.Equal(0, code, "output:\n%s", out)
	s.Contains(out, "not running")
}

// TestUnsetEnvVarFailsNonZero is the regression guard for the bug where a
// step whose CEL/env-var render failed was silently marked skipped instead
// of failed, with no error anywhere: an unset env.FOO reference must fail
// the step clearly and exit non-zero, not silently skip it.
func (s *EnvSuite) TestUnsetEnvVarFailsNonZero() {
	project := s.name("kevin-e2e-cel-unset")
	dir := s.T().TempDir()
	s.writeOneStep(dir, project, "value is ${env.KEVIN_E2E_UNSET_VAR}")

	p := s.startKevin(dir, "-C", dir, "run")
	s.waitFor(p, stepLine("a", "failed:"), defaultTimeout)

	// a failed step still blocks for the interrupt rather than tearing
	// itself down automatically - the same behavior DAGSuite proves for a
	// plugin-level failure.
	s.assertServing(p, 500*time.Millisecond)

	s.Require().NoError(p.interrupt())
	code := s.waitExit(p, defaultTimeout)
	out := p.buf.String()
	s.NotEqual(0, code, "an unset env var must fail the run with a non-zero exit, not silently succeed, output:\n%s", out)
	s.Contains(out, stepLine("a", "failed:"))
}

// TestSetEnvVarSplicesCorrectly covers the success path: a set env.FOO
// splices its value into the with block.
func (s *EnvSuite) TestSetEnvVarSplicesCorrectly() {
	project := s.name("kevin-e2e-cel-set")
	dir := s.T().TempDir()
	s.writeOneStep(dir, project, "value is ${env.KEVIN_E2E_SET_VAR}")

	p := s.startKevinWithEnv(dir, []string{"KEVIN_E2E_SET_VAR=spliced-value"}, "-C", dir, "run")
	s.waitFor(p, stepLine("a", "ready"), defaultTimeout)
	s.Require().NoError(p.interrupt())
	s.Equal(0, s.waitExit(p, defaultTimeout), "output:\n%s", p.buf.String())

	logs, err := os.ReadFile(filepath.Join(dir, ".kevin", "logs.ndjson"))
	s.Require().NoError(err)
	s.Contains(string(logs), "value is spliced-value")
}

// TestDoRendersEnvAndProjectTemplates is the regression guard for kevin do
// sending a needed step's with block to Export unrendered: ${env.VAR} and
// ${project.root_cert} must splice real values, not the literal templates,
// into what do exports and reads back into run via ${needs...}. Only do's
// own render path is under test, which the engine's tests never reach.
func (s *EnvSuite) TestDoRendersEnvAndProjectTemplates() {
	dir := s.T().TempDir()
	src := fmt.Sprintf(`project: %q

plugins: echo: cmd: %s

env: a: {uses: "echo:echo", with: export: {registry: "${env.KEVIN_E2E_DO_ENV_VAR}", cert: "${project.root_cert}"}}
commands: check: {needs: ["a"], run: ["sh", "-c", "echo registry=${needs.a.out.registry} cert=${needs.a.out.cert}"]}
`, s.name("kevin-e2e-do-render"), strconv.Quote(s.echoPluginBin()))
	s.writeCUE(dir, proxyBlock(s.T())+src)

	out, code := s.runToCompletionWithEnv(dir, []string{"KEVIN_E2E_DO_ENV_VAR=do-value"}, "-C", dir, "do", "check")
	s.Equal(0, code, "output:\n%s", out)
	s.Contains(out, "registry=do-value")
	s.Contains(out, "root.crt", "must render to the real CA path, not the literal template")
	s.NotContains(out, "${")
}

// TestDoRendersSetupCrossScopeTemplate covers ${setup.<name>.out.<key>}
// through kevin do, with no "kevin setup" ever having run first - Export
// is side-effect-free and needs no prior Up.
func (s *EnvSuite) TestDoRendersSetupCrossScopeTemplate() {
	dir := s.T().TempDir()
	src := fmt.Sprintf(`project: %q

plugins: echo: cmd: %s

setup: base: {uses: "echo:echo", with: export: greeting: "from-setup"}
env: a: {
	uses:  "echo:echo"
	needs: ["setup.base"]
	with:  export: msg: "${setup.base.out.greeting}"
}
commands: check: {needs: ["a"], run: ["sh", "-c", "echo msg=${needs.a.out.msg}"]}
`, s.name("kevin-e2e-do-setup"), strconv.Quote(s.echoPluginBin()))
	s.writeCUE(dir, proxyBlock(s.T())+src)

	out, code := s.runToCompletion(dir, "-C", dir, "do", "check")
	s.Equal(0, code, "output:\n%s", out)
	s.Contains(out, "msg=from-setup")
}

// TestCrossScopeNeedsSurvivesSeparateProcesses covers the setup/env
// cross-scope case: "kevin setup" runs and exits in
// its own process - its plugin process is gone by the time a wholly
// separate "kevin run" process starts - and that later process still
// resolves needs: ["setup.<name>"] correctly, via a fresh Export call, not
// anything cached or persisted from the first process.
func (s *EnvSuite) TestCrossScopeNeedsSurvivesSeparateProcesses() {
	project := s.name("kevin-e2e-cross-scope-needs")
	dir := s.T().TempDir()

	src := fmt.Sprintf(`project: %s

plugins: echo: cmd: %s

setup: cluster: {
	uses: "echo:echo"
	with: {
		export:           {greeting: "from-setup", password: "hunter2"}
		export_sensitive: ["password"]
	}
}
env: app: {
	uses:  "echo:echo"
	needs: ["setup.cluster"]
	with:  message: "${setup.cluster.out.greeting}"
}
`, strconv.Quote(project), strconv.Quote(s.echoPluginBin()))
	s.writeCUE(dir, proxyBlock(s.T())+src)

	out, code := s.runToCompletion(dir, "-C", dir, "setup")
	s.Equal(0, code, "kevin setup output:\n%s", out)
	s.Contains(out, stepLine("cluster", "ready"))

	out, code = s.runUntil(dir, stepLine("app", "ready"), "-C", dir, "run")
	s.Equal(0, code, "kevin run output:\n%s", out)

	logs, err := os.ReadFile(filepath.Join(dir, ".kevin", "logs.ndjson"))
	s.Require().NoError(err)
	logStr := string(logs)
	s.Contains(logStr, "from-setup", "the CEL-rendered with block must carry the setup step's exported value")
	s.Contains(logStr, "password:[REDACTED]", "export_sensitive must keep its Sensitive flag crossing both scopes and processes")
	s.NotContains(logStr, "hunter2", "a Sensitive value must never appear in its raw form in the log")
}
