//go:build integration

package relay_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/internal/relay/relaytest"
	"github.com/kevin-env/kevin/plugin"
)

// relayDomain is the environment domain that the relay answers for.
const relayDomain = "kevin.home"

// RelaySuite drives one relay container against a real docker daemon.
//
// Tier: integration.
type RelaySuite struct {
	suite.Suite

	project string
	network string
	relay   *relay.Relay
}

func TestRelaySuite(t *testing.T) {
	suite.Run(t, new(RelaySuite))
}

// SetupSuite creates the shared network and starts the relay once for every
// test in the suite.
func (s *RelaySuite) SetupSuite() {
	t := s.T()
	if err := dockerClient.Available(t.Context()); err != nil {
		t.Skip("docker is unavailable:", err)
	}
	relaytest.UseDevImage(t, plugin.EngineDocker)

	s.project = "relay-it-" + uuid.NewString()[:8]
	s.network = "kevin-" + s.project
	t.Cleanup(func() {
		if s.relay != nil {
			assert.NoError(t, s.relay.Close())
		}
		assert.NoError(t, dockerClient.Remove(context.WithoutCancel(t.Context()), s.containerName()))
		assert.NoError(t, dockerClient.NetworkRemove(context.WithoutCancel(t.Context()), s.network))
	})
	s.Require().NoError(dockerClient.NetworkCreate(t.Context(), s.network, container.NetworkOptions{
		Labels: map[string]string{container.LabelProject: s.project},
	}))

	r, err := relay.Start(t.Context(), dockerClient, relay.Options{
		Project:   s.project,
		Network:   s.network,
		Domain:    relayDomain,
		ProxyAddr: "127.0.0.1:18080",
		Image:     relay.Ref(""),
		Authority: newTestAuthority(t),
	})
	s.Require().NoError(err)
	s.relay = r
}

func (s *RelaySuite) containerName() string {
	return "kevin-" + s.project + "-relay"
}

// TestAddrIsRoutableOnTheNetwork proves that Addr reports the address that
// the relay container carries on the shared network.
func (s *RelaySuite) TestAddrIsRoutableOnTheNetwork() {
	t := s.T()
	info, err := dockerClient.Inspect(t.Context(), s.containerName())
	s.Require().NoError(err)

	s.Equal(info.IPs[s.network], s.relay.Addr(),
		"Addr must report the container address on the shared network")
	s.Regexp(`^\d+\.\d+\.\d+\.\d+$`, s.relay.Addr())
}

// TestSOCKS5AddrIsPublishedOnLoopback proves that SOCKS5Addr reports the
// real published address of the relay's SOCKS5 gateway, against the actual
// kevin-relay image - relay_test.go's TestStartAndClose checks the same
// thing against a fixture image that never runs the real binary.
func (s *RelaySuite) TestSOCKS5AddrIsPublishedOnLoopback() {
	t := s.T()
	info, err := dockerClient.Inspect(t.Context(), s.containerName())
	s.Require().NoError(err)

	s.Equal(info.Ports["1080/tcp"], s.relay.SOCKS5Addr(),
		"SOCKS5Addr must report the loopback address docker published the gateway on")
	s.Regexp(`^127\.0\.0\.1:\d+$`, s.relay.SOCKS5Addr())
}

// TestRelayAnswersDNSForANameUnderTheDomain proves that a workload on the
// shared network resolves a name under the domain to the relay address.
func (s *RelaySuite) TestRelayAnswersDNSForANameUnderTheDomain() {
	t := s.T()
	ctx := t.Context()

	name := s.project + "-nslookup"
	t.Cleanup(func() { assert.NoError(t, dockerClient.Remove(context.WithoutCancel(t.Context()), name)) })
	_, err := dockerClient.Run(ctx, container.RunSpec{
		Image:   "busybox:stable",
		Name:    name,
		Network: s.network,
		DNS:     []string{s.relay.Addr()},
		Cmd:     []string{"sleep", "300"},
	})
	s.Require().NoError(err)

	out, err := dockerClient.Exec(ctx, name, "nslookup", "app."+relayDomain)
	s.Require().NoError(err)
	s.Contains(out, s.relay.Addr(), "a name under the domain must resolve to the relay address")
}
