package kubernetes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/kevin-env/kevin/internal/command"
	minikubecmd "github.com/kevin-env/kevin/internal/command/minikube"
	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/plugin"
)

// clusterRouteMetric is the route metric of the network that the nodes join.
// The relay joins that network after the project network, and a lower metric
// on the cluster network would give it a second default route that wins, so
// that the relay would reach kevin by the cluster network. Podman gives a
// network the same metric unless told otherwise.
const clusterRouteMetric = 500

// minikubeNodeLabel marks every container that minikube creates.
const minikubeNodeLabel = "created_by.minikube.sigs.k8s.io"

// minikubeKubectlScript runs the kubectl that minikube installs in a node,
// whose path holds the Kubernetes version. It clears the proxy variables,
// which a container engine can set in every container.
const minikubeKubectlScript = `unset HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy; ` +
	`exec /var/lib/minikube/binaries/*/kubectl --kubeconfig ` + adminKubeconfig + ` "$@"`

// minikubeCLI is the part of the minikube command line that minikubeDriver
// calls.
type minikubeCLI interface {
	Start(ctx context.Context, spec minikubecmd.StartSpec, stdout, stderr io.Writer) error
	Delete(ctx context.Context, name, home string, rootless bool, stderr io.Writer) error
	ImageLoad(ctx context.Context, name, home, path string, rootless bool, stderr io.Writer) error
	Download(ctx context.Context, spec minikubecmd.StartSpec, stdout, stderr io.Writer) error
}

// minikubeDriver creates the cluster with the minikube command. minikube
// runs each node as a container, so a command in a node goes through the
// container runtime.
type minikubeDriver struct {
	cfg        config
	env        plugin.Env
	name       string
	kubeconfig string
	rt         driverRuntime
	cli        minikubeCLI

	// cacheDir looks up the cache that every cluster shares, held as a value
	// so that a test can point it at a temporary directory.
	cacheDir func() (string, error)
}

var _ driver = (*minikubeDriver)(nil)

// newMinikubeDriver returns the minikube driver for one cluster. It returns
// [ErrMinikubeWorkerSettings] when a worker carries node settings, and
// [ErrMinikubeMounts] when mounts has more than one entry. rt may be nil,
// and then Delete leaves the network of the cluster in place.
func newMinikubeDriver(cfg config, env plugin.Env, name, kubeconfig string, rt driverRuntime) (*minikubeDriver, error) {
	for worker, settings := range cfg.Workers {
		if len(settings) > 0 {
			return nil, fmt.Errorf("worker %q: %w", worker, ErrMinikubeWorkerSettings)
		}
	}
	if len(cfg.Mounts) > 1 {
		return nil, fmt.Errorf("%d entries: %w", len(cfg.Mounts), ErrMinikubeMounts)
	}
	return &minikubeDriver{
		cfg: cfg, env: env, name: name, kubeconfig: kubeconfig, rt: rt,
		cli:      minikubecmd.New(command.Default),
		cacheDir: minikubeCacheDir,
	}, nil
}

// minikubeCacheDir is the cache of the user's own minikube.
func minikubeCacheDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find the home directory: %w", err)
	}
	return filepath.Join(home, ".minikube", "cache"), nil
}

// home is the MINIKUBE_HOME of the cluster. minikube appends ".minikube" to
// any other name.
func (d *minikubeDriver) home() string {
	return filepath.Join(d.env.Workspace, "minikube", d.name, ".minikube")
}

// engineDriver is the minikube driver that matches the project's engine.
func (d *minikubeDriver) engineDriver() string { return d.env.Engine.String() }

// network is the name of the network that the nodes of the cluster join.
// Podman takes no network by flag and joins the one that is named after the
// profile. The docker prefix keeps Delete from removing a network of another
// name.
func (d *minikubeDriver) network() string {
	if d.env.Engine == plugin.EnginePodman {
		return d.name
	}
	return "kevin-minikube-" + d.name
}

// rootless reports whether minikube must run against a rootless Podman. The
// docker driver has no rootless mode in minikube.
func (d *minikubeDriver) rootless(ctx context.Context) (bool, error) {
	if d.env.Engine != plugin.EnginePodman || d.rt == nil {
		return false, nil
	}
	return rootlessEngine(ctx, d.rt)
}

// NodeCount is the number of nodes that the cluster has: the control plane and
// every worker.
func (d *minikubeDriver) NodeCount() int { return 1 + len(d.cfg.Workers) }

// Preflight refuses workers on a rootless Podman, where the nodes of a cluster
// share a MAC address and a worker cannot join.
func (d *minikubeDriver) Preflight(spec createSpec) error {
	if d.env.Engine == plugin.EnginePodman && spec.Rootless && len(d.cfg.Workers) > 0 {
		return ErrRootlessWorkers
	}
	return nil
}

// workers lists the worker names in node creation order.
func (d *minikubeDriver) workers() []string { return slices.Sorted(maps.Keys(d.cfg.Workers)) }

// mountsCA reports whether Create installs the kevin root certificate in the
// nodes.
func (d *minikubeDriver) mountsCA() bool { return wantsTrustCA(d.cfg, d.env) }

// startSpec builds the minikube start arguments for the cluster.
func (d *minikubeDriver) startSpec(spec createSpec) minikubecmd.StartSpec {
	start := minikubecmd.StartSpec{
		Name:              d.name,
		Driver:            d.engineDriver(),
		Nodes:             d.NodeCount(),
		Wait:              spec.Wait,
		KubernetesVersion: d.cfg.Minikube.KubernetesVersion,
		BaseImage:         d.cfg.Minikube.BaseImage,
		Memory:            d.cfg.Minikube.Memory,
		CPUs:              d.cfg.Minikube.CPUs,
		Home:              d.home(),
		Kubeconfig:        d.kubeconfig,
		Rootless:          spec.Rootless && d.env.Engine == plugin.EnginePodman,
	}
	if d.env.Engine != plugin.EnginePodman {
		start.Network = d.network()
	}
	for _, m := range resolveMounts(d.cfg.Mounts, d.env.ProjectDir) {
		start.Mount = m.Host + ":" + m.Container
		if m.ReadOnly {
			start.Mount += ":ro"
		}
	}
	return start
}

// Nodes lists the node containers of the cluster: the control plane, then
// the workers in order.
func (d *minikubeDriver) Nodes(ctx context.Context) ([]string, error) {
	if d.rt == nil {
		return nil, fmt.Errorf("kubernetes: minikube: list the nodes of %q: %w", d.name, ErrNoRuntime)
	}
	all, err := d.rt.ListByLabel(ctx, minikubeNodeLabel, "true")
	if err != nil {
		return nil, fmt.Errorf("kubernetes: minikube: list the nodes of %q: %w", d.name, err)
	}

	workerName := regexp.MustCompile("^" + regexp.QuoteMeta(d.name) + "-m[0-9]{2,}$")
	var controlPlane bool
	var workers []string
	for _, name := range all {
		switch {
		case name == d.name:
			controlPlane = true
		case workerName.MatchString(name):
			workers = append(workers, name)
		}
	}
	// Shorter names first, so that -m10 sorts after -m09 and -m100 after -m99.
	slices.SortFunc(workers, func(a, b string) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return strings.Compare(a, b)
	})

	var nodes []string
	if controlPlane {
		nodes = append(nodes, d.name)
	}
	return append(nodes, workers...), nil
}

// Fingerprint reports the exact minikube start arguments the cluster runs
// with, including the resolved proxy endpoint and the content of the kevin
// root certificate, as a single comparable string. Create bakes both into the
// nodes once, and nothing updates them afterward.
func (d *minikubeDriver) Fingerprint(spec createSpec) (string, error) {
	parts := minikubecmd.StartArgs(d.startSpec(spec))
	proxy := proxyEnv(d.cfg, d.env.ProxyEnv)
	for _, key := range slices.Sorted(maps.Keys(proxy)) {
		parts = append(parts, "#", key+"="+proxy[key])
	}
	if d.mountsCA() {
		pem, err := os.ReadFile(d.env.CAPath)
		if err != nil {
			return "", fmt.Errorf("kubernetes: minikube: read the kevin root certificate: %w", err)
		}
		sum := sha256.Sum256(pem)
		parts = append(parts, "#", "ca="+hex.EncodeToString(sum[:]))
	}
	return strings.Join(parts, " "), nil
}

// ensureHome creates the MINIKUBE_HOME of the cluster with its cache linked
// to the cache of the user's own minikube, which the clusters share.
func (d *minikubeDriver) ensureHome() error { return d.ensureHomeAt(d.home()) }

// ensureHomeAt creates the MINIKUBE_HOME at home, with its cache linked to the
// shared cache.
func (d *minikubeDriver) ensureHomeAt(home string) error {
	cache, err := d.cacheDir()
	if err != nil {
		return err
	}
	if err = os.MkdirAll(cache, 0o750); err != nil {
		return fmt.Errorf("create the cache directory: %w", err)
	}
	if err = os.MkdirAll(home, 0o750); err != nil {
		return fmt.Errorf("create %s: %w", home, err)
	}
	link := filepath.Join(home, "cache")
	if _, err = os.Lstat(link); err == nil {
		return nil
	}
	if err = os.Symlink(cache, link); err != nil {
		return fmt.Errorf("link the cache: %w", err)
	}
	return nil
}

// prepareHome replaces the MINIKUBE_HOME of the cluster with a fresh one. A
// certificate in its certs directory is installed in every node before
// containerd starts.
func (d *minikubeDriver) prepareHome() error {
	if err := os.RemoveAll(filepath.Dir(d.home())); err != nil {
		return fmt.Errorf("remove the previous state: %w", err)
	}
	if err := d.ensureHome(); err != nil {
		return err
	}
	if !d.mountsCA() {
		return nil
	}
	pem, err := os.ReadFile(d.env.CAPath)
	if err != nil {
		return fmt.Errorf("read the kevin root certificate: %w", err)
	}
	certs := filepath.Join(d.home(), "certs")
	if err = os.MkdirAll(certs, 0o750); err != nil {
		return fmt.Errorf("create %s: %w", certs, err)
	}
	//nolint:gosec // the path is under the workspace that kevin owns
	if err = os.WriteFile(filepath.Join(certs, "kevin-root.pem"), pem, 0o600); err != nil {
		return fmt.Errorf("write the kevin root certificate: %w", err)
	}
	return nil
}

// Create removes a stale cluster of the same name, then creates a fresh one.
// Unless retain is set, a failure removes what it made. When minikube fails
// the start with the label race, Create creates the cluster again, up to
// maxLabelRaceRetries times, and the cluster that retain keeps is the one of
// the last attempt.
func (d *minikubeDriver) Create(ctx context.Context, spec createSpec, out plugin.Emitter) ([]string, error) {
	if d.rt == nil {
		return nil, fmt.Errorf("kubernetes: minikube: create %q: %w", d.name, ErrNoRuntime)
	}

	if err := d.download(ctx, spec, out); err != nil {
		return nil, err
	}

	// minikube can fail the start by labelling a worker before it registers.
	// It cannot add the nodes that the failed start did not reach, so the
	// next attempt starts from nothing.
	var nodes []string
	for attempt := 0; ; attempt++ {
		// A stale cluster of this name survives a crash or a changed config,
		// and a failed attempt can leave its nodes; Delete succeeds when there
		// is none.
		if err := d.Delete(ctx, out); err != nil {
			return nil, fmt.Errorf("kubernetes: minikube: remove the previous cluster %q: %w", d.name, err)
		}
		if err := d.prepareHome(); err != nil {
			return nil, fmt.Errorf("kubernetes: minikube: prepare the state of %q: %w", d.name, err)
		}

		var err error
		nodes, err = createOrRollBack(ctx, d.cfg.Retain,
			func(ctx context.Context) ([]string, error) { return d.createNodes(ctx, spec, out) },
			func(ctx context.Context) error { return d.Delete(ctx, out) })
		if err == nil {
			break
		}
		if !errors.Is(err, ErrLabelRace) || attempt >= maxLabelRaceRetries || ctx.Err() != nil {
			return nil, err
		}
		out.Log("stderr", "kevin: minikube labelled a node before it registered, so the cluster is created again")
	}

	out.Log("stdout", fmt.Sprintf("cluster %s is ready with %d node(s)", d.name, len(nodes)))
	return nodes, nil
}

// downloadSuffix names the profile of the download.
const downloadSuffix = "-download"

// downloadHome is the MINIKUBE_HOME of the download. It sits beside the
// directory of the clusters, not in it, since the name of a step can end in the
// suffix of a profile.
func (d *minikubeDriver) downloadHome() string {
	return filepath.Join(d.env.Workspace, "minikube-download", d.name, ".minikube")
}

// download fetches on the host the files that the start needs, with the proxy
// variables of the kevin process, while it holds the lock on the shared cache.
// The start has no proxy, since minikube would push it into the nodes, so it
// cannot fetch them. The download runs in a profile and a home of its own,
// which share only the cache: a profile left by the download would make the
// start one of an existing cluster, and minikube ignores the node count of
// that. It runs before Create removes anything, so that a failure leaves a
// stale cluster as it was.
func (d *minikubeDriver) download(ctx context.Context, spec createSpec, out plugin.Emitter) error {
	name := d.name + downloadSuffix
	home := d.downloadHome()
	// A download that was killed leaves its profile, which the next must not meet.
	if err := os.RemoveAll(filepath.Dir(home)); err != nil {
		return fmt.Errorf("kubernetes: minikube: remove the state of an earlier download of %q: %w", d.name, err)
	}
	if err := d.ensureHomeAt(home); err != nil {
		return fmt.Errorf("kubernetes: minikube: prepare the download of %q: %w", d.name, err)
	}

	cache, err := d.cacheDir()
	if err != nil {
		return err
	}
	unlock, err := lockDownload(ctx, cache, func() {
		out.Log("stdout", "waiting for another download into the minikube cache to finish")
	})
	if err != nil {
		return fmt.Errorf("kubernetes: minikube: download the files for %q: %w", d.name, err)
	}
	defer unlock()

	out.Log("stdout", "downloading the files that minikube needs on the host")
	out.Progress("downloading for "+d.name, 0, 0)
	downloadErr := d.cli.Download(ctx, minikubecmd.StartSpec{
		Name:              name,
		Driver:            d.engineDriver(),
		KubernetesVersion: d.cfg.Minikube.KubernetesVersion,
		BaseImage:         d.cfg.Minikube.BaseImage,
		Home:              home,
		Rootless:          spec.Rootless && d.env.Engine == plugin.EnginePodman,
	}, plugin.NewLineWriter(out, "stdout"), plugin.NewLineWriter(out, "stderr"))
	removeErr := os.RemoveAll(filepath.Dir(home))

	if downloadErr != nil {
		return fmt.Errorf("kubernetes: minikube: download the files for %q: %w", d.name, downloadErr)
	}
	if removeErr != nil {
		return fmt.Errorf("kubernetes: minikube: remove the state of the download of %q: %w", d.name, removeErr)
	}
	return nil
}

// createNodes starts the cluster and points containerd in each node at the
// proxy.
func (d *minikubeDriver) createNodes(ctx context.Context, spec createSpec, out plugin.Emitter) ([]string, error) {
	// minikube cannot parse a dual-stack docker network and falls back to the
	// default bridge, so create an IPv4-only one for it to use. Podman takes
	// no network by flag, but uses the one that is named after the profile.
	network := container.NetworkOptions{Labels: map[string]string{container.LabelProject: d.env.Project}}
	if d.env.Engine == plugin.EnginePodman {
		network.RouteMetric = clusterRouteMetric
	}
	if err := d.rt.NetworkCreate(ctx, d.network(), network); err != nil {
		return nil, fmt.Errorf("kubernetes: minikube: create the network of %q: %w", d.name, err)
	}

	out.Log("stdout", "creating cluster "+d.name)
	out.Progress("creating "+d.name, 0, 0)
	stopSeeding := func(context.Context) error { return nil }
	if proxy := proxyEnv(d.cfg, d.env.ProxyEnv); len(proxy) > 0 {
		// minikube waits for pods whose images containerd pulls, and it
		// starts containerd without a proxy.
		seed, err := d.proxyViaClusterNetwork(ctx, proxy)
		if err != nil {
			return nil, err
		}
		if len(seed) > 0 {
			stopSeeding = d.startSeedingContainerdProxy(ctx, seed)
		}
	}
	startErr := d.start(ctx, d.startSpec(spec), plugin.NewLineWriter(out, "stdout"), plugin.NewLineWriter(out, "stderr"))
	seedErr := stopSeeding(ctx)
	if startErr != nil {
		return nil, fmt.Errorf("kubernetes: minikube: create the cluster %q: %w", d.name, startErr)
	}
	if seedErr != nil {
		return nil, fmt.Errorf("kubernetes: minikube: give containerd the proxy on %q: %w", d.name, seedErr)
	}

	nodes, err := d.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("kubernetes: minikube: cluster %q: %w", d.name, ErrNoNodes)
	}
	// minikube ignores the node count of a profile that exists, and reports
	// success with the nodes that it has.
	if want := d.NodeCount(); len(nodes) != want {
		return nil, fmt.Errorf("kubernetes: minikube: cluster %q has %d node(s), want %d: %w", d.name, len(nodes), want, ErrNodeCount)
	}

	d.limitCPUs(ctx, nodes, out)

	if proxy := proxyEnv(d.cfg, d.env.ProxyEnv); len(proxy) > 0 {
		for _, node := range nodes {
			if err = d.setContainerdProxy(ctx, node, proxy); err != nil {
				return nil, err
			}
		}
	}
	return nodes, nil
}

// minikubeLabelRace is what minikube prints when it labels a worker node
// before the kubelet of the node has registered it. The node name follows it.
const minikubeLabelRace = `Error from server (NotFound): nodes "`

// labelRaceTailSize is how many bytes of the end of stderr start keeps to look
// for the label race.
const labelRaceTailSize = 4096

// tailWriter keeps the last labelRaceTailSize bytes written to it. The zero
// value is ready to use.
type tailWriter struct {
	buf []byte
}

// Write appends p and drops the oldest bytes beyond the limit.
func (t *tailWriter) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if extra := len(t.buf) - labelRaceTailSize; extra > 0 {
		t.buf = t.buf[extra:]
	}
	return len(p), nil
}

// maxLabelRaceRetries is how many times Create creates the cluster again after
// the label race.
const maxLabelRaceRetries = 2

// start runs minikube start. minikube labels a worker right after it joins
// the cluster and does not wait for the node object, so a slow kubelet fails
// the start. Only a failure that names a worker of this profile (<name>-m02
// and so on) is reported as [ErrLabelRace]. Any other failure is returned as
// it is.
func (d *minikubeDriver) start(ctx context.Context, start minikubecmd.StartSpec, stdout, stderr io.Writer) error {
	var tail tailWriter
	err := d.cli.Start(ctx, start, stdout, io.MultiWriter(stderr, &tail))
	if err != nil && bytes.Contains(tail.buf, []byte(minikubeLabelRace+d.name+"-m")) {
		return fmt.Errorf("%w: %w", ErrLabelRace, err)
	}
	return err
}

// engineCommander is a runtime that runs a command of its engine binary, as
// the docker and podman clients do.
type engineCommander interface {
	Output(ctx context.Context, stdin io.Reader, args ...string) (string, error)
}

// limitCPUs gives every node the cpus limit of the cluster. On some hosts,
// such as Debian 13, minikube skips the limit and only warns that the kernel
// has no CPU cfs period/quota, although the engine supports the limit. A
// node that already carries the limit is not changed. A runtime that cannot
// run engine commands, or an engine that refuses, leaves the node unlimited
// and the cluster running.
func (d *minikubeDriver) limitCPUs(ctx context.Context, nodes []string, out plugin.Emitter) {
	engine, ok := d.rt.(engineCommander)
	if !ok || d.cfg.Minikube.CPUs <= 0 {
		return
	}
	for _, node := range nodes {
		if _, err := engine.Output(ctx, nil, "update", "--cpus", strconv.Itoa(d.cfg.Minikube.CPUs), node); err != nil {
			out.Log("stderr", fmt.Sprintf("kubernetes: minikube: limit %s to %d cpus: %v", node, d.cfg.Minikube.CPUs, err))
		}
	}
}

// Delete removes the cluster, the workers that outlive it, and the network
// that its nodes joined.
func (d *minikubeDriver) Delete(ctx context.Context, out plugin.Emitter) error {
	// minikube needs a MINIKUBE_HOME to run in, and a crash can leave none.
	if err := d.ensureHome(); err != nil {
		return fmt.Errorf("kubernetes: minikube: prepare the state of %q: %w", d.name, err)
	}
	rootless, err := d.rootless(ctx)
	if err != nil {
		return err
	}
	stderr := plugin.NewLineWriter(out, "stderr")
	if err = d.cli.Delete(ctx, d.name, d.home(), rootless, stderr); err != nil {
		return fmt.Errorf("kubernetes: minikube: delete the cluster %q: %w", d.name, err)
	}

	if d.rt != nil {
		if err = d.removeLeftovers(ctx, rootless, stderr); err != nil {
			return err
		}
	}

	if err := os.RemoveAll(filepath.Dir(d.home())); err != nil {
		return fmt.Errorf("kubernetes: minikube: remove the state of %q: %w", d.name, err)
	}
	return nil
}

// removeLeftovers removes what minikube delete leaves of the cluster: the
// workers, then the network. It returns an error that names a node or the
// network that stays.
func (d *minikubeDriver) removeLeftovers(ctx context.Context, rootless bool, stderr io.Writer) error {
	// Without the profile state, minikube deletes only the container of the
	// name it is given, so each remaining node needs a delete of its own.
	leftover, err := d.Nodes(ctx)
	if err != nil {
		return err
	}
	for _, node := range leftover {
		if err = d.cli.Delete(ctx, node, d.home(), rootless, stderr); err != nil {
			return fmt.Errorf("kubernetes: minikube: delete the node %q: %w", node, err)
		}
	}
	// minikube delete can exit 0 and leave a node in place, so look.
	remaining, err := d.Nodes(ctx)
	if err != nil {
		return err
	}
	if len(remaining) > 0 {
		return fmt.Errorf("kubernetes: minikube: delete the cluster %q: %w: %s", d.name, ErrNodesRemain, strings.Join(remaining, ", "))
	}
	// The relay may sit on the network, which would keep it in place.
	if err = d.disconnectRelay(ctx); err != nil {
		return err
	}
	// minikube leaves behind a network that it created itself.
	if err = d.rt.NetworkRemove(ctx, d.network()); err != nil {
		return fmt.Errorf("kubernetes: minikube: remove the network of %q: %w", d.name, err)
	}
	return nil
}

// Context is the cluster name.
func (d *minikubeDriver) Context() string { return d.name }

// ControlPlane is the control-plane node. minikube names its container and
// its Kubernetes node after the cluster.
func (d *minikubeDriver) ControlPlane() string { return d.name }

// nodes returns the node commands of d.
func (d *minikubeDriver) nodes() nodeExec {
	return nodeExec{rt: d.rt, driver: driverMinikube, controlPlane: d.ControlPlane(), kubectlArgv: minikubeKubectlArgs}
}

// Kubectl runs kubectl inside the control-plane node.
func (d *minikubeDriver) Kubectl(ctx context.Context, args ...string) (string, error) {
	return d.nodes().Kubectl(ctx, args...)
}

// KubectlInput runs kubectl inside the control-plane node, with stdin
// feeding the command.
func (d *minikubeDriver) KubectlInput(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	return d.nodes().KubectlInput(ctx, stdin, args...)
}

// minikubeKubectlArgs wraps args in the shell command that finds kubectl in
// a node. The first argument after the script is the shell's own name.
func minikubeKubectlArgs(args []string) []string {
	full := make([]string, 0, len(args)+4)
	full = append(full, "sh", "-c", minikubeKubectlScript, "kubectl")
	return append(full, args...)
}

// LoadImage loads the image archive at path into the nodes.
func (d *minikubeDriver) LoadImage(ctx context.Context, path string, out plugin.Emitter) error {
	rootless, err := d.rootless(ctx)
	if err != nil {
		return err
	}
	if err = d.cli.ImageLoad(ctx, d.name, d.home(), path, rootless, plugin.NewLineWriter(out, "stderr")); err != nil {
		return fmt.Errorf("kubernetes: minikube: load the image archive: %w", err)
	}
	return nil
}
