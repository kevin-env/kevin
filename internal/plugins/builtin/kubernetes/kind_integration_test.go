//go:build integration

package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"golang.org/x/net/proxy"

	"github.com/kevin-env/kevin/internal/command"
	kindcmd "github.com/kevin-env/kevin/internal/command/kind"
	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/pki/ca"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/internal/relay/relaytest"
	"github.com/kevin-env/kevin/internal/statedir"
	"github.com/kevin-env/kevin/plugin"
)

// kindDomain is the environment domain that CoreDNS forwards to the relay.
const kindDomain = "kevin.home"

// kindStepName is the step name that the suite passes to Up and Down.
const kindStepName = "cluster"

// KindSuite drives one kind cluster against a real docker daemon. A cluster
// takes minutes to create, so the suite creates exactly one and asserts
// everything against it.
//
// Tier: integration.
type KindSuite struct {
	suite.Suite

	project       string
	network       string
	workspace     string
	caPEM         string
	relay         *relay.Relay
	clusterName   string
	up            *plugin.Result
	allDir, cpDir string
}

func TestKindSuite(t *testing.T) {
	suite.Run(t, new(KindSuite))
}

// SetupSuite creates the shared network, starts the relay, generates a real
// certificate authority, and creates the cluster once for every test in the
// suite.
func (s *KindSuite) SetupSuite() {
	t := s.T()
	s.project = integrationProject("kind")
	s.workspace = t.TempDir()
	s.clusterName = clusterName(config{}, s.project, plugin.ScopeEnv, kindStepName)
	s.allDir, s.cpDir = t.TempDir(), t.TempDir()
	requireDocker(t)
	relaytest.UseDevImage(t, plugin.EngineDocker)

	requireKind(t)
	s.Require().NoError(os.WriteFile(filepath.Join(s.allDir, "all.txt"), []byte("from the host"), 0o600))
	s.Require().NoError(os.WriteFile(filepath.Join(s.cpDir, "cp.txt"), []byte("control plane only"), 0o600))
	t.Setenv(statedir.UserStateDirEnv, t.TempDir())
	t.Setenv(statedir.ProjectStateDirEnv, t.TempDir())
	t.Cleanup(func() { s.cleanup(t) })
	s.network = "kevin-" + s.project
	s.Require().NoError(dockerClient.NetworkCreate(t.Context(), s.network, container.NetworkOptions{
		Labels: map[string]string{container.LabelProject: s.project},
	}))

	m := ca.NewManager("cwd", "", s.project, ca.Options{})
	_, err := m.LoadOrGenerateRoot()
	s.Require().NoError(err)
	intermediate, err := m.LoadOrGenerateIntermediate()
	s.Require().NoError(err)
	s.caPEM = intermediate.RootPEM()

	r, err := relay.Start(t.Context(), dockerClient, relay.Options{
		Project:   s.project,
		Network:   s.network,
		Domain:    kindDomain,
		ProxyAddr: startKevinProxy(t, intermediate),
		Image:     relay.Ref(""),
		Authority: intermediate,
	})
	s.Require().NoError(err)
	s.relay = r

	res, err := upLogged(t, &plugin.UpRequest{
		Step: kindStepName,
		Env: plugin.Env{
			Project:   s.project,
			Scope:     plugin.ScopeEnv,
			Workspace: s.workspace,
			Network:   s.network,
			CAPath:    statedir.ForUser().RootCert(),
			Domain:    kindDomain,
			Relay:     s.relay.Addr(),
		},
		Config: withDefaults(t, s.configJSON()),
	})
	s.Require().NoError(err, "Up must create the cluster")
	s.up = res
	s.clusterName = res.Outputs["name"].Reveal()
}

// cleanup removes the cluster, the relay, and the network, even when an
// earlier removal failed.
//
//nolint:testifylint // cleanup must attempt every resource after an error
func (s *KindSuite) cleanup(t *testing.T) {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	assert.NoError(t, os.RemoveAll(filepath.Join(s.workspace, "kubeconfig")))

	downErr := typed(Step{}).Down(ctx, &plugin.DownRequest{
		Step:   kindStepName,
		Env:    plugin.Env{Project: s.project, Scope: plugin.ScopeEnv, Workspace: s.workspace},
		Config: withDefaults(t, `{"driver":"kind"}`),
	}, &capture{})
	assert.NoError(t, downErr, "Down must remove the cluster without error")
	if downErr == nil && s.up != nil {
		for node := range strings.SplitSeq(s.up.Outputs["nodes"].Reveal(), ",") {
			_, err := dockerClient.Inspect(ctx, node)
			assert.ErrorIs(t, err, container.ErrNotFound, "node %s must be removed by Down", node)
		}
	}
	if downErr != nil {
		// Down failed. A leaked cluster holds gigabytes, so remove it
		// directly as a last resort.
		_ = kindcmd.New(command.Default).Delete(ctx, kindcmd.DeleteSpec{Name: s.clusterName}, io.Discard)
	}

	if list, err := kindcmd.New(command.Default).GetClusters(ctx); assert.NoError(t, err) {
		assert.NotContains(t, list, s.clusterName,
			"the cluster must not appear in the kind cluster list after Down")
	}

	if s.relay != nil {
		assert.NoError(t, s.relay.Close())
	}
	assert.NoError(t, dockerClient.Remove(ctx, "kevin-"+s.project+"-relay"))
	if s.network != "" {
		assert.NoError(t, dockerClient.NetworkRemove(ctx, s.network))
	}
}

// controlPlaneNode returns the container name of the control plane node of
// the suite cluster.
func (s *KindSuite) controlPlaneNode() string {
	return s.kindDriver().ControlPlane()
}

// kindDriver returns the driver for the suite cluster.
func (s *KindSuite) kindDriver() *kindDriver {
	return &kindDriver{name: s.clusterName, rt: dockerClient}
}

// TestUpPublishesWhatADependentStepNeeds proves that Up returns a kubeconfig
// path that exists, a context name, and the node names.
func (s *KindSuite) TestUpPublishesWhatADependentStepNeeds() {
	kubeconfig := s.up.Outputs["kubeconfig"].Reveal()
	s.NotEmpty(kubeconfig, "a dependent step reads the kubeconfig path that Up publishes")
	_, err := os.Stat(kubeconfig)
	s.Require().NoError(err, "the kubeconfig path that Up publishes must exist")

	s.Equal("kind-"+s.clusterName, s.up.Outputs["context"].Reveal(), "a dependent step reads the context that Up publishes")

	nodeList := strings.Split(s.up.Outputs["nodes"].Reveal(), ",")
	s.NotEmpty(nodeList, "a dependent step reads the node names that Up publishes")
}

// TestNodesJoinedTheSharedNetwork proves that a node of the cluster joined
// the docker network of the suite, and that the network carries its default
// route.
func (s *KindSuite) TestNodesJoinedTheSharedNetwork() {
	t := s.T()
	nodeList := strings.Split(s.up.Outputs["nodes"].Reveal(), ",")
	info, err := dockerClient.Inspect(t.Context(), nodeList[0])
	s.Require().NoError(err)
	s.Contains(info.IPs, s.network, "a pod reaches a container step only when the node joins the shared network")
	requireDefaultRoute(t, nodeList[0], s.network)
}

// requireDefaultRoute fails the test unless the default route of node goes
// through the gateway of network.
func requireDefaultRoute(t *testing.T, node, network string) {
	t.Helper()
	gw, err := dockerClient.NetworkGateway(t.Context(), network)
	require.NoError(t, err)
	routes, err := dockerClient.Exec(t.Context(), node, "ip", "route")
	require.NoError(t, err)
	assert.Contains(t, routes, "default via "+gw.V4.String(), "egress must leave through the project network")
}

// TestCoreDNSCarriesTheForwardZone proves that Up patches CoreDNS with a
// forward zone for the domain, and that the original zone survives.
func (s *KindSuite) TestCoreDNSCarriesTheForwardZone() {
	t := s.T()
	out, err := s.kindDriver().Kubectl(t.Context(), "-n", "kube-system", "get", "configmap", "coredns",
		"-o", "jsonpath={.data.Corefile}")
	s.Require().NoError(err)

	s.Contains(out, kindDomain+":53 {", "a pod reaches a step only when CoreDNS forwards the zone")
	s.Contains(out, "forward . "+s.relay.Addr(), "the forward zone must point at the relay address")
	s.Contains(out, ".:53 {", "the patch must not remove the original block")
}

// TestNodeDNSPointsAtRelay proves that Up rewrites the control plane node's
// own resolv.conf to name the relay as its only nameserver - so CoreDNS's
// own default "forward . /etc/resolv.conf" fallback (untouched by the
// Corefile patch, which only ever edits the domain's own zone) reaches the
// relay too, for anything a builtin:route intercept: true entry registers.
func (s *KindSuite) TestNodeDNSPointsAtRelay() {
	t := s.T()
	container := s.controlPlaneNode()

	out, err := dockerClient.Exec(t.Context(), container, "cat", "/etc/resolv.conf")
	s.Require().NoError(err)

	s.Contains(out, "nameserver "+s.relay.Addr())
}

// TestContainersReportOnePerNode proves that Up populates Containers with
// one entry per node, each carrying the cluster's real pod and service
// CIDRs read from kubeadm-config, and each node's Name carrying its
// kevin.node label - the actual kubectl round trip
// capture.go's unit tests can't exercise without a live cluster.
func (s *KindSuite) TestContainersReportOnePerNode() {
	t := s.T()
	nodeList := strings.Split(s.up.Outputs["nodes"].Reveal(), ",")

	wantCIDRs, err := podAndServiceCIDRs(t.Context(), s.kindDriver())
	s.Require().NoError(err)

	s.Require().Len(s.up.Containers, len(nodeList))
	names := make(map[string]string, len(s.up.Containers))
	for _, c := range s.up.Containers {
		s.NotEmpty(c.NetnsPath)
		s.Equal(wantCIDRs, c.ExcludeCIDRs)
		names[c.ID] = c.Name
	}
	wantNames := make(map[string]string, len(nodeList))
	for _, node := range nodeList {
		info, inspectErr := dockerClient.Inspect(t.Context(), node)
		s.Require().NoError(inspectErr)
		name := "worker"
		if node == s.controlPlaneNode() {
			name = controlPlaneNodeName
		}
		wantNames[info.ID] = name
	}
	s.Equal(wantNames, names, "each container must carry its own kevin.node label")
}

// TestNodeTrustsTheKevinRoot proves that Up installs the kevin root
// certificate into the control plane node.
func (s *KindSuite) TestNodeTrustsTheKevinRoot() {
	t := s.T()
	container := s.controlPlaneNode()

	out, err := dockerClient.Exec(t.Context(), container, "cat", caAnchorPath)
	s.Require().NoError(err)
	s.Equal(s.caPEM, out, "a pull through the proxy verifies only when the node trusts the kevin root")
}

// TestContainerdAnswersAfterTheRestart proves that containerd answers on the
// control plane node once Up returns. TrustCA restarts containerd,
// and waitContainerdReady waits for it during Up.
func (s *KindSuite) TestContainerdAnswersAfterTheRestart() {
	t := s.T()
	container := s.controlPlaneNode()

	_, err := dockerClient.Exec(t.Context(), container, "ctr", "version")
	s.Require().NoError(err, "a regression in waitContainerdReady must show here, not as a pull failure later")
}

// TestExposeReachesTheAPIServerThroughSOCKS5 proves that Up's SOCKS5 relay
// actually lets a client outside the cluster reach an in-cluster address.
// The target is the kube-apiserver's own ClusterIP service, which always
// exists, so the test needs no extra in-cluster workload of its own.
func (s *KindSuite) TestExposeReachesTheAPIServerThroughSOCKS5() {
	s.Require().Len(s.up.ExposedPorts, 1)
	ep := s.up.ExposedPorts[0]
	s.Equal("apiserver", ep.Name)
	s.Equal(plugin.ProtocolTCP, ep.Protocol)

	s.Require().NotNil(ep.Upstream.Relay, "the upstream must be a relay target")
	target := ep.Upstream.Relay.Target
	s.Equal("kubernetes.default.svc:443", target)

	dialer, err := proxy.SOCKS5("tcp", ep.Upstream.Relay.Relay, nil, proxy.Direct)
	s.Require().NoError(err)

	conn, err := dialer.Dial("tcp", target)
	s.Require().NoError(err, "the relay must reach the api server from inside the cluster")
	_ = conn.Close()
}

// TestUpReusesAnExistingClusterWithMatchingConfig proves a second Up against
// an unchanged with block reuses the live cluster in place instead of
// deleting and recreating it - the whole point of a persistent setup-scope
// cluster is that it survives a second "kevin setup".
func (s *KindSuite) TestUpReusesAnExistingClusterWithMatchingConfig() {
	t := s.T()

	before, err := kindcmd.New(command.Default).GetNodes(t.Context(), s.clusterName, nil)
	s.Require().NoError(err)

	beforeInfo, err := dockerClient.Inspect(t.Context(), before[0])
	s.Require().NoError(err)
	out := &capture{}
	req := &plugin.UpRequest{
		Ownership: s.up.Ownership,
		Step:      kindStepName,
		Env: plugin.Env{
			Project:   s.project,
			Scope:     plugin.ScopeEnv,
			Workspace: s.workspace,
			Network:   s.network,
			CAPath:    statedir.ForUser().RootCert(),
			Domain:    kindDomain,
			Relay:     s.relay.Addr(),
		},
		Config: withDefaults(t, s.configJSON()),
	}
	res, err := typed(Step{}).Up(t.Context(), req, out)
	s.Require().NoError(err)

	after, err := kindcmd.New(command.Default).GetNodes(t.Context(), s.clusterName, nil)
	s.Require().NoError(err)
	s.ElementsMatch(before, after, "reusing the cluster must not destroy and recreate its nodes")
	afterInfo, err := dockerClient.Inspect(t.Context(), after[0])
	s.Require().NoError(err)
	s.Equal(beforeInfo.ID, afterInfo.ID)
	corefile, err := s.kindDriver().Kubectl(t.Context(), "-n", "kube-system", "get", "configmap", "coredns", "-o", "jsonpath={.data.Corefile}")
	s.Require().NoError(err)
	s.Equal(1, strings.Count(corefile, kindDomain+":53 {"), "reuse must replace the zone, not duplicate it")
	s.TestNodeTrustsTheKevinRoot()
	s.TestContainerdAnswersAfterTheRestart()
	s.Equal(res.Outputs["name"].Reveal(), s.clusterName)
	s.Contains(strings.Join(out.stdout, "\n"), "reusing cluster")

	stop := exec.CommandContext(t.Context(), "docker", append([]string{"stop"}, after...)...)
	stopOut, err := stop.CombinedOutput()
	s.Require().NoError(err, "%s", stopOut)
	out = &capture{}
	res, err = typed(Step{}).Up(t.Context(), req, out)
	s.Require().NoError(err, "a stopped cluster must be replaced")
	logged := strings.Join(out.stdout, "\n")
	s.Contains(logged, "replacing cluster "+s.clusterName+": it has stopped nodes: "+after[0])
	s.NotContains(logged, "reusing cluster")
	replaced, err := dockerClient.Inspect(t.Context(), after[0])
	s.Require().NoError(err)
	s.NotEqual(beforeInfo.ID, replaced.ID)
	s.True(replaced.Running)

	req.Ownership = withSettings(t, res.Ownership, "stale")
	_, err = typed(Step{}).Up(t.Context(), req, &capture{})
	s.Require().NoError(err, "a stale fingerprint must replace the cluster")
	again, err := dockerClient.Inspect(t.Context(), after[0])
	s.Require().NoError(err)
	s.NotEqual(replaced.ID, again.ID)
	s.True(again.Running)
}

// withSettings returns the record of one cluster as if the cluster had been
// made from other settings.
func withSettings(t *testing.T, entries []plugin.Ownership, settings string) []plugin.Ownership {
	t.Helper()
	require.Len(t, entries, 1)
	entry := entries[0]
	entry.Identity = slices.DeleteFunc(slices.Clone(entry.Identity), func(v string) bool {
		return strings.HasPrefix(v, fingerprintPrefix)
	})
	entry.Identity = append(entry.Identity, fingerprintValue(settings))
	return []plugin.Ownership{entry}
}

// TestEnsureKeepsASetupCluster proves that Ensure creates a setup cluster
// once and keeps its nodes and data, replaces it when the settings change,
// when the record is lost and when a node is stopped, and that a setup Down
// with no record removes that cluster alone.
func (s *KindSuite) TestEnsureKeepsASetupCluster() {
	t := s.T()
	other, err := dockerClient.Inspect(t.Context(), s.controlPlaneNode())
	s.Require().NoError(err)

	c := newSetupCluster(t, dockerClient, plugin.Env{
		Project:   s.project,
		Workspace: s.workspace,
		Network:   s.network,
		CAPath:    statedir.ForUser().RootCert(),
		Domain:    kindDomain,
		Relay:     s.relay.Addr(),
	}, "keep", `{"driver":"kind","coredns":false}`)

	c.createAndReuse(t)
	c.replacesChange(t, `{"driver":"kind","coredns":false,"workers":{"worker":{}}}`)
	c.replacesWithoutRecord(t)

	node := c.nodes(t)[0]
	stopped, err := exec.CommandContext(t.Context(), "docker", "stop", node).CombinedOutput()
	s.Require().NoError(err, "stop node %s: %s", node, stopped)
	c.ensureReplaces(t, c.with, "it has stopped nodes: "+node)

	c.owned = nil
	c.downRemoves(t)
	kept, err := dockerClient.Inspect(t.Context(), s.controlPlaneNode())
	s.Require().NoError(err, "Down must leave another cluster alone")
	s.Equal(other.ID, kept.ID)
	s.True(kept.Running)
}

// TestKindReplacesAClusterItDidNotCreate proves that Ensure in the setup scope
// and Up in the env scope both delete a cluster that has the pinned name of the
// step but was created with kind itself, with no record or with a record of
// other nodes, create it afresh, and that Down then removes it.
//
// Tier: integration.
func TestKindReplacesAClusterItDidNotCreate(t *testing.T) {
	requireDocker(t)
	requireKind(t)

	name := integrationProject("pinned")
	with := withDefaults(t, fmt.Sprintf(`{"driver":"kind","name":%q,"coredns":false,"trust_ca":false}`, name))
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	cli := kindcmd.New(command.Default)
	t.Cleanup(func() {
		assert.NoError(t, cli.Delete(context.WithoutCancel(t.Context()),
			kindcmd.DeleteSpec{Name: name, Kubeconfig: kubeconfig}, io.Discard))
	})
	stale := []plugin.Ownership{{
		Key:      ownershipKeyPrefix + "kind/" + name,
		Identity: []string{"0000000000000000"},
		State:    plugin.OwnershipStateCreated,
	}}

	for _, scope := range []plugin.Scope{plugin.ScopeSetup, plugin.ScopeEnv} {
		bringUp := ensurer(t).Ensure
		if scope == plugin.ScopeEnv {
			bringUp = typed(Step{}).Up
		}
		for _, held := range [][]plugin.Ownership{nil, stale} {
			env := plugin.Env{Project: integrationProject("kind-native"), Workspace: t.TempDir(), Scope: scope}
			created, err := exec.CommandContext(t.Context(), "kind", "create", "cluster",
				"--name", name, "--kubeconfig", kubeconfig, "--wait", "5m").CombinedOutput()
			require.NoError(t, err, "create the native cluster: %s", created)
			nodes, err := cli.GetNodes(t.Context(), name, nil)
			require.NoError(t, err)
			require.Len(t, nodes, 1)
			before, err := dockerClient.Inspect(t.Context(), nodes[0])
			require.NoError(t, err)

			out := &capture{}
			_, err = bringUp(t.Context(), &plugin.UpRequest{Step: "native", Env: env, Config: with, Ownership: held}, out)
			require.NoError(t, err, "%s scope", scope)
			logged := strings.Join(out.stdout, "\n")
			assert.Contains(t, logged, "replacing cluster "+name)
			assert.Contains(t, logged, "creating cluster "+name)
			after, err := dockerClient.Inspect(t.Context(), nodes[0])
			require.NoError(t, err)
			assert.NotEqual(t, before.ID, after.ID, "%s scope must replace the node", scope)
			assert.True(t, after.Running)

			require.NoError(t, typed(Step{}).Down(t.Context(), &plugin.DownRequest{Step: "native", Env: env, Config: with}, &capture{}))
			left, err := cli.GetNodes(t.Context(), name, nil)
			require.NoError(t, err)
			assert.Empty(t, left, "Down must remove the cluster in the %s scope", scope)
		}
	}
}

// TestKindKeepsAPinnedCluster proves that a setup cluster with a pinned name
// is reused with the record that its own Ensure reported, replaced without it,
// and removed by Down.
//
// Tier: integration.
func TestKindKeepsAPinnedCluster(t *testing.T) {
	requireDocker(t)
	requireKind(t)

	c := newSetupCluster(t, dockerClient, plugin.Env{
		Project:   integrationProject("kind-pinned"),
		Workspace: t.TempDir(),
	}, "pinned", fmt.Sprintf(`{"driver":"kind","name":%q,"coredns":false,"trust_ca":false}`, integrationProject("pin")))
	c.createAndReuse(t)
	c.replacesWithoutRecord(t)

	c.downRemoves(t)
}

// TestKindReplacesAPartialCluster proves that a setup cluster with a pinned
// name and only a creating entry, which is what a killed create leaves, is
// replaced by Ensure, and that Down removes the result.
//
// Tier: integration.
func TestKindReplacesAPartialCluster(t *testing.T) {
	requireDocker(t)
	requireKind(t)

	c := newSetupCluster(t, dockerClient, plugin.Env{
		Project:   integrationProject("kind-partial"),
		Workspace: t.TempDir(),
	}, "partial", fmt.Sprintf(`{"driver":"kind","name":%q,"coredns":false,"trust_ca":false}`, integrationProject("partial")))
	require.NoError(t, os.MkdirAll(filepath.Dir(c.kubeconfig), 0o700))
	c.owned = []plugin.Ownership{newClusterRef(config{Driver: driverKind, Name: c.name}, c.env, c.step, nil).creating()}
	created, err := exec.CommandContext(t.Context(), "kind", "create", "cluster",
		"--name", c.name, "--kubeconfig", c.kubeconfig, "--wait", "5m").CombinedOutput()
	require.NoError(t, err, "create the cluster: %s", created)
	nodes := c.nodes(t)
	require.Len(t, nodes, 1)
	c.ids = nodeIDs(t, c.rt, nodes)

	c.ensureReplaces(t, c.with, "creating it did not finish")

	c.downRemoves(t)
}

// setupCluster is one setup-scope cluster that a test drives through Ensure.
type setupCluster struct {
	rt         driverRuntime
	env        plugin.Env
	step       string
	with       []byte
	name       string
	kubeconfig string
	ids        map[string]string
	uid        string

	// owned stands for the record of the supervisor: what the last
	// successful Ensure reported.
	owned []plugin.Ownership
}

// newSetupCluster describes the setup cluster of step, and removes whatever
// is left of it when the test ends, whether or not kevin counts it as its own.
func newSetupCluster(t *testing.T, rt driverRuntime, env plugin.Env, step, with string) *setupCluster {
	t.Helper()
	env.Scope = plugin.ScopeSetup
	c := &setupCluster{rt: rt, env: env, step: step, with: withDefaults(t, with)}
	cfg, err := decode(c.with)
	require.NoError(t, err)
	c.name = clusterName(cfg, env.Project, env.Scope, step)
	c.kubeconfig = filepath.Join(env.Workspace, "kubeconfig", c.name)
	t.Cleanup(func() {
		assert.NoError(t, c.driver(t).Delete(context.WithoutCancel(t.Context()), &capture{}), "remove cluster %s", c.name)
	})
	return c
}

func (c *setupCluster) driver(t *testing.T) driver { //nolint:ireturn // the driver is the seam
	t.Helper()
	cfg, err := decode(c.with)
	require.NoError(t, err)
	drv, err := newDriver(cfg, c.env, c.name, c.kubeconfig, c.rt)
	require.NoError(t, err)
	return drv
}

func (c *setupCluster) nodes(t *testing.T) []string {
	t.Helper()
	nodes, err := c.driver(t).Nodes(t.Context())
	require.NoError(t, err)
	return nodes
}

// ensure runs Ensure once with the with block and the record, which a success
// replaces, and logs the output of a failure.
func (c *setupCluster) ensure(t *testing.T, with []byte) (*capture, error) {
	t.Helper()
	out := &capture{}
	res, err := ensurer(t).Ensure(t.Context(), &plugin.UpRequest{Step: c.step, Env: c.env, Config: with, Ownership: c.owned}, out)
	if err != nil {
		t.Logf("Ensure failed: %v\noutput:\n%s", err, strings.Join(append(out.stdout, out.stderr...), "\n"))
		return out, err
	}
	assert.Equal(t, c.name, res.Outputs["name"].Reveal())
	assert.Equal(t, c.kubeconfig, res.Outputs["kubeconfig"].Reveal())
	assert.ElementsMatch(t, c.nodes(t), strings.Split(res.Outputs["nodes"].Reveal(), ","))
	c.owned = res.Ownership
	return out, nil
}

// createAndReuse creates the cluster with Ensure, puts an object in it, and
// proves that a second Ensure keeps the node containers and the object.
func (c *setupCluster) createAndReuse(t *testing.T) {
	t.Helper()
	require.Empty(t, c.nodes(t), "the cluster must not exist yet")

	out, err := c.ensure(t, c.with)
	require.NoError(t, err, "the first Ensure must create the cluster")
	assert.Contains(t, strings.Join(out.stdout, "\n"), "creating cluster "+c.name)
	nodes := c.nodes(t)
	require.NotEmpty(t, nodes)
	c.ids = nodeIDs(t, c.rt, nodes)
	c.requireRecorded(t)
	c.uid = createMarkerObject(t, c.kubeconfig)

	out, err = c.ensure(t, c.with)
	require.NoError(t, err, "the second Ensure must reuse the cluster")
	assert.Contains(t, strings.Join(out.stdout, "\n"), "reusing cluster "+c.name)
	assert.NotContains(t, strings.Join(out.stdout, "\n"), "creating cluster")
	require.Equal(t, c.ids, nodeIDs(t, c.rt, c.nodes(t)), "reuse must keep the node containers")
	requireMarkerObject(t, c.kubeconfig, c.uid)
}

// requireRecorded fails the test unless the record is one created entry with
// the ID of every node container and a settings digest.
func (c *setupCluster) requireRecorded(t *testing.T) {
	t.Helper()
	require.Len(t, c.owned, 1)
	assert.Equal(t, plugin.OwnershipStateCreated, c.owned[0].State)
	for node, id := range c.ids {
		assert.Contains(t, c.owned[0].Identity, id, "node %s", node)
	}
	assert.Len(t, c.owned[0].Identity, len(c.ids)+1)
	assert.True(t, slices.ContainsFunc(c.owned[0].Identity, func(v string) bool {
		return strings.HasPrefix(v, fingerprintPrefix)
	}), "the record must carry the settings digest")
}

// ensureReplaces runs Ensure with with, and proves that it deleted the cluster
// and created another for the reason why: every node container is new, and the
// data of the old cluster is gone. The cluster then stands for the new with block.
func (c *setupCluster) ensureReplaces(t *testing.T, with []byte, why string) {
	t.Helper()
	out, err := c.ensure(t, with)
	require.NoError(t, err)
	logged := strings.Join(out.stdout, "\n")
	assert.Contains(t, logged, "replacing cluster "+c.name+": "+why)
	assert.Contains(t, logged, "creating cluster "+c.name)
	assert.NotContains(t, logged, "reusing cluster")
	after := nodeIDs(t, c.rt, c.nodes(t))
	for node, id := range after {
		if old, ok := c.ids[node]; ok {
			assert.NotEqual(t, old, id, "node %s must be new", node)
		}
	}
	c.with, c.ids = with, after
	c.requireRecorded(t)
	c.uid = createMarkerObject(t, c.kubeconfig)
}

// replacesWithoutRecord drops the record, and proves that Ensure replaces the
// cluster, since nothing shows what it was made from.
func (c *setupCluster) replacesWithoutRecord(t *testing.T) {
	t.Helper()
	c.owned = nil

	c.ensureReplaces(t, c.with, "kevin has no record of creating it")
}

// replacesChange proves that Ensure with other settings replaces the cluster.
func (c *setupCluster) replacesChange(t *testing.T, with string) {
	t.Helper()

	c.ensureReplaces(t, withDefaults(t, with), "its settings changed")
}

// downRemoves proves that a setup Down with the record removes every node of
// the cluster and its kubeconfig.
func (c *setupCluster) downRemoves(t *testing.T) {
	t.Helper()
	require.NoError(t, typed(Step{}).Down(t.Context(),
		&plugin.DownRequest{Step: c.step, Env: c.env, Config: c.with, Ownership: c.owned}, &capture{}))
	assert.Empty(t, c.nodes(t), "Down must remove every node")
	for node := range c.ids {
		_, err := c.rt.Inspect(t.Context(), node)
		require.ErrorIs(t, err, container.ErrNotFound, "node %s survived Down", node)
	}
	assert.NoFileExists(t, c.kubeconfig)
}

// ensurer returns the Ensure part of the step the way New exposes it.
func ensurer(t *testing.T) plugin.Ensurer { //nolint:ireturn // the SDK contract
	t.Helper()
	e, ok := plugin.Typed(schema, Step{}).(plugin.Ensurer)
	require.True(t, ok, "the step must offer Ensure")
	return e
}

// nodeIDs maps each node to the ID of its container.
func nodeIDs(t *testing.T, rt container.Containers, nodes []string) map[string]string {
	t.Helper()
	ids := make(map[string]string, len(nodes))
	for _, node := range nodes {
		info, err := rt.Inspect(t.Context(), node)
		require.NoError(t, err, "inspect node %s", node)
		require.NotEmpty(t, info.ID)
		ids[node] = info.ID
	}
	return ids
}

// markerObject is the configmap that stands for the data of a cluster.
const markerObject = "persist-check"

// createMarkerObject puts the marker configmap in the cluster with the
// kubectl of the host, and returns its UID.
func createMarkerObject(t *testing.T, kubeconfig string) string {
	t.Helper()
	hostKubectl(t, kubeconfig, "create", "configmap", markerObject, "--from-literal=v=1")
	uid := hostKubectl(t, kubeconfig, "get", "configmap", markerObject, "-o", "jsonpath={.metadata.uid}")
	require.NotEmpty(t, uid)
	return uid
}

// requireMarkerObject fails the test unless the cluster still holds the same
// marker configmap with its data.
func requireMarkerObject(t *testing.T, kubeconfig, uid string) {
	t.Helper()
	got := hostKubectl(t, kubeconfig, "get", "configmap", markerObject, "-o", "jsonpath={.metadata.uid} {.data.v}")
	require.Equal(t, uid+" 1", got, "the data of the cluster must survive")
}

// hostKubectl runs the kubectl of the host against kubeconfig.
func hostKubectl(t *testing.T, kubeconfig string, args ...string) string {
	t.Helper()
	full := append([]string{"--kubeconfig", kubeconfig, "--request-timeout=30s"}, args...)
	out, err := exec.CommandContext(t.Context(), "kubectl", full...).Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		require.NoError(t, err, "kubectl %v: %s", args, exit.Stderr)
	}
	require.NoError(t, err, "kubectl %v", args)
	return strings.TrimSpace(string(out))
}

// upLogged runs Up once and includes subprocess diagnostics on failure.
func upLogged(t *testing.T, req *plugin.UpRequest) (*plugin.Result, error) {
	t.Helper()
	out := &capture{}
	res, err := typed(Step{}).Up(t.Context(), req, out)
	if err != nil {
		t.Logf("Up failed: %v\noutput:\n%s", err, strings.Join(append(out.stdout, out.stderr...), "\n"))
	}
	return res, err
}

func integrationProject(prefix string) string { return prefix + "-it-" + uuid.NewString()[:8] }

func (s *KindSuite) configJSON() string {
	return fmt.Sprintf(`{"driver":"kind","expose":{"apiserver":{"address":"kubernetes.default.svc:443"}},"mounts":[{"host":%q,"container":"/mnt/all"}],"kind":{"control_plane":{"extraMounts":[{"hostPath":%q,"containerPath":"/mnt/cp"}]}},"workers":{"worker":{"image":%q}}}`, s.allDir, s.cpDir, "kindest/node:v1.34.0")
}

// TestNodeSettings proves node-level settings reach a real cluster: a
// mount lands in every node, control_plane extraMounts land on the control
// plane alone, and a worker's own image applies to that node only.
func (s *KindSuite) TestNodeSettings() {
	t := s.T()
	const workerImage = "kindest/node:v1.34.0"
	nodes := strings.Split(s.up.Outputs["nodes"].Reveal(), ",")
	require.Len(t, nodes, 2)
	image := func(node string) string {
		out, inspectErr := exec.CommandContext(t.Context(), "docker", "inspect", "--format", "{{.Config.Image}}", node).Output()
		require.NoError(t, inspectErr, "node %s", node)
		return strings.TrimSpace(string(out))
	}
	for _, node := range nodes {
		out, execErr := dockerClient.Exec(t.Context(), node, "cat", "/mnt/all/all.txt")
		require.NoError(t, execErr, "node %s", node)
		assert.Equal(t, "from the host", strings.TrimSpace(out), "node %s", node)

		controlPlane := strings.HasSuffix(node, "-control-plane")
		out, execErr = dockerClient.Exec(t.Context(), node, "cat", "/mnt/cp/cp.txt")
		if controlPlane {
			require.NoError(t, execErr, "node %s", node)
			assert.Equal(t, "control plane only", strings.TrimSpace(out), "node %s", node)
		} else {
			require.Error(t, execErr, "extraMounts on the control plane must not reach %s", node)
		}
		assert.Equal(t, !controlPlane, image(node) == workerImage, "only the worker runs %s, node %s", workerImage, node)
	}
}

// TestKindDownIsIdempotent proves that Down on a cluster that never existed
// is not an error, because the supervisor calls Down for every step of the
// setup scope, present or not.
func TestKindDownIsIdempotent(t *testing.T) {
	requireDocker(t)
	requireKind(t)

	project := integrationProject("kind-absent")
	name := clusterName(config{}, project, plugin.ScopeEnv, kindStepName)
	out := &capture{}
	err := typed(Step{}).Down(t.Context(), &plugin.DownRequest{
		Step:   kindStepName,
		Config: withDefaults(t, `{"driver":"kind"}`),
		Env: plugin.Env{
			Project:   project,
			Scope:     plugin.ScopeEnv,
			Workspace: t.TempDir(),
		},
	}, out)

	require.NoError(t, err)
	assert.Contains(t, strings.Join(out.stdout, "\n"), "removing cluster "+name)
}
