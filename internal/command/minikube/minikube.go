// Package minikube drives the minikube command line, on the host.
package minikube

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kevin-env/kevin/internal/command"
	"github.com/kevin-env/kevin/internal/uerr"
)

// Binary is the command that this package runs.
const Binary = "minikube"

// Client runs minikube through a [command.Runner]. It is safe for concurrent
// use when its runner is.
type Client struct {
	runner command.Runner
}

// New returns a Client that runs minikube with runner.
func New(runner command.Runner) *Client {
	return &Client{runner: runner}
}

// Available reports whether the minikube command runs.
func (c *Client) Available(ctx context.Context) error {
	if _, err := exec.LookPath(Binary); err != nil {
		return fmt.Errorf("minikube: %w: %w", ErrUnavailable, err)
	}
	if _, err := c.runBuffered(ctx, nil, "version", "--short"); err != nil {
		return fmt.Errorf("minikube: %w: %w", ErrUnavailable, err)
	}
	return nil
}

// StartSpec describes one minikube start call.
type StartSpec struct {
	Name string

	// Driver is the minikube driver, "docker" or "podman".
	Driver string

	// Network names an existing network that every node joins. Empty leaves
	// minikube to pick one.
	Network string

	// Nodes is the node count, control plane included.
	Nodes int

	Wait time.Duration

	// KubernetesVersion is such as "v1.33.1". Empty uses the default of the
	// installed minikube.
	KubernetesVersion string

	// BaseImage is the node image. Empty uses the default of the installed
	// minikube.
	BaseImage string

	// Memory limits the memory of every node, such as "2g". Empty leaves
	// minikube to choose.
	Memory string

	// CPUs limits the CPUs of every node. Zero leaves minikube to choose.
	CPUs int

	// Mount is one "host:container" bind mount, with an optional ":ro"
	// suffix, made on every node.
	Mount string

	// Home is the MINIKUBE_HOME of the call.
	Home string

	// Kubeconfig is the file that minikube writes the cluster's credentials
	// to. Empty leaves minikube to use the user's own.
	Kubeconfig string

	// Rootless tells minikube that the engine runs without root privileges.
	// minikube's podman driver otherwise runs podman through sudo.
	Rootless bool
}

// Start runs minikube start against spec, streaming its output to stdout and
// stderr as it runs.
func (c *Client) Start(ctx context.Context, spec StartSpec, stdout, stderr io.Writer) error {
	env := Env(spec.Home, spec.Kubeconfig, spec.Rootless)
	if spec.Rootless {
		var err error
		if env, err = podmanNodeEnv(env, spec); err != nil {
			return fmt.Errorf("minikube: start: %w", err)
		}
	}
	if err := c.runStreamed(ctx, stdout, stderr, env, StartArgs(spec)...); err != nil {
		return fmt.Errorf("minikube: start: %w", err)
	}
	return nil
}

// StartArgs builds the argument list of the minikube start call for spec.
// Home and Kubeconfig are not arguments: they reach minikube through its
// environment.
func StartArgs(spec StartSpec) []string {
	args := []string{
		"start", "-p", spec.Name,
		"--driver=" + spec.Driver,
		"--container-runtime=containerd",
		"--nodes=" + strconv.Itoa(spec.Nodes),
		"--wait=all",
		"--embed-certs",
		"--interactive=false",
	}
	if spec.Wait > 0 {
		args = append(args, "--wait-timeout="+spec.Wait.String())
	}
	if spec.Network != "" {
		args = append(args, "--network", spec.Network)
	}
	if spec.KubernetesVersion != "" {
		args = append(args, "--kubernetes-version", spec.KubernetesVersion)
	}
	if spec.BaseImage != "" {
		args = append(args, "--base-image", spec.BaseImage)
	}
	if spec.Memory != "" {
		args = append(args, "--memory", spec.Memory)
	}
	if spec.CPUs > 0 {
		args = append(args, "--cpus", strconv.Itoa(spec.CPUs))
	}
	if spec.Mount != "" {
		args = append(args, "--mount", "--mount-string", spec.Mount)
	}
	return args
}

// DownloadArgs builds the minikube arguments that download the files that a
// start of spec needs on the host, and start nothing. It names the runtime,
// the version and the node image of the start, and nothing else.
func DownloadArgs(spec StartSpec) []string {
	args := []string{
		"start", "-p", spec.Name,
		"--driver=" + spec.Driver,
		"--container-runtime=containerd",
		"--download-only",
		"--interactive=false",
	}
	if spec.KubernetesVersion != "" {
		args = append(args, "--kubernetes-version", spec.KubernetesVersion)
	}
	if spec.BaseImage != "" {
		args = append(args, "--base-image", spec.BaseImage)
	}
	return args
}

// Download fetches on the host the files that a start of spec needs, through
// the proxy of the environment of the process, and creates no node. minikube
// downloads them on the host, and a start has no proxy, since minikube would
// push it into the nodes. The call leaves a profile behind that makes the
// next start of the same name a start of an existing cluster, whose node count
// minikube ignores, so spec must name a profile and a home of its own, which
// share only the cache.
func (c *Client) Download(ctx context.Context, spec StartSpec, stdout, stderr io.Writer) error {
	if err := c.runStreamed(ctx, stdout, stderr, hostEnv(spec.Home, spec.Rootless), DownloadArgs(spec)...); err != nil {
		return fmt.Errorf("minikube: download: %w", err)
	}
	return nil
}

// Delete runs minikube delete against profile name, streaming its output to
// stderr as it runs. A profile that does not exist is not an error. rootless
// must match the engine: against a rootless engine, minikube without it looks
// for the nodes through sudo, finds none, and leaves them in place.
func (c *Client) Delete(ctx context.Context, name, home string, rootless bool, stderr io.Writer) error {
	if err := c.runStreamed(ctx, io.Discard, stderr, Env(home, "", rootless), "delete", "-p", name); err != nil {
		return fmt.Errorf("minikube: delete: %w", err)
	}
	return nil
}

// ImageLoad runs minikube image load, loading the tar file at path into
// every node of profile name.
func (c *Client) ImageLoad(ctx context.Context, name, home, path string, rootless bool, stderr io.Writer) error {
	if err := c.runStreamed(ctx, io.Discard, stderr, Env(home, "", rootless), "image", "load", path, "-p", name); err != nil {
		return fmt.Errorf("minikube: image load: %w", err)
	}
	return nil
}

// proxyVariables are the variables that minikube reads from its own
// environment and pushes into the nodes, and that its host downloads would
// also use.
var proxyVariables = []string{
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
}

// containersConfName is the Podman override file in the home of a rootless
// start, and containersConf its content. A Podman service puts its own proxy
// variables in every container it creates, which stripping the environment of
// minikube cannot stop. The client of Podman reads this setting, and minikube
// has no flag for it.
const (
	containersConfName = "containers.conf"
	containersConf     = "[containers]\nhttp_proxy = false\n"
)

// podmanNodeEnv adds to env what a rootless start needs so that the node
// containers come up right: the Podman override file, and a podman command
// that gives every node its own MAC address, first in PATH. Only a start
// creates containers, so no other call needs either. It fails with
// [ErrContainersConfOverride] when the user's environment already sets an
// override, since Podman reads a single override file.
func podmanNodeEnv(env []string, spec StartSpec) ([]string, error) {
	if os.Getenv("CONTAINERS_CONF_OVERRIDE") != "" {
		return nil, uerr.Wrap(ErrContainersConfOverride, "unset CONTAINERS_CONF_OVERRIDE for this run")
	}
	if err := writeContainersConf(filepath.Join(spec.Home, containersConfName)); err != nil {
		return nil, err
	}
	shim := filepath.Join(spec.Home, "bin")
	if err := installPodmanShim(shim, nodeNames(spec.Name, spec.Nodes)); err != nil {
		return nil, err
	}
	return prependPath(append(env, "CONTAINERS_CONF_OVERRIDE="+filepath.Join(spec.Home, containersConfName)), shim), nil
}

// writeContainersConf writes the override file at path. It leaves a file with
// the content in place alone, so that a podman that reads it never sees it cut
// short.
func writeContainersConf(path string) error {
	if have, err := os.ReadFile(path); err == nil && string(have) == containersConf { //nolint:gosec // the path is under the home that kevin owns
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(containersConf), 0o600); err != nil {
		return fmt.Errorf("write the Podman override: %w", err)
	}
	return nil
}

// Env returns the environment of a minikube call: the process's own, without
// any proxy variable, plus the variables that keep minikube's state under
// home and its credentials in kubeconfig. An empty kubeconfig leaves
// KUBECONFIG as the process's own. A rootless engine adds MINIKUBE_ROOTLESS.
func Env(home, kubeconfig string, rootless bool) []string {
	return minikubeEnv(home, kubeconfig, rootless, false)
}

// hostEnv is [Env] for a call that keeps the proxy variables of the process,
// because it makes requests of its own on the host and starts no node.
func hostEnv(home string, rootless bool) []string {
	// A kubeconfig of its own keeps the call from the file of the user.
	return minikubeEnv(home, filepath.Join(home, "kubeconfig"), rootless, true)
}

// minikubeEnv builds [Env], and keeps the proxy variables when keepProxy is set.
func minikubeEnv(home, kubeconfig string, rootless, keepProxy bool) []string {
	drop := map[string]bool{
		"MINIKUBE_HOME":                   true,
		"MINIKUBE_IN_STYLE":               true,
		"MINIKUBE_WANTUPDATENOTIFICATION": true,
	}
	if !keepProxy {
		for _, key := range proxyVariables {
			drop[key] = true
		}
	}
	if kubeconfig != "" {
		drop["KUBECONFIG"] = true
	}

	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !drop[key] {
			env = append(env, entry)
		}
	}
	env = append(env,
		"MINIKUBE_HOME="+home,
		"MINIKUBE_IN_STYLE=false",
		"MINIKUBE_WANTUPDATENOTIFICATION=false",
	)
	if kubeconfig != "" {
		env = append(env, "KUBECONFIG="+kubeconfig)
	}
	if rootless {
		env = append(env, "MINIKUBE_ROOTLESS=true")
	}
	return env
}

// runBuffered calls the minikube binary and returns its standard output, for
// a call whose result is data to parse rather than progress to show. A nil
// env leaves the child's environment as the process's own.
func (c *Client) runBuffered(ctx context.Context, env []string, args ...string) (string, error) {
	//nolint:gosec // every argument comes from the environment definition
	cmd := exec.CommandContext(ctx, Binary, args...)
	if env != nil {
		cmd.Env = env
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := c.runner.Run(ctx, cmd); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return "", notInstalled(fmt.Errorf("minikube %s: %w", strings.Join(args, " "), err))
		}
		return "", notInstalled(fmt.Errorf("minikube %s: %s: %w", strings.Join(args, " "), msg, err))
	}
	return stdout.String(), nil
}

// notInstalled attaches a human-facing message to err when it reports a
// missing minikube binary, so the raw exec.ErrNotFound chain doesn't reach
// the user unexplained. It returns err unchanged for any other failure.
func notInstalled(err error) error {
	if !errors.Is(err, exec.ErrNotFound) {
		return err
	}
	return uerr.Wrap(err, "minikube isn't installed, or isn't on PATH - install it: https://minikube.sigs.k8s.io/docs/start/")
}

// runStreamed calls the minikube binary with stdout and stderr wired
// straight through to the caller's writers, for a call long enough that the
// caller needs to see progress as it happens rather than only once it exits.
func (c *Client) runStreamed(ctx context.Context, stdout, stderr io.Writer, env []string, args ...string) error {
	//nolint:gosec // every argument comes from the environment definition
	cmd := exec.CommandContext(ctx, Binary, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = env

	if err := c.runner.Run(ctx, cmd); err != nil {
		return notInstalled(fmt.Errorf("minikube %s: %w", strings.Join(args, " "), err))
	}
	return nil
}
