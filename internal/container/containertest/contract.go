//go:build integration

// Package containertest shares the real-engine runtime contract tests.
package containertest

import (
	"bytes"
	"context"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/kevin-env/kevin/internal/container"
)

// RuntimeSuite checks the CLI seam against one busybox container per engine.
//
// Tier: integration.
type RuntimeSuite struct {
	suite.Suite

	Runtime interface {
		container.Runtime
		container.NetworkAddressing
	}
	RemoveImage                   func(t *testing.T, image string)
	Binary                        string
	name, initial, network, image string
}

// SetupSuite builds the fixture and registers cleanup before creating resources.
func (s *RuntimeSuite) SetupSuite() {
	t := s.T()
	if err := s.Runtime.Available(t.Context()); err != nil {
		t.Skip(s.Binary+" is unavailable:", err)
	}
	s.name = "kevin-runtime-" + uuid.NewString()[:8]
	s.initial, s.network, s.image = s.name+"-initial", s.name+"-network", s.name+":test"
	ctx := context.WithoutCancel(t.Context())
	t.Cleanup(func() { s.RemoveImage(t, s.image) })
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.Dockerfile"), []byte("FROM busybox:stable AS fixture\nARG MARKER\nRUN echo \"$MARKER\" > /marker\nCMD [\"sleep\", \"900\"]\n"), 0o600))
	var log bytes.Buffer
	require.NoError(t, s.Runtime.Build(t.Context(), container.BuildSpec{Context: dir, Dockerfile: filepath.Join(dir, "fixture.Dockerfile"), Tag: s.image, Target: "fixture", Args: map[string]string{"MARKER": "contract"}}, &log), "%s", log.String())
	for _, network := range []string{s.initial, s.network} {
		t.Cleanup(func() { assert.NoError(t, s.Runtime.NetworkRemove(ctx, network)) })
		require.NoError(t, s.Runtime.NetworkCreate(t.Context(), network, container.NetworkOptions{}))
	}
	t.Cleanup(func() { assert.NoError(t, s.Runtime.Remove(ctx, s.name)) })
	_, err := s.Runtime.Run(t.Context(), container.RunSpec{Name: s.name, Image: s.image, Network: s.initial, CapAdd: []string{"NET_ADMIN"}, Labels: map[string]string{"kevin.contract": s.name}})
	require.NoError(t, err)
}

// TestExec checks command output, stdin and the image build argument.
func (s *RuntimeSuite) TestExec() {
	t := s.T()
	out, err := s.Runtime.Exec(t.Context(), s.name, "cat", "/marker")
	require.NoError(t, err)
	assert.Equal(t, "contract", strings.TrimSpace(out))
	out, err = s.Runtime.Exec(t.Context(), s.name, "echo", "hello")
	require.NoError(t, err)
	assert.Equal(t, "hello", strings.TrimSpace(out))
	out, err = s.Runtime.ExecInput(t.Context(), s.name, strings.NewReader("hello\n"), "cat")
	require.NoError(t, err)
	assert.Equal(t, "hello", strings.TrimSpace(out))
	_, err = s.Runtime.Exec(t.Context(), s.name+"-absent", "echo", "hello")
	require.ErrorIs(t, err, container.ErrNotFound)
}

// TestInspectAndLabels checks live inspect data and exact label queries.
func (s *RuntimeSuite) TestInspectAndLabels() {
	t := s.T()
	info, err := s.Runtime.Inspect(t.Context(), s.name)
	require.NoError(t, err)
	assert.True(t, info.Running)
	assert.NotEmpty(t, info.ID)
	assert.Equal(t, s.name, info.Name)
	assert.Contains(t, info.IPs, s.initial)
	assert.Equal(t, s.name, info.Labels["kevin.contract"])
	names, err := s.Runtime.ListByLabel(t.Context(), "kevin.contract", s.name)
	require.NoError(t, err)
	assert.Contains(t, names, s.name)
	names, err = s.Runtime.ListByLabel(t.Context(), "kevin.contract", s.name+"-absent")
	require.NoError(t, err)
	assert.NotContains(t, names, s.name)
	_, err = s.Runtime.Inspect(t.Context(), s.name+"-absent")
	require.ErrorIs(t, err, container.ErrNotFound)
	assert.NoError(t, s.Runtime.Remove(t.Context(), s.name+"-absent"))
}

// TestNetworkConnect checks idempotent attachment and gateway route installation.
func (s *RuntimeSuite) TestNetworkConnect() {
	t := s.T()
	t.Cleanup(func() {
		assert.NoError(t, s.Runtime.NetworkDisconnect(context.WithoutCancel(t.Context()), s.network, s.name))
	})
	require.NoError(t, s.Runtime.NetworkConnect(t.Context(), s.network, s.name))
	require.NoError(t, s.Runtime.NetworkConnect(t.Context(), s.network, s.name))
	info, err := s.Runtime.Inspect(t.Context(), s.name)
	require.NoError(t, err)
	assert.Contains(t, info.IPs, s.network)
	assert.Contains(t, info.IPs, s.initial)
	gw, err := s.Runtime.NetworkGateway(t.Context(), s.network)
	require.NoError(t, err)
	routes, err := s.Runtime.Exec(t.Context(), s.name, "ip", "route")
	require.NoError(t, err)
	assert.Contains(t, routes, "default via "+gw.V4.String())
}

// TestNetworkAddressing checks explicit address assignment, reassignment and disconnect.
func (s *RuntimeSuite) TestNetworkAddressing() {
	t := s.T()
	t.Cleanup(func() {
		assert.NoError(t, s.Runtime.NetworkDisconnect(context.WithoutCancel(t.Context()), s.network, s.name))
	})
	subnet, err := s.Runtime.NetworkSubnet(t.Context(), s.network)
	require.NoError(t, err)
	gw, err := s.Runtime.NetworkGateway(t.Context(), s.network)
	require.NoError(t, err)
	assert.True(t, subnet.Contains(gw.V4))
	before, err := s.Runtime.Exec(t.Context(), s.name, "ip", "route", "show", "default")
	require.NoError(t, err)
	var defaults []string
	for route := range strings.SplitSeq(strings.TrimSpace(before), "\n") {
		if strings.HasPrefix(route, "default ") {
			defaults = append(defaults, route)
		}
	}
	require.NotEmpty(t, defaults, "the initial network must supply a default route")
	addr := gw.V4.Next().Next()
	require.True(t, subnet.Contains(addr))
	for _, ip := range []netip.Addr{addr, addr, addr.Next()} {
		require.NoError(t, s.Runtime.NetworkConnectAt(t.Context(), s.network, s.name, ip))
		info, inspectErr := s.Runtime.Inspect(t.Context(), s.name)
		require.NoError(t, inspectErr)
		assert.Equal(t, ip.String(), info.IPs[s.network])
	}
	after, err := s.Runtime.Exec(t.Context(), s.name, "ip", "route", "show", "default")
	require.NoError(t, err)
	for _, route := range defaults {
		assert.Contains(t, after, route, "explicit addressing must keep the existing default route")
	}
	require.NoError(t, s.Runtime.NetworkDisconnect(t.Context(), s.network, s.name))
	require.NoError(t, s.Runtime.NetworkDisconnect(t.Context(), s.network, s.name))
	info, err := s.Runtime.Inspect(t.Context(), s.name)
	require.NoError(t, err)
	assert.NotContains(t, info.IPs, s.network)
	_, err = s.Runtime.NetworkSubnet(t.Context(), s.name+"-absent")
	require.ErrorIs(t, err, container.ErrNotFound)
}

// TestNetworkGateway checks IPv4-only, dual-stack and absent network results.
func (s *RuntimeSuite) TestNetworkGateway() {
	t := s.T()
	gw, err := s.Runtime.NetworkGateway(t.Context(), s.network)
	require.NoError(t, err)
	assert.True(t, gw.V4.IsValid())
	assert.False(t, gw.V6.IsValid())
	dual := s.name + "-dual"
	t.Cleanup(func() { assert.NoError(t, s.Runtime.NetworkRemove(context.WithoutCancel(t.Context()), dual)) })
	require.NoError(t, s.Runtime.NetworkCreate(t.Context(), dual, container.NetworkOptions{IPv6: true}))
	gw, err = s.Runtime.NetworkGateway(t.Context(), dual)
	require.NoError(t, err)
	assert.True(t, gw.V4.IsValid())
	assert.True(t, gw.V6.IsValid())
	_, err = s.Runtime.NetworkGateway(t.Context(), s.name+"-absent")
	require.ErrorIs(t, err, container.ErrNotFound)
}

// TestNetworkRemove checks that a network with an attached container is kept
// and reported as in use, and that removal is idempotent.
func (s *RuntimeSuite) TestNetworkRemove() {
	t := s.T()
	network := s.name + "-in-use"
	t.Cleanup(func() { assert.NoError(t, s.Runtime.NetworkRemove(context.WithoutCancel(t.Context()), network)) })
	require.NoError(t, s.Runtime.NetworkCreate(t.Context(), network, container.NetworkOptions{}))
	t.Cleanup(func() {
		assert.NoError(t, s.Runtime.NetworkDisconnect(context.WithoutCancel(t.Context()), network, s.name))
	})
	require.NoError(t, s.Runtime.NetworkConnectAt(t.Context(), network, s.name, mustAddress(t, s.Runtime, network)))
	require.ErrorIs(t, s.Runtime.NetworkRemove(t.Context(), network), container.ErrNetworkInUse)
	_, err := s.Runtime.NetworkGateway(t.Context(), network)
	require.NoError(t, err, "active endpoints must keep the network")
	require.NoError(t, s.Runtime.NetworkDisconnect(t.Context(), network, s.name))
	require.NoError(t, s.Runtime.NetworkRemove(t.Context(), network))
	_, err = s.Runtime.NetworkGateway(t.Context(), network)
	require.ErrorIs(t, err, container.ErrNotFound)
	require.NoError(t, s.Runtime.NetworkRemove(t.Context(), network))
}

func mustAddress(t *testing.T, rt container.Networks, network string) netip.Addr {
	t.Helper()
	gw, err := rt.NetworkGateway(t.Context(), network)
	require.NoError(t, err)
	return gw.V4.Next().Next()
}

// TestImageID checks that ImageID reports the ID of a local image.
func (s *RuntimeSuite) TestImageID() {
	t := s.T()
	id, err := s.Runtime.ImageID(t.Context(), s.image)
	require.NoError(t, err)
	assert.NotEmpty(t, id)
	_, err = s.Runtime.ImageID(t.Context(), "kevin-it-no-such-image:none")
	require.Error(t, err)
}

// TestSave checks that Save streams an image archive.
func (s *RuntimeSuite) TestSave() {
	t := s.T()
	rc, err := s.Runtime.Save(t.Context(), s.image)
	require.NoError(t, err)
	defer func() { assert.NoError(t, rc.Close()) }()
	n, err := io.Copy(io.Discard, rc)
	require.NoError(t, err)
	assert.Positive(t, n, "Save must stream a non-empty tar archive")
}
