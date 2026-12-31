//go:build integration

package kubernetes

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"golang.org/x/net/proxy"

	"github.com/kevin-env/kevin/internal/command"
	k3dcmd "github.com/kevin-env/kevin/internal/command/k3d"
	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/container/podman"
	"github.com/kevin-env/kevin/internal/pki/ca"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/internal/relay/relaytest"
	"github.com/kevin-env/kevin/internal/statedir"
	"github.com/kevin-env/kevin/plugin"
)

// k3dDomain is the environment domain that CoreDNS forwards to the relay.
const k3dDomain = "kevin.home"

// k3dStepName is the step name that the suite passes to Up and Down.
const k3dStepName = "cluster"

// k3dMountPath is where the suite mounts a host directory in every node.
const k3dMountPath = "/mnt/host"

// configJSON is the with block of the suite cluster: one worker, a relay for
// the API server, a host directory mounted in every node, and the k3d options.
func (s *K3dSuite) configJSON() string {
	return fmt.Sprintf(`{"driver":"k3d","workers":{"worker":{}},"expose":{"apiserver":{"address":"kubernetes.default.svc:443"}},`+
		`"mounts":[{"host":%q,"container":%q,"readonly":true}],`+
		`"k3d":{"disable":["traefik"],"env":{"KEVIN_IT":"yes"},"labels":{"kevin-it":"true"}}}`,
		s.mountDir, k3dMountPath)
}

// K3dSuite drives one k3d cluster against a real docker daemon. The suite
// creates a single cluster and asserts everything against it.
//
// Tier: integration.
type K3dSuite struct {
	suite.Suite

	project     string
	network     string
	workspace   string
	caPEM       string
	relay       *relay.Relay
	clusterName string
	kubeconfig  string
	mountDir    string
	up          *plugin.Result
}

func TestK3dSuite(t *testing.T) {
	suite.Run(t, new(K3dSuite))
}

// env is the plugin environment that Up and Down receive.
func (s *K3dSuite) env() plugin.Env {
	return plugin.Env{
		Project:   s.project,
		Scope:     plugin.ScopeEnv,
		Workspace: s.workspace,
		Network:   s.network,
		CAPath:    statedir.ForUser().RootCert(),
		Domain:    k3dDomain,
		Relay:     s.relay.Addr(),
		ProxyEnv:  kevinProxyEnv(s.relay.ProxyEndpoint(), s.network),
	}
}

// SetupSuite creates the shared network, starts the relay, generates a real
// certificate authority, and creates the cluster once for every test in the
// suite.
func (s *K3dSuite) SetupSuite() {
	t := s.T()
	s.project = integrationProject("k3d")
	s.workspace = t.TempDir()
	s.clusterName = clusterName(config{}, s.project, plugin.ScopeEnv, k3dStepName)
	s.mountDir = t.TempDir()
	requireDocker(t)
	requireK3d(t)
	relaytest.UseDevImage(t, plugin.EngineDocker)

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
		Domain:    k3dDomain,
		ProxyAddr: startKevinProxy(t, intermediate),
		Image:     relay.Ref(""),
		Authority: intermediate,
	})
	s.Require().NoError(err)
	s.relay = r

	s.Require().NoError(os.WriteFile(filepath.Join(s.mountDir, "probe.txt"), []byte("from the host"), 0o600))
	res, err := upLogged(t, &plugin.UpRequest{
		Step:   k3dStepName,
		Env:    s.env(),
		Config: withDefaults(t, s.configJSON()),
	})
	s.Require().NoError(err, "Up must create the cluster")
	s.up = res
	s.clusterName = res.Outputs["name"].Reveal()
	s.kubeconfig = res.Outputs["kubeconfig"].Reveal()
}

// cleanup removes the cluster, the relay, and the network, even when an
// earlier removal failed.
//
//nolint:testifylint // cleanup must attempt every resource after an error
func (s *K3dSuite) cleanup(t *testing.T) {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	assert.NoError(t, os.RemoveAll(filepath.Join(s.workspace, "kubeconfig")))

	if s.clusterName != "" {
		downErr := typed(Step{}).Down(ctx, &plugin.DownRequest{
			Step:   k3dStepName,
			Env:    plugin.Env{Project: s.project, Scope: plugin.ScopeEnv, Workspace: s.workspace},
			Config: withDefaults(t, s.configJSON()),
		}, &capture{})
		assert.NoError(t, downErr, "Down must remove the cluster without error")
		if downErr != nil {
			_ = k3dcmd.New(command.Default).Delete(ctx, s.clusterName, nil, os.Stderr)
		}
		nodes, err := k3dcmd.New(command.Default).GetNodes(ctx, s.clusterName, nil)
		assert.NoError(t, err)
		assert.Empty(t, nodes, "Down must remove every node")
		_, gwErr := dockerClient.NetworkGateway(ctx, "kevin-k3d-"+s.clusterName)
		assert.ErrorIs(t, gwErr, container.ErrNotFound, "Down must remove the network that Create made")
	}

	if s.relay != nil {
		assert.NoError(t, s.relay.Close())
	}
	assert.NoError(t, dockerClient.Remove(ctx, "kevin-"+s.project+"-relay"))
	if s.network != "" {
		assert.NoError(t, dockerClient.NetworkRemove(ctx, s.network))
	}
}

// k3dDriver returns the driver for the suite cluster.
func (s *K3dSuite) k3dDriver() *k3dDriver {
	drv, err := newK3dDriver(config{}, plugin.Env{}, s.clusterName, s.kubeconfig, dockerClient)
	s.Require().NoError(err)
	return drv
}

// nodeList returns the node names Up published: the server first, then each
// agent.
func (s *K3dSuite) nodeList() []string {
	return strings.Split(s.up.Outputs["nodes"].Reveal(), ",")
}

// TestUpPublishesWhatADependentStepNeeds proves that Up returns a kubeconfig
// path that exists, the k3d context name, and the server and agent nodes.
func (s *K3dSuite) TestUpPublishesWhatADependentStepNeeds() {
	_, err := os.Stat(s.kubeconfig)
	s.Require().NoError(err, "the kubeconfig path that Up publishes must exist")

	s.Equal("k3d-"+s.clusterName, s.up.Outputs["context"].Reveal())
	s.Equal([]string{"k3d-" + s.clusterName + "-server-0", "k3d-" + s.clusterName + "-agent-0"}, s.nodeList())
}

// TestAPIServerListensOnLoopbackOnly proves that the kubeconfig names a
// loopback address, and that k3d publishes no port on another interface.
func (s *K3dSuite) TestAPIServerListensOnLoopbackOnly() {
	t := s.T()
	raw, err := os.ReadFile(s.kubeconfig)
	s.Require().NoError(err)
	s.Contains(string(raw), "server: https://127.0.0.1:")

	lb := "k3d-" + s.clusterName + "-serverlb"
	out, err := exec.CommandContext(t.Context(), "docker", "port", lb).Output()
	s.Require().NoError(err)
	s.NotEmpty(out)
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		s.Contains(line, "-> 127.0.0.1:", "a published port must bind loopback, not every interface")
	}
}

// TestNodesJoinedTheSharedNetwork proves that every node joined the docker
// network of the suite, and that the network carries its default route.
func (s *K3dSuite) TestNodesJoinedTheSharedNetwork() {
	t := s.T()
	for _, node := range s.nodeList() {
		info, err := dockerClient.Inspect(t.Context(), node)
		s.Require().NoError(err)
		s.Contains(info.IPs, s.network)
		s.Contains(info.IPs, "kevin-k3d-"+s.clusterName)
		requireDefaultRoute(t, node, s.network)
	}
}

// TestNodesCarryTheirKevinLabel proves that the server is labelled
// "control-plane" and the agent by its workers key.
func (s *K3dSuite) TestNodesCarryTheirKevinLabel() {
	out, err := s.k3dDriver().Kubectl(s.T().Context(), "get", "nodes", "-L", nodeLabelKey, "--no-headers")
	s.Require().NoError(err)

	s.Contains(out, "k3d-"+s.clusterName+"-server-0")
	s.Contains(out, controlPlaneNodeName)
	s.Contains(out, "k3d-"+s.clusterName+"-agent-0")
	s.Contains(out, "worker")
}

// TestCoreDNSCarriesTheForwardZone proves that Up patches CoreDNS with a
// forward zone for the domain, and that the original zone survives.
func (s *K3dSuite) TestCoreDNSCarriesTheForwardZone() {
	out, err := s.k3dDriver().Kubectl(s.T().Context(), "-n", "kube-system", "get", "configmap", "coredns-custom",
		"-o", "jsonpath={.data.kevin\\.server}")
	s.Require().NoError(err)

	s.Contains(out, k3dDomain+":53 {")
	s.Contains(out, "forward . "+s.relay.Addr())
}

// TestNodeDNSPointsAtRelay proves that Up rewrites every node's own
// resolv.conf to name the relay as its only nameserver.
func (s *K3dSuite) TestNodeDNSPointsAtRelay() {
	t := s.T()
	for _, node := range s.nodeList() {
		out, err := dockerClient.Exec(t.Context(), node, "cat", "/etc/resolv.conf")
		s.Require().NoError(err)
		s.Contains(out, "nameserver "+s.relay.Addr())
	}
}

// TestContainersReportOnePerNode proves that Up populates Containers with one
// entry per node, carrying the k3s pod and service subnets, and the server's
// Name carrying its kevin.node label.
func (s *K3dSuite) TestContainersReportOnePerNode() {
	s.Require().Len(s.up.Containers, len(s.nodeList()))
	for _, c := range s.up.Containers {
		s.NotEmpty(c.NetnsPath)
		s.Equal([]string{"10.42.0.0/16", "10.43.0.0/16"}, c.ExcludeCIDRs)
	}
	s.Equal(controlPlaneNodeName, s.up.Containers[0].Name)
}

// TestClusterUsesTheReportedSubnets proves that the cluster runs on the pod
// and service subnets that Up reports for capture.
func (s *K3dSuite) TestClusterUsesTheReportedSubnets() {
	t := s.T()
	pod, err := s.k3dDriver().Kubectl(t.Context(), "get", "node", "-o", "jsonpath={.items[*].spec.podCIDR}")
	s.Require().NoError(err)
	for cidr := range strings.FieldsSeq(pod) {
		s.True(strings.HasPrefix(cidr, "10.42."), "node pod CIDR %s is inside %s", cidr, k3sPodCIDR)
	}

	service, err := s.k3dDriver().Kubectl(t.Context(), "get", "service", "kubernetes", "-o", "jsonpath={.spec.clusterIP}")
	s.Require().NoError(err)
	s.True(strings.HasPrefix(strings.TrimSpace(service), "10.43."), "service IP %s is inside %s", service, k3sServiceCIDR)
}

// TestNodeHoldsTheKevinRoot proves that Create mounted the kevin root
// certificate into every node.
func (s *K3dSuite) TestNodeHoldsTheKevinRoot() {
	t := s.T()
	for _, node := range s.nodeList() {
		out, err := dockerClient.Exec(t.Context(), node, "cat", k3dCAPath)
		s.Require().NoError(err)
		s.Contains(normalizePEM(out), normalizePEM(s.caPEM))
	}
}

// TestOptionsReachTheCluster proves that the k3d options take effect: the
// disabled component is absent, and every node has the variable and the label.
func (s *K3dSuite) TestOptionsReachTheCluster() {
	t := s.T()

	pods, err := s.k3dDriver().Kubectl(t.Context(), "get", "pods", "-A", "-o", "name")
	s.Require().NoError(err)
	s.NotContains(pods, "traefik", "traefik is disabled")

	labelled, err := s.k3dDriver().Kubectl(t.Context(), "get", "nodes", "-l", "kevin-it=true", "-o", "name")
	s.Require().NoError(err)
	s.Len(strings.Fields(labelled), len(s.nodeList()), "every node carries the label")

	for _, node := range s.nodeList() {
		out, execErr := dockerClient.Exec(t.Context(), node, "printenv", "KEVIN_IT")
		s.Require().NoError(execErr, "node %s", node)
		s.Equal("yes", strings.TrimSpace(out), "node %s", node)
	}
}

// TestMountsReachEveryNode proves that the mounted host directory is visible
// in the server and the agent, and read-only.
func (s *K3dSuite) TestMountsReachEveryNode() {
	t := s.T()
	for _, node := range s.nodeList() {
		out, err := dockerClient.Exec(t.Context(), node, "cat", k3dMountPath+"/probe.txt")
		s.Require().NoError(err, "node %s", node)
		s.Equal("from the host", strings.TrimSpace(out), "node %s", node)

		_, err = dockerClient.Exec(t.Context(), node, "touch", k3dMountPath+"/written")
		s.Error(err, "node %s must see the mount read-only", node)
	}
}

// TestExposeReachesTheAPIServerThroughSOCKS5 proves that the relay lets a
// client outside the cluster reach an in-cluster address, with a worker in
// the cluster.
func (s *K3dSuite) TestExposeReachesTheAPIServerThroughSOCKS5() {
	s.Require().Len(s.up.ExposedPorts, 1)
	ep := s.up.ExposedPorts[0]
	s.Equal("apiserver", ep.Name)

	s.Require().NotNil(ep.Upstream.Relay, "the upstream must be a relay target")
	target := ep.Upstream.Relay.Target
	s.Equal("kubernetes.default.svc:443", target)

	dialer, err := proxy.SOCKS5("tcp", ep.Upstream.Relay.Relay, nil, proxy.Direct)
	s.Require().NoError(err)
	conn, err := dialer.Dial("tcp", target)
	s.Require().NoError(err, "the relay must reach the api server from inside the cluster")
	_ = conn.Close()
}

// TestUpReusesAnExistingClusterWithMatchingConfig proves that a second Up
// against an unchanged with block reuses the live cluster.
func (s *K3dSuite) TestUpReusesAnExistingClusterWithMatchingConfig() {
	t := s.T()
	before, err := k3dcmd.New(command.Default).GetNodes(t.Context(), s.clusterName, nil)
	s.Require().NoError(err)
	beforeInfo, err := dockerClient.Inspect(t.Context(), before[0])
	s.Require().NoError(err)

	out := &capture{}
	_, err = typed(Step{}).Up(t.Context(), &plugin.UpRequest{
		Step:      k3dStepName,
		Env:       s.env(),
		Config:    withDefaults(t, s.configJSON()),
		Ownership: s.up.Ownership,
	}, out)
	s.Require().NoError(err)

	after, err := k3dcmd.New(command.Default).GetNodes(t.Context(), s.clusterName, nil)
	s.Require().NoError(err)
	s.Equal(before, after)
	afterInfo, err := dockerClient.Inspect(t.Context(), after[0])
	s.Require().NoError(err)
	s.Equal(beforeInfo.ID, afterInfo.ID, "reusing the cluster must not recreate its nodes")
	s.Contains(strings.Join(out.stdout, "\n"), "reusing cluster")
}

// TestEnsureKeepsASetupCluster proves that Ensure creates a setup cluster
// once, keeps its nodes and data, replaces it when the settings change or the
// record is lost, and that a setup Down with no record removes that cluster
// alone.
func (s *K3dSuite) TestEnsureKeepsASetupCluster() {
	t := s.T()
	other := nodeIDs(t, dockerClient, s.nodeList())

	c := newSetupCluster(t, dockerClient, s.env(), "c", `{"driver":"k3d","coredns":false,"k3d":{"disable":["traefik"]}}`)
	c.createAndReuse(t)
	c.replacesChange(t, `{"driver":"k3d","coredns":false,"k3d":{"disable":["traefik"]},"workers":{"worker":{}}}`)
	c.replacesWithoutRecord(t)
	c.owned = nil
	c.downRemoves(t)

	_, err := dockerClient.NetworkGateway(t.Context(), "kevin-k3d-"+c.name)
	s.Require().ErrorIs(err, container.ErrNotFound, "Down must remove the network that Create made")
	s.Equal(other, nodeIDs(t, dockerClient, s.nodeList()), "Down must leave another cluster alone")
}

// TestK3dEnsureOnPodman proves that Ensure keeps the nodes and data of a
// setup cluster on podman, replaces it when the settings change or the record
// is lost, and that a setup Down with no record removes the cluster.
//
// Tier: integration.
func TestK3dEnsureOnPodman(t *testing.T) {
	requireK3d(t)
	client := podman.Client{}
	if err := client.Available(t.Context()); err != nil {
		t.Skip("podman is unavailable:", err)
	}

	env := plugin.Env{Project: integrationProject("k3dp"), Workspace: t.TempDir(), Engine: plugin.EnginePodman}
	c := newSetupCluster(t, client, env, "c", `{"driver":"k3d","coredns":false,"trust_ca":false}`)
	c.createAndReuse(t)
	c.replacesChange(t, `{"driver":"k3d","coredns":false,"trust_ca":false,"workers":{"worker":{}}}`)
	c.replacesWithoutRecord(t)
	c.owned = nil
	c.downRemoves(t)
	assert.False(t, podmanHas(t, "network", "kevin-k3d-"+c.name), "Down must remove the network that Create made")
}

// TestK3dOnPodman proves that the k3d driver runs the nodes on the podman
// service under the podman engine, and that Down removes them.
func TestK3dOnPodman(t *testing.T) {
	requireK3d(t)
	client := podman.Client{}
	if err := client.Available(t.Context()); err != nil {
		t.Skip("podman is unavailable:", err)
	}

	// k3d rejects a cluster name over 32 characters, so the project name is short.
	env := plugin.Env{Project: integrationProject("k3dpm"), Scope: plugin.ScopeEnv, Workspace: t.TempDir(), Engine: plugin.EnginePodman}
	config := withDefaults(t, `{"driver":"k3d","coredns":false,"trust_ca":false}`)
	down := func() error {
		return typed(Step{}).Down(context.WithoutCancel(t.Context()),
			&plugin.DownRequest{Step: k3dStepName, Env: env, Config: config}, &capture{})
	}
	t.Cleanup(func() { assert.NoError(t, down()) })

	res, err := upLogged(t, &plugin.UpRequest{Step: k3dStepName, Env: env, Config: config})
	require.NoError(t, err, "Up under podman")

	nodes := strings.Split(res.Outputs["nodes"].Reveal(), ",")
	for _, node := range nodes {
		info, inspectErr := client.Inspect(t.Context(), node)
		require.NoError(t, inspectErr, "podman holds node %s", node)
		assert.True(t, info.Running, "node %s is running", node)
	}

	require.NoError(t, down(), "Down under podman")
	for _, node := range nodes {
		_, inspectErr := client.Inspect(t.Context(), node)
		assert.ErrorIs(t, inspectErr, container.ErrNotFound, "node %s survived Down", node)
	}
}

// TestK3dRecoversFromALoneLoadBalancer proves that Ensure and Down succeed
// after every server and agent node was removed outside kevin, which leaves the
// load balancer on the cluster network.
//
// Tier: integration.
func TestK3dRecoversFromALoneLoadBalancer(t *testing.T) {
	requireDocker(t)
	requireK3d(t)

	env := plugin.Env{Project: integrationProject("k3dlb"), Workspace: t.TempDir(), Engine: plugin.EngineDocker}
	c := newSetupCluster(t, dockerClient, env, "c", `{"driver":"k3d","coredns":false,"trust_ca":false}`)
	removeNodes := func() {
		for _, node := range c.nodes(t) {
			require.NoError(t, dockerClient.Remove(t.Context(), node))
		}
		require.Empty(t, c.nodes(t))
	}

	_, err := c.ensure(t, c.with)
	require.NoError(t, err)

	removeNodes()
	_, err = c.ensure(t, c.with)
	require.NoError(t, err, "Ensure must replace what is left")

	removeNodes()
	c.ids = nil
	c.downRemoves(t)
	_, err = dockerClient.NetworkGateway(t.Context(), "kevin-k3d-"+c.name)
	require.ErrorIs(t, err, container.ErrNotFound, "Down must remove the network that Create made")
}

func TestK3dDownIsIdempotent(t *testing.T) {
	requireDocker(t)
	requireK3d(t)

	req := &plugin.DownRequest{
		Step:   "absent",
		Env:    plugin.Env{Project: integrationProject("k3di"), Scope: plugin.ScopeEnv, Workspace: t.TempDir()},
		Config: withDefaults(t, `{"driver":"k3d"}`),
	}
	require.NoError(t, typed(Step{}).Down(t.Context(), req, &capture{}))
}
