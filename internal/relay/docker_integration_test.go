//go:build integration

package relay_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/container/docker"
	"github.com/kevin-env/kevin/internal/relay"
)

var dockerClient = docker.Client{}

// requireDocker skips a test when the docker daemon does not answer.
func requireDocker(t *testing.T) {
	t.Helper()
	if err := dockerClient.Available(t.Context()); err != nil {
		t.Skip("docker is unavailable:", err)
	}
}

// fixtureImage builds a throwaway image that stays running whatever
// arguments Start passes it. Start always runs a container with
// "forward --domain ... --proxy ..." as its command, and a plain image has
// no entrypoint to receive them: the container tries to exec "forward" as a
// program and fails before it ever starts.
func fixtureImage(t *testing.T, tag string) string {
	t.Helper()

	dir := t.TempDir()
	dockerfile := "FROM busybox:stable\nENTRYPOINT [\"sh\", \"-c\", \"sleep 300\"]\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o600))

	t.Cleanup(func() {
		out, err := exec.CommandContext(context.WithoutCancel(t.Context()), "docker", "image", "rm", tag).CombinedOutput()
		assert.NoError(t, err, "%s", out)
	})
	cmd := exec.CommandContext(t.Context(), "docker", "build", "-t", tag, dir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return tag
}

// DockerSuite checks relay lifecycle against a shared fixture image and network.
//
// Tier: integration.
type DockerSuite struct {
	suite.Suite

	image, network, project string
}

func TestDockerSuite(t *testing.T) { suite.Run(t, new(DockerSuite)) }

func (s *DockerSuite) SetupSuite() {
	t := s.T()
	requireDocker(t)
	s.project = "relay-it-" + uuid.NewString()[:8]
	s.network = "kevin-" + s.project
	s.image = fixtureImage(t, s.project+":fixture")
	t.Cleanup(func() { assert.NoError(t, dockerClient.NetworkRemove(context.WithoutCancel(t.Context()), s.network)) })
	require.NoError(t, dockerClient.NetworkCreate(t.Context(), s.network, container.NetworkOptions{Labels: map[string]string{container.LabelProject: s.project}}))
}

func (s *DockerSuite) fixture() relay.Options {
	t := s.T()
	project := s.project + "-" + uuid.NewString()[:8]
	t.Cleanup(func() {
		assert.NoError(t, dockerClient.Remove(context.WithoutCancel(t.Context()), "kevin-"+project+"-relay"))
	})
	return relay.Options{Project: project, Network: s.network, Domain: "kevin.home", ProxyAddr: "127.0.0.1:18080", Image: s.image, Authority: newTestAuthority(t)}
}

func (s *DockerSuite) TestStartAndClose() {
	t := s.T()
	opts := s.fixture()
	name := "kevin-" + opts.Project + "-relay"

	r, err := relay.Start(t.Context(), dockerClient, opts)
	require.NoError(t, err)

	info, err := dockerClient.Inspect(t.Context(), name)
	require.NoError(t, err)
	assert.Equal(t, name, info.Name, "the relay container must carry the project prefix and the relay suffix")
	assert.True(t, info.Running, "the relay container must be running")
	assert.Equal(t, opts.Project, info.Labels[container.LabelProject], "the relay container must carry the project label")

	labels, err := dockerClient.ListByLabel(t.Context(), container.LabelRole, relay.Role)
	require.NoError(t, err)
	assert.Contains(t, labels, name, "the relay container must carry the role label")

	assert.Regexp(t, `^\d+\.\d+\.\d+\.\d+$`, r.Addr(),
		"Addr must report the container address on the shared network")
	assert.Regexp(t, `^127\.0\.0\.1:\d+$`, r.SOCKS5Addr(),
		"SOCKS5Addr must report the loopback address the socks5 gateway is published on")

	udpAddrs := r.SOCKS5UDPAddrs()
	assert.Len(t, udpAddrs, 16, "the default pool size must be published")
	for port, addr := range udpAddrs {
		assert.Regexp(t, `^\d+$`, port)
		assert.Regexp(t, `^127\.0\.0\.1:\d+$`, addr)
	}

	require.NoError(t, r.Close())
	_, err = dockerClient.Inspect(t.Context(), name)
	require.ErrorIs(t, err, container.ErrNotFound, "Close must remove the container")

	// Close is idempotent.
	require.NoError(t, r.Close())
}

func (s *DockerSuite) TestStartReusesRunningContainer() {
	t := s.T()
	opts := s.fixture()
	name := "kevin-" + opts.Project + "-relay"

	first, err := relay.Start(t.Context(), dockerClient, opts)
	require.NoError(t, err)
	firstID, err := dockerClient.Inspect(t.Context(), name)
	require.NoError(t, err)

	second, err := relay.Start(t.Context(), dockerClient, opts)
	require.NoError(t, err)
	assert.Equal(t, first.Addr(), second.Addr(), "a second Start must reuse the running container, not recreate it")

	secondID, err := dockerClient.Inspect(t.Context(), name)
	require.NoError(t, err)
	assert.Equal(t, firstID.ID, secondID.ID, "the container must not have been recreated")

	require.NoError(t, second.Close())
}

// TestStartReplacesADriftedContainer proves that Start does not reuse a
// running relay whose recorded Domain no longer matches.
func (s *DockerSuite) TestStartReplacesADriftedContainer() {
	t := s.T()
	opts := s.fixture()
	name := "kevin-" + opts.Project + "-relay"

	_, err := relay.Start(t.Context(), dockerClient, opts)
	require.NoError(t, err)
	firstID, err := dockerClient.Inspect(t.Context(), name)
	require.NoError(t, err)

	opts.Domain = "kevin.other"
	second, err := relay.Start(t.Context(), dockerClient, opts)
	require.NoError(t, err)

	secondID, err := dockerClient.Inspect(t.Context(), name)
	require.NoError(t, err)
	assert.NotEqual(t, firstID.ID, secondID.ID, "a drifted Domain must replace the container, not reuse it")

	require.NoError(t, second.Close())
}

func (s *DockerSuite) TestLookup() {
	t := s.T()
	opts := s.fixture()

	absent, err := relay.Lookup(t.Context(), dockerClient, opts.Project, opts.Network)
	require.NoError(t, err)
	assert.Nil(t, absent, "Lookup must report nil, nil when no relay is running")

	started, err := relay.Start(t.Context(), dockerClient, opts)
	require.NoError(t, err)

	found, err := relay.Lookup(t.Context(), dockerClient, opts.Project, opts.Network)
	require.NoError(t, err)
	require.NotNil(t, found)
	assert.Equal(t, started.Addr(), found.Addr())
	assert.Equal(t, started.SOCKS5Addr(), found.SOCKS5Addr())
	assert.Equal(t, started.SOCKS5UDPAddrs(), found.SOCKS5UDPAddrs())

	require.NoError(t, found.Close())
	afterClose, err := relay.Lookup(t.Context(), dockerClient, opts.Project, opts.Network)
	require.NoError(t, err)
	assert.Nil(t, afterClose, "Lookup must report nil, nil once the container is removed")
}
