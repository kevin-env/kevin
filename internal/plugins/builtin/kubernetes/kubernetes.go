// Package kubernetes runs a Kubernetes cluster as a step. A driver, named by
// the with block, creates the cluster with a cluster tool such as kind. The
// rest of the step is the same for every driver.
//
// The nodes keep the network that the cluster tool creates, and also join the
// project network, which carries their default route, thus a container step
// and a pod reach each other and egress leaves through the project network.
package kubernetes

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/container/engines"
	"github.com/kevin-env/kevin/internal/relay/cluster"
	"github.com/kevin-env/kevin/plugin"
)

//go:embed schema.cue
var schema []byte

// Step is the kubernetes step.
type Step struct{}

// New returns the kubernetes step.
func New() plugin.Step { return plugin.Typed(schema, Step{}) } //nolint:ireturn // the step is the SDK contract

// Step must keep satisfying plugin.TypedStep.
var _ plugin.TypedStep[config] = Step{}

// Kind reports that a kubernetes step creates and destroys a resource.
func (Step) Kind() plugin.StepKind { return plugin.StepKindResource }

// Step must keep satisfying plugin.IdempotentStep.
var _ plugin.IdempotentStep = Step{}

// Idempotent reports that a kubernetes step is idempotent.
func (Step) Idempotent() bool { return true }

// Step must keep satisfying plugin.TypedPreparer.
var _ plugin.TypedPreparer[config] = Step{}

// Prepare reports the hosts that the with block's egress lets the cluster
// reach, and the ownership key of the cluster.
func (Step) Prepare(_ context.Context, cfg config, req *plugin.UpRequest) (*plugin.PrepareResult, error) {
	ref := newClusterRef(cfg, req.Env, req.Step, nil)
	return &plugin.PrepareResult{EgressAllow: cfg.Egress, OwnershipKeys: []string{ref.Key}}, nil
}

// Up brings the cluster up. A cluster that the record shows was created from
// the settings of the with block, with all its nodes running, is adopted. Any
// other cluster under the name, a pinned one included, is deleted and created
// afresh: a local cluster is only worth what the with block declares now.
func (Step) Up(ctx context.Context, cfg config, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	return bringUp(ctx, cfg, req, out)
}

// Step must keep satisfying plugin.TypedEnsurer.
var _ plugin.TypedEnsurer[config] = Step{}

// Ensure brings the cluster up exactly as Up does, in either scope. The scopes
// differ in how long the cluster lives, not in what is done to one that exists.
func (Step) Ensure(ctx context.Context, cfg config, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	return bringUp(ctx, cfg, req, out)
}

// acquired is a cluster that exists: its nodes, and the entry that records it.
type acquired struct {
	Nodes []string
	Owned plugin.Ownership
}

// bringUp is Up and Ensure.
func bringUp(ctx context.Context, cfg config, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	wait, err := time.ParseDuration(cfg.Wait)
	if err != nil {
		return nil, fmt.Errorf("kubernetes: wait %q: %w", cfg.Wait, err)
	}

	ref := newClusterRef(cfg, req.Env, req.Step, req.Ownership)
	name := ref.Name
	kubeconfig := filepath.Join(req.Env.Workspace, "kubeconfig", name)
	if err = os.MkdirAll(filepath.Dir(kubeconfig), 0o700); err != nil {
		return nil, fmt.Errorf("kubernetes: create the kubeconfig directory: %w", err)
	}

	rt := engines.Of(req.Env.Engine)

	drv, err := newDriver(cfg, req.Env, name, kubeconfig, rt)
	if err != nil {
		return nil, err
	}

	spec, err := upSpec(ctx, cfg, rt, wait)
	if err != nil {
		return nil, err
	}

	if check, ok := drv.(preflighter); ok {
		if err = check.Preflight(spec); err != nil {
			return nil, err
		}
	}

	acq, err := reuseOrCreateCluster(ctx, rt, drv, ref, spec, cfg.Retain, out)
	if err != nil {
		return nil, err
	}
	nodes := acq.Nodes

	if err = joinProjectNetwork(ctx, rt, nodes, req.Env.Network); err != nil {
		return nil, err
	}

	if err = drv.RefreshAccess(ctx); err != nil {
		return nil, err
	}

	if err = drv.LabelNodes(ctx); err != nil {
		return nil, err
	}

	fwd := cluster.ForwarderSpec{
		Name: cluster.ForwarderName(name), Network: req.Env.Network,
		Project: req.Env.Project, Scope: req.Env.Scope, Step: req.Step,
	}
	setup, err := finishClusterSetup(ctx, rt, drv, cfg, req.Env, nodes, fwd, out)
	if err != nil {
		return nil, err
	}

	outputs := clusterOutputs(drv, name, kubeconfig, nodes)
	if wantsRelay(cfg) {
		outputs["relay_addr"] = setup.RelayAddr
	} else if err = rt.Remove(ctx, fwd.Name); err != nil {
		return nil, fmt.Errorf("kubernetes: remove the stale relay forwarder for %q: %w", name, err)
	}

	return &plugin.Result{
		ExposedPorts: setup.Exposed,
		Outputs:      plugin.StringMap(outputs),
		Details:      exposedPortDetails(setup.Exposed),
		Containers:   setup.Containers,
		Ownership:    []plugin.Ownership{acq.Owned},
	}, nil
}

// upSpec builds the createSpec of one Up. It asks the engine whether it is
// rootless only for the k3d and minikube drivers.
func upSpec(ctx context.Context, cfg config, rt driverRuntime, wait time.Duration) (createSpec, error) {
	spec := createSpec{Wait: wait}
	if cfg.Driver != driverK3d && cfg.Driver != driverMinikube {
		return spec, nil
	}
	var err error
	if spec.Rootless, err = rootlessEngine(ctx, rt); err != nil {
		return createSpec{}, err
	}
	return spec, nil
}

// rootlessEngine reports whether rt runs rootless. It returns false without
// error when rt does not implement [container.RootlessEngine].
func rootlessEngine(ctx context.Context, rt driverRuntime) (bool, error) {
	engine, ok := rt.(container.RootlessEngine)
	if !ok {
		return false, nil
	}
	rootless, err := engine.Rootless(ctx)
	if err != nil {
		return false, fmt.Errorf("kubernetes: check whether the engine is rootless: %w", err)
	}
	return rootless, nil
}

// reuseOrCreateCluster adopts a cluster that the record shows was created from
// the same settings, if all its nodes are running. A missing cluster is
// created. Any other cluster is deleted and created afresh, whoever made it and
// whatever its name: one with changed settings, a stopped node or another node
// count, one whose creation did not finish, and one whose settings are unknown
// because the record does not vouch for it.
func reuseOrCreateCluster(ctx context.Context, rt container.Containers, drv driver, ref clusterRef, spec createSpec, retain bool, out plugin.Emitter) (acquired, error) {
	existingNodes, err := drv.Nodes(ctx)
	if err != nil {
		return acquired{}, fmt.Errorf("kubernetes: check for an existing cluster %q: %w", ref.Name, err)
	}

	// A creation that was killed can leave what the driver made before its first
	// node, such as the k3d tools container or the minikube profile, which a
	// listing of nodes does not show. Delete is idempotent, so run it whenever
	// the record says that a creation did not finish.
	if len(existingNodes) == 0 && ref.unfinished() {
		out.Log("stdout", fmt.Sprintf("removing what an unfinished creation of cluster %s left", ref.Name))
		if err = drv.Delete(ctx, out); err != nil {
			return acquired{}, fmt.Errorf("kubernetes: remove what the unfinished creation of %q left: %w", ref.Name, err)
		}
	}

	if len(existingNodes) > 0 {
		verdict, judgeErr := judgeCluster(ctx, rt, drv, ref, existingNodes, spec)
		if judgeErr != nil {
			return acquired{}, judgeErr
		}
		if verdict.Keep != nil {
			out.Log("stdout", fmt.Sprintf("reusing cluster %s with %d node(s)", ref.Name, len(existingNodes)))
			return *verdict.Keep, nil
		}
		out.Log("stdout", fmt.Sprintf("replacing cluster %s: %s", ref.Name, verdict.Replace))
		if err = drv.Delete(ctx, out); err != nil {
			return acquired{}, fmt.Errorf("kubernetes: remove the previous cluster %q: %w", ref.Name, err)
		}
	}
	return createCluster(ctx, rt, drv, ref, spec, retain, out)
}

// verdict is what judgeCluster decides about a live cluster.
type verdict struct {
	// Keep is the cluster to adopt, or nil when it is replaced.
	Keep *acquired

	// Replace says why the cluster is replaced. It is empty when Keep is set.
	Replace string
}

// judgeCluster decides whether the live cluster of nodes is adopted. It is when
// the record shows that it was created from the settings of spec and its nodes
// are the declared number, all running. A cluster that nothing is recorded
// about is not inspected, so that one which cannot be inspected can still be
// replaced.
func judgeCluster(ctx context.Context, rt container.Containers, drv driver, ref clusterRef, nodes []string, spec createSpec) (verdict, error) {
	if !ref.recorded() {
		return verdict{Replace: "kevin has no record of creating it"}, nil
	}
	infos, err := inspectNodes(ctx, rt, ref.Name, nodes)
	if err != nil {
		return verdict{}, err
	}
	memory := ref.recall(containerIDs(infos))
	// A cluster created against one proxy address must not be reused against
	// another: the proxy env is baked into the nodes once, at creation, and
	// nothing updates it afterward. The fingerprint covers it.
	want, err := drv.Fingerprint(spec)
	if err != nil {
		return verdict{}, err
	}
	switch {
	case memory.Creating:
		return verdict{Replace: "creating it did not finish"}, nil
	case memory.Fingerprint == "":
		return verdict{Replace: "the record does not match its nodes"}, nil
	case memory.Fingerprint != fingerprintValue(want):
		return verdict{Replace: "its settings changed"}, nil
	}
	if reason := unfitNodes(drv, nodes, infos); reason != "" {
		return verdict{Replace: reason}, nil
	}
	kept := acquired{Nodes: nodes, Owned: ref.created(containerIDs(infos), memory.Fingerprint)}
	return verdict{Keep: &kept}, nil
}

// unfitNodes says why the nodes of a cluster cannot be kept, or returns an empty
// string. infos holds the inspection of each of nodes, in order.
func unfitNodes(drv driver, nodes []string, infos []container.Container) string {
	if counter, ok := drv.(nodeCounter); ok {
		if want := counter.NodeCount(); want > 0 && len(nodes) != want {
			return fmt.Sprintf("it has %d node(s) and the settings declare %d", len(nodes), want)
		}
	}

	var stopped []string
	for i, info := range infos {
		if !info.Running {
			stopped = append(stopped, nodes[i])
		}
	}
	if len(stopped) > 0 {
		return "it has stopped nodes: " + strings.Join(stopped, ", ")
	}
	return ""
}

// createCluster creates a cluster that does not exist. It reports a creating
// entry before the create, and a created entry with the node IDs and the
// settings digest after it. retain says that a failed create keeps what it
// made. Without retain, a failed create whose cluster a listing shows to be
// gone withdraws the creating entry. If nodes remain or the listing fails, the
// creating entry stays, so that the next run replaces the partial cluster.
func createCluster(ctx context.Context, rt container.Containers, drv driver, ref clusterRef, spec createSpec, retain bool, out plugin.Emitter) (acquired, error) {
	fingerprint, err := drv.Fingerprint(spec)
	if err != nil {
		return acquired{}, err
	}
	// A create that is killed gets no chance to report anything afterward.
	out.Own(ref.creating())
	nodes, err := drv.Create(ctx, spec, out)
	if err != nil {
		// A failed call returns no result, so the supervisor keeps the creating
		// entry. Left in place, it would vouch for a cluster that someone else
		// later makes under a pinned name.
		if !retain && clusterAbsent(ctx, drv) {
			out.Own(ref.absent())
		}
		return acquired{}, err
	}
	infos, err := inspectNodes(ctx, rt, ref.Name, nodes)
	if err != nil {
		return acquired{}, err
	}
	owned := ref.created(containerIDs(infos), fingerprintValue(fingerprint))
	out.Own(owned)
	return acquired{Nodes: nodes, Owned: owned}, nil
}

// absenceCheckTimeout bounds the node listing after a failed create.
const absenceCheckTimeout = 30 * time.Second

// clusterAbsent reports whether a listing shows that the cluster has no nodes.
// A driver's rollback can fail without a trace, and a canceled create can die
// before it cleans up, so a failed create alone does not show it. The listing
// runs even when ctx is canceled.
func clusterAbsent(ctx context.Context, drv driver) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), absenceCheckTimeout)
	defer cancel()
	nodes, err := drv.Nodes(ctx)
	return err == nil && len(nodes) == 0
}

// clusterSetup is what finishClusterSetup adds to the result of Up.
type clusterSetup struct {
	Exposed    []plugin.ExposedPort
	Containers []plugin.ContainerInfo
	RelayAddr  string
}

// finishClusterSetup installs the trust CA, patches CoreDNS, registers
// egress capture, and finishes the relay, each only when the config wants
// it.
func finishClusterSetup(ctx context.Context, rt relayRuntime, drv driver, cfg config, env plugin.Env, nodes []string, fwd cluster.ForwarderSpec, out plugin.Emitter) (clusterSetup, error) {
	// The proxy intercepts TLS for a pull. A node trusts the kevin root
	// certificate, so the pull verifies.
	if wantsTrustCA(cfg, env) {
		if err := trustCAFromPath(ctx, drv, nodes, env.CAPath, out); err != nil {
			return clusterSetup{}, err
		}
	}

	// A relay that is off, or an environment with no domain, needs no patch. A
	// cluster must still come up in that case.
	if wantsCoreDNSPatch(cfg, env) {
		if err := patchCoreDNS(ctx, drv, nodes, env.Domain, env.Relay, out); err != nil {
			return clusterSetup{}, err
		}
	}

	var setup clusterSetup
	if wantsCapture(env) {
		var err error
		if setup.Containers, err = nodeContainers(ctx, rt, drv, nodes, out); err != nil {
			return clusterSetup{}, err
		}
	}

	if !wantsRelay(cfg) {
		return setup, nil
	}
	relayed, err := finishRelay(ctx, rt, drv, cfg, fwd, out)
	if err != nil {
		return clusterSetup{}, err
	}
	setup.Exposed, setup.RelayAddr = relayed.Exposed, relayed.Addr
	return setup, nil
}

// clusterOutputs builds the values that Up publishes for dependent steps.
func clusterOutputs(drv driver, name, kubeconfig string, nodeList []string) map[string]string {
	return map[string]string{
		"name":       name,
		"kubeconfig": kubeconfig,
		"context":    drv.Context(),
		"nodes":      strings.Join(nodeList, ","),
	}
}

// Down removes the cluster and its kubeconfig, in either scope. It removes
// whatever cluster is under the step's name, since Up replaces one there.
func (Step) Down(ctx context.Context, cfg config, req *plugin.DownRequest, out plugin.Emitter) error {
	name := clusterName(cfg, req.Env.Project, req.Env.Scope, req.Step)
	kubeconfig := filepath.Join(req.Env.Workspace, "kubeconfig", name)

	rt := engines.Of(req.Env.Engine)
	drv, err := newDriver(cfg, req.Env, name, kubeconfig, rt)
	if err != nil {
		return err
	}

	out.Log("stdout", "removing cluster "+name)

	if err = rt.Remove(ctx, cluster.ForwarderName(name)); err != nil {
		return fmt.Errorf("kubernetes: remove the relay forwarder for %q: %w", name, err)
	}

	if err = drv.Delete(ctx, out); err != nil {
		return err
	}

	return removeFile(kubeconfig)
}

// removeFile removes the file at path. It succeeds when there is none.
func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("kubernetes: remove %s: %w", path, err)
	}
	return nil
}

// Export reports the name, kubeconfig, context, relay_addr, and live node
// containers of the cluster. The kubeconfig path is where the cluster's file
// belongs, whether or not it exists, so a step that needs the cluster can
// find out that there is nothing to remove. A caller that uses the file must
// expect it to be absent for a cluster that never finished. Containers stays
// empty when the nodes cannot be listed.
func (Step) Export(ctx context.Context, cfg config, req *plugin.ExportRequest) (*plugin.ExportResult, error) {
	return export(ctx, cfg, req, engines.Of(req.Env.Engine))
}

// export is Export against rt, so a test can answer for the engine.
func export(ctx context.Context, cfg config, req *plugin.ExportRequest, rt driverRuntime) (*plugin.ExportResult, error) {
	name := clusterName(cfg, req.Env.Project, req.Env.Scope, req.Step)
	kubeconfig := filepath.Join(req.Env.Workspace, "kubeconfig", name)

	drv, err := newDriver(cfg, req.Env, name, kubeconfig, rt)
	if err != nil {
		return nil, err
	}

	out := map[string]string{
		"name":       name,
		"kubeconfig": kubeconfig,
		"context":    drv.Context(),
	}
	fwd, lookupErr := cluster.LookupForwarder(ctx, rt, cluster.ForwarderName(name))
	if lookupErr != nil {
		return nil, fmt.Errorf("kubernetes: look up the relay forwarder for %q: %w", name, lookupErr)
	}
	if fwd != nil {
		out["relay_addr"] = fwd.Addr
	}

	return &plugin.ExportResult{
		Out:        plugin.StringMap(out),
		Containers: exportContainers(ctx, rt, drv),
	}, nil
}

// exportContainers reports the cluster's current per-node containers for
// Export - nil when there is no engine or the nodes can't be listed (the
// cluster has been torn down since Up), matching Up's own fail-open
// handling of a live-inspect problem it can't resolve.
func exportContainers(ctx context.Context, rt container.Containers, drv driver) []plugin.ContainerInfo {
	nodeList, err := drv.Nodes(ctx)
	if err != nil || len(nodeList) == 0 {
		// The cluster may be gone since Up - the driver reports that as an
		// empty node list, not an error. Export still reports Out from the
		// workspace files either way.
		return nil
	}
	containers, err := nodeContainers(ctx, rt, drv, nodeList, nil)
	if err != nil {
		return nil
	}
	return containers
}
