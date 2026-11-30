//go:build integration

package kubernetes

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
	s.clusterName = s.project + "-cluster"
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
		Env:    plugin.Env{Project: s.project, Workspace: s.workspace},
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
		Step: kindStepName,
		Env: plugin.Env{
			Project:   s.project,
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
	_, err = typed(Step{}).Up(t.Context(), req, out)
	s.Require().ErrorIs(err, ErrStoppedNodes)
	s.Contains(err.Error(), s.clusterName)
	s.Contains(err.Error(), "start the cluster again or run kevin teardown and run again")
	for _, node := range after {
		s.Contains(err.Error(), node)
		info, inspectErr := dockerClient.Inspect(t.Context(), node)
		s.Require().NoError(inspectErr)
		s.False(info.Running, "Up must not start the node")
	}
	kept, err := dockerClient.Inspect(t.Context(), after[0])
	s.Require().NoError(err)
	s.Equal(beforeInfo.ID, kept.ID, "refusing reuse must leave the cluster intact")
	s.NotContains(strings.Join(out.stdout, "\n"), "reusing cluster")

	s.Require().NoError(os.WriteFile(configMarkerFile(res.Outputs["kubeconfig"].Reveal()), []byte("stale"), 0o600))
	_, err = typed(Step{}).Up(t.Context(), req, &capture{})
	s.Require().NoError(err, "a stale fingerprint must replace even a stopped cluster")
	replaced, err := dockerClient.Inspect(t.Context(), after[0])
	s.Require().NoError(err)
	s.NotEqual(beforeInfo.ID, replaced.ID)
	s.True(replaced.Running)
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
	out := &capture{}
	err := typed(Step{}).Down(t.Context(), &plugin.DownRequest{
		Step:   "cluster",
		Config: withDefaults(t, `{"driver":"kind"}`),
		Env: plugin.Env{
			Project:   project,
			Workspace: t.TempDir(),
		},
	}, out)

	require.NoError(t, err)
	assert.Contains(t, strings.Join(out.stdout, "\n"), "removing cluster "+project+"-cluster")
}
