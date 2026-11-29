//go:build integration

package relay_test

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/container/podman"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/internal/relay/portforward"
	"github.com/kevin-env/kevin/internal/relay/relaytest"
	"github.com/kevin-env/kevin/plugin"
)

// PodmanSuite drives the relay against a real, rootless podman.
//
// Tier: integration.
type PodmanSuite struct {
	suite.Suite

	client podman.Client
}

func TestPodmanSuite(t *testing.T) { suite.Run(t, new(PodmanSuite)) }

func (s *PodmanSuite) SetupSuite() {
	if err := s.client.Available(s.T().Context()); err != nil {
		s.T().Skip("podman is unavailable:", err)
	}
}

// TestUDPHostPorts proves that the relay starts on Podman with a UDP host
// port range, publishes each pool port on its own port inside it, and that a
// datagram round-trips through the pool.
func (s *PodmanSuite) TestUDPHostPorts() {
	t := s.T()
	client := s.client
	relaytest.UseDevImage(t, plugin.EnginePodman)

	// Build the range from a port the OS just handed out, so the test does
	// not depend on a fixed band.
	var lc net.ListenConfig
	probe, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	require.NoError(t, err)
	base := probe.LocalAddr().(*net.UDPAddr).Port //nolint:errcheck // a UDP listener has a UDPAddr
	require.NoError(t, probe.Close())
	low := min(base, 65535-200)
	t.Setenv(relay.UDPHostPortsEnvVar, fmt.Sprintf("%d-%d", low, low+199))
	t.Setenv(relay.UDPPoolSizeEnvVar, "4")

	ctx := context.WithoutCancel(t.Context())
	project := "relay-it-" + uuid.NewString()[:8]
	network := "kevin-" + project
	echo := "kevin-" + project + "-echo"
	t.Cleanup(func() {
		assert.NoError(t, client.Remove(ctx, echo))
		assert.NoError(t, client.Remove(ctx, "kevin-"+project+"-relay"))
		assert.NoError(t, client.NetworkRemove(ctx, network))
	})
	require.NoError(t, client.NetworkCreate(t.Context(), network, container.NetworkOptions{
		Labels: map[string]string{container.LabelProject: project},
	}))

	_, err = client.Run(t.Context(), container.RunSpec{
		Image:   "docker.io/alpine/socat@sha256:5aa280c6fc5bee94dbd2bbdf2a58d30f50396eaa110be84b03636945b157ae68",
		Name:    echo,
		Network: network,
		Labels:  map[string]string{container.LabelProject: project},
		Cmd:     []string{"UDP4-RECVFROM:5000,fork", "EXEC:/bin/cat"},
	})
	require.NoError(t, err)

	r, err := relay.Start(t.Context(), client, relay.Options{
		Project:   project,
		Network:   network,
		Domain:    relayDomain,
		ProxyAddr: "127.0.0.1:18080",
		Image:     relay.Ref(""),
		Authority: newTestAuthority(t),
	})
	require.NoError(t, err)

	addrs := r.SOCKS5UDPAddrs()
	require.Len(t, addrs, 4)
	hostPorts := map[int]bool{}
	for _, addr := range addrs {
		_, port, splitErr := net.SplitHostPort(addr)
		require.NoError(t, splitErr)
		p, atoiErr := strconv.Atoi(port)
		require.NoError(t, atoiErr)
		assert.GreaterOrEqual(t, p, low, "the pool port must stay in the configured range")
		assert.LessOrEqual(t, p, low+199)
		hostPorts[p] = true
	}
	assert.Len(t, hostPorts, 4, "each pool port must publish on its own host port")

	fwd, err := portforward.StartUDP(t.Context(), portforward.Spec{
		Name:          "echo",
		Relay:         r.SOCKS5Addr(),
		Target:        echo + ":5000",
		RelayUDPAddrs: addrs,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fwd.Close() })

	var d net.Dialer
	conn, err := d.DialContext(t.Context(), "udp", fwd.Addr().String())
	require.NoError(t, err)
	defer conn.Close() //nolint:errcheck // a UDP socket close has nothing to report
	buf := make([]byte, 64)
	var got string
	for range 10 {
		require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))
		_, err = conn.Write([]byte("ping"))
		require.NoError(t, err)
		if n, readErr := conn.Read(buf); readErr == nil {
			got = string(buf[:n])
			break
		}
	}
	assert.Equal(t, "ping", got)
	require.NoError(t, r.Close())
}
