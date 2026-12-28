// Package exec runs a command line once on the host as a step's Up, and
// optionally a second command on Down for cleanup.
package exec

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/kevin-env/kevin/internal/command"
	"github.com/kevin-env/kevin/plugin"
)

//go:embed schema.cue
var schema []byte

// outStdout is the output key that holds a step's captured stdout.
const outStdout = "stdout"

// config is the decoded with block of one step.
type config struct {
	Up     execConfig  `json:"up"`
	Check  *execConfig `json:"check"`
	Down   *execConfig `json:"down"`
	Proxy  bool        `json:"proxy"`
	Egress []string    `json:"egress"`
}

// execConfig is one #Exec block: up or down.
type execConfig struct {
	Command []string          `json:"command"`
	Cwd     string            `json:"cwd"`
	Env     map[string]string `json:"env"`
}

// Step is the exec step.
type Step struct {
	// runner runs the command of a step. Nil runs real processes with
	// [command.Default].
	runner command.Runner
}

// New returns the exec step.
func New() plugin.Step { return plugin.Typed(schema, Step{}) } //nolint:ireturn // the step is the SDK contract

// Step must keep satisfying plugin.TypedStep.
var _ plugin.TypedStep[config] = Step{}

// Kind reports that an exec step performs an action.
func (Step) Kind() plugin.StepKind { return plugin.StepKindAction }

// Step must keep satisfying plugin.TypedDowner.
var _ plugin.TypedDowner[config] = Step{}

// Step must keep satisfying plugin.TypedPreparer.
var _ plugin.TypedPreparer[config] = Step{}

// Prepare reports the hosts that the with block's egress lets the command reach.
func (Step) Prepare(_ context.Context, cfg config, _ *plugin.UpRequest) (*plugin.PrepareResult, error) {
	return &plugin.PrepareResult{EgressAllow: cfg.Egress}, nil
}

// Up runs the configured command. Its stdout, trimmed, becomes the
// step's "stdout" output, and is also persisted under the workspace so a
// later, possibly cross-scope Export call can read it back.
func (s Step) Up(ctx context.Context, cfg config, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	return s.runUp(ctx, cfg, req, out)
}

// Step must keep satisfying plugin.TypedEnsurer.
var _ plugin.TypedEnsurer[config] = Step{}

// Ensure runs the check. Exit 0 means the effect exists, and Ensure reports
// the stdout that up captured, without running up again. Exit 1 means it is
// absent, and Ensure runs up. Any other result is an error, and Ensure runs
// nothing: a command whose state is unknown is not safe to replay.
func (s Step) Ensure(ctx context.Context, cfg config, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	if cfg.Check == nil {
		return nil, plugin.Wrap(fmt.Errorf("exec: step %q: %w", req.Step, ErrNoCheck),
			"step %q is persistent, so it needs a check command that exits 0 when its effect exists and 1 when it does not", req.Step)
	}

	code, err := s.runCheck(ctx, *cfg.Check, cfg.Proxy, req.Env, out)
	if err != nil {
		return nil, err
	}
	switch code {
	case 0:
		stdout, readErr := readStdout(req.Env, req.Step)
		if readErr != nil {
			return nil, plugin.Wrap(fmt.Errorf("exec: step %q: %w: %w", req.Step, ErrNoCapture, readErr),
				"the check for step %q passed, but kevin has no captured output for it - run `kevin teardown`, then run again", req.Step)
		}
		out.Log("stdout", "check passed, reusing the captured output")
		return &plugin.Result{Outputs: plugin.StringMap(map[string]string{outStdout: stdout})}, nil
	case 1:
		return s.runUp(ctx, cfg, req, out)
	default:
		return nil, plugin.Wrap(fmt.Errorf("exec: step %q: check exited %d: %w", req.Step, code, ErrCheckFailed),
			"the check for step %q exited %d, not 0 (exists) or 1 (absent), so kevin does not run up", req.Step, code)
	}
}

// runUp runs the up command and persists what it printed. It removes the
// output of an earlier attempt first, so a failed attempt leaves none behind
// to be mistaken for a current one.
func (s Step) runUp(ctx context.Context, cfg config, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	path := stdoutFile(req.Env, req.Step)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("exec: remove %s: %w", path, err)
	}
	stdout, err := s.runExec(ctx, cfg.Up, cfg.Proxy, req.Env, out)
	if err != nil {
		return nil, err
	}
	if err = persistStdout(req.Env, req.Step, stdout); err != nil {
		return nil, err
	}

	return &plugin.Result{
		Outputs: plugin.StringMap(map[string]string{outStdout: stdout}),
	}, nil
}

// runCheck runs the check command and returns its exit code. An error means
// the command did not run to an exit, such as a missing program.
func (s Step) runCheck(ctx context.Context, check execConfig, proxy bool, env plugin.Env, out plugin.Emitter) (int, error) {
	_, err := s.runExec(ctx, check, proxy, env, out)
	if err == nil {
		return 0, nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode(), nil
	}
	return 0, plugin.Wrap(fmt.Errorf("exec: check: %w: %w", ErrCheckFailed, err), "the check command did not run: %v", err)
}

// Down removes the stdout Up persisted, then runs the configured cleanup
// command. The command itself does nothing when the with block sets no
// down.
func (s Step) Down(ctx context.Context, cfg config, req *plugin.DownRequest, out plugin.Emitter) error {
	path := stdoutFile(req.Env, req.Step)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("exec: remove %s: %w", path, err)
	}

	if cfg.Down == nil {
		return nil
	}
	_, err := s.runExec(ctx, *cfg.Down, cfg.Proxy, req.Env, out)
	return err
}

// Step must keep satisfying plugin.TypedExporter.
var _ plugin.TypedExporter[config] = Step{}

// Export reports the stdout Up persisted for this step. It never runs the
// command again - Export must only report what Up already produced - and
// fails when Up hasn't run yet.
func (Step) Export(_ context.Context, _ config, req *plugin.ExportRequest) (*plugin.ExportResult, error) {
	stdout, err := readStdout(req.Env, req.Step)
	if err != nil {
		return nil, fmt.Errorf("exec: %q has no captured stdout yet, run `kevin run` or `kevin setup` first: %w", req.Step, err)
	}
	return &plugin.ExportResult{Out: plugin.StringMap(map[string]string{outStdout: stdout})}, nil
}

// readStdout reads the stdout that up persisted for a step.
func readStdout(env plugin.Env, step string) (string, error) {
	data, err := os.ReadFile(stdoutFile(env, step))
	if err != nil {
		return "", fmt.Errorf("exec: read the captured stdout of %q: %w", step, err)
	}
	return string(data), nil
}

// stdoutFile is the workspace file Up persists a step's captured stdout to.
// Setup and env steps with the same name keep separate files.
func stdoutFile(env plugin.Env, step string) string {
	return filepath.Join(env.Workspace, "exec-stdout", env.Scope.String(), step)
}

// persistStdout writes stdout to stdoutFile, creating its directory first.
func persistStdout(env plugin.Env, step, stdout string) error {
	path := stdoutFile(env, step)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("exec: create the stdout directory for %q: %w", step, err)
	}
	if err := os.WriteFile(path, []byte(stdout), 0o600); err != nil {
		return fmt.Errorf("exec: persist stdout for %q: %w", step, err)
	}
	return nil
}

// runExec runs one #Exec block and returns its trimmed stdout.
func (s Step) runExec(ctx context.Context, execCfg execConfig, proxy bool, env plugin.Env, out plugin.Emitter) (string, error) {
	label := strings.Join(execCfg.Command, " ")
	out.Log("stdout", "running "+label)

	//nolint:gosec // every argument comes from the environment definition
	cmd := exec.CommandContext(ctx, execCfg.Command[0], execCfg.Command[1:]...)
	cmd.Dir = workDir(execCfg.Cwd, env.ProjectDir)
	cmd.Env = buildEnv(execCfg, proxy, env)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := s.run(ctx, cmd); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return "", plugin.Wrap(fmt.Errorf("exec: %s: %w", label, err),
				"%q failed - check the step's logs", label)
		}
		return "", plugin.Wrap(fmt.Errorf("exec: %s: %s: %w", label, msg, err),
			"%q failed: %s", label, msg)
	}

	out.Log("stdout", label+" done")
	return strings.TrimSpace(stdout.String()), nil
}

// workDir resolves cwd against projectDir when cwd is relative. An empty
// cwd runs the command in the project directory.
func workDir(cwd, projectDir string) string {
	if cwd == "" {
		return projectDir
	}
	if filepath.IsAbs(cwd) {
		return cwd
	}
	return filepath.Join(projectDir, cwd)
}

// buildEnv merges the host environment, the command's own env, and, when
// proxy is set, the proxy variables and CA trust. Step variables take
// precedence over proxy variables.
func buildEnv(execCfg execConfig, proxy bool, env plugin.Env) []string {
	merged := make(map[string]string, len(execCfg.Env))
	maps.Copy(merged, execCfg.Env)
	if proxy {
		addProxyDefaults(merged, env)
	}

	result := os.Environ()
	for k, v := range merged {
		result = append(result, k+"="+v)
	}
	return result
}

// addProxyDefaults sets the proxy env vars and CA trust in merged, unless
// the with block already set them itself.
func addProxyDefaults(merged map[string]string, env plugin.Env) {
	// env.HTTPProxyAddr, not env.ProxyEnv: ProxyEnv is the docker-network
	// gateway address a container reaches the proxy through, but this
	// command runs directly on the host.
	if env.HTTPProxyAddr != "" {
		proxyURL := "http://" + env.HTTPProxyAddr
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			setDefault(merged, k, proxyURL)
		}
	}
	if env.CAPath != "" {
		setDefault(merged, "SSL_CERT_FILE", env.CAPath)
	}
}

// setDefault sets m[key] to value unless key is already present.
func setDefault(m map[string]string, key, value string) {
	if _, ok := m[key]; !ok {
		m[key] = value
	}
}

// run runs cmd with the runner of s, or with command.Default when s has
// none.
func (s Step) run(ctx context.Context, cmd *exec.Cmd) error {
	if s.runner == nil {
		return command.Run(ctx, cmd)
	}
	return s.runner.Run(ctx, cmd)
}
