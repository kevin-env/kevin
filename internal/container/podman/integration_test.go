//go:build integration

package podman

import (
	"context"
	"net/netip"
	"os/exec"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/container/containertest"
)

func TestRuntimeSuite(t *testing.T) {
	suite.Run(t, &containertest.RuntimeSuite{Runtime: Client{}, Binary: "podman", RemoveImage: func(t *testing.T, image string) {
		t.Helper()
		out, err := exec.CommandContext(context.WithoutCancel(t.Context()), "podman", "image", "rm", image).CombinedOutput()
		assert.NoError(t, err, "%s", out)
	}})
}

// TestRouteMetricKeepsTheFirstDefaultRoute proves that a network with a
// route metric does not take the default route from the network a container
// joined first, which an equal metric would let it do.
//
// Tier: integration.
func TestRouteMetricKeepsTheFirstDefaultRoute(t *testing.T) {
	ctx := context.WithoutCancel(t.Context())
	client := Client{}
	if err := client.Available(ctx); err != nil {
		t.Skip("podman is unavailable:", err)
	}
	id := uuid.NewString()[:8]
	first, second, node := "kevin-metric-first-"+id, "kevin-metric-second-"+id, "kevin-metric-node-"+id
	t.Cleanup(func() {
		assert.NoError(t, client.Remove(ctx, node))
		assert.NoError(t, client.NetworkRemove(ctx, first))
		assert.NoError(t, client.NetworkRemove(ctx, second))
	})

	require.NoError(t, client.NetworkCreate(ctx, first, container.NetworkOptions{}))
	require.NoError(t, client.NetworkCreate(ctx, second, container.NetworkOptions{RouteMetric: 500}))
	_, err := client.Output(ctx, nil, "run", "-d", "--name", node, "--network", first, "docker.io/library/busybox:1.37", "sleep", "300")
	require.NoError(t, err)
	subnet, err := client.NetworkSubnet(ctx, second)
	require.NoError(t, err)
	require.NoError(t, client.NetworkConnectAt(ctx, second, node, subnet.Masked().Addr().Next().Next().Next()))

	firstGateway, err := client.NetworkGateway(ctx, first)
	require.NoError(t, err)
	secondGateway, err := client.NetworkGateway(ctx, second)
	require.NoError(t, err)
	routes, err := client.Exec(ctx, node, "ip", "route", "show", "default")
	require.NoError(t, err)

	for gateway, metric := range map[netip.Addr]string{firstGateway.V4: "metric 100", secondGateway.V4: "metric 500"} {
		var line string
		for l := range strings.SplitSeq(routes, "\n") {
			if strings.Contains(l, "via "+gateway.String()+" ") {
				line = l
			}
		}
		assert.NotEmpty(t, line, "a default route per network")
		assert.Contains(t, line, metric)
	}
}
