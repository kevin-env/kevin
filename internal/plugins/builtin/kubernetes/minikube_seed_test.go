package kubernetes

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/plugin"
)

func TestLastUsable(t *testing.T) {
	tests := []struct {
		name    string
		subnet  string
		want    string
		wantErr error
	}{
		{name: "a /24", subnet: "10.0.0.0/24", want: "10.0.0.254"},
		{name: "a /16", subnet: "172.19.0.0/16", want: "172.19.255.254"},
		{name: "a /20", subnet: "10.4.16.0/20", want: "10.4.31.254"},
		{name: "a /28", subnet: "192.168.1.16/28", want: "192.168.1.30"},
		{name: "an address inside the subnet", subnet: "10.0.0.5/24", want: "10.0.0.254"},
		{name: "a /29 is too small", subnet: "10.0.0.0/29", wantErr: ErrRelaySubnet},
		{name: "a /32 is too small", subnet: "10.0.0.1/32", wantErr: ErrRelaySubnet},
		{name: "ipv6 is not ipv4", subnet: "fd00::/64", wantErr: ErrRelaySubnet},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := lastUsable(netip.MustParsePrefix(tt.subnet))
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.String())
		})
	}
}

func TestRetargetProxy(t *testing.T) {
	got := retargetProxy(map[string]string{
		"HTTP_PROXY":  "http://172.20.0.2:3128",
		"https_proxy": "http://172.20.0.2:3128",
		"NO_PROXY":    "localhost",
		"no_proxy":    "localhost",
	}, "172.19.0.254")

	assert.Equal(t, "http://172.19.0.254:3128", got["HTTP_PROXY"])
	assert.Equal(t, "http://172.19.0.254:3128", got["https_proxy"])
	assert.Equal(t, "localhost", got["NO_PROXY"])
	assert.Equal(t, "localhost", got["no_proxy"])
}

// addressingRuntime is a fakeRuntime that also joins containers to a network
// at an address.
type addressingRuntime struct {
	fakeRuntime

	subnet    netip.Prefix
	subnetErr error

	mu           sync.Mutex
	connected    []string
	disconnected []string
	drops        map[string][]string
	failNode     string
}

var _ container.NetworkAddressing = (*addressingRuntime)(nil)

func newAddressingRuntime() *addressingRuntime {
	r := &addressingRuntime{subnet: netip.MustParsePrefix("172.19.0.0/16"), drops: map[string][]string{}}
	r.listByLabel = func(_ context.Context, key, _ string) ([]string, error) {
		if key == container.LabelRole {
			return []string{"kevin-proj-relay"}, nil
		}
		return []string{"demo", "demo-m02"}, nil
	}
	r.inspect = func(context.Context, string) (container.Container, error) {
		return container.Container{Labels: map[string]string{container.LabelProject: "proj"}}, nil
	}
	r.execInput = func(_ context.Context, node string, in io.Reader, args ...string) (string, error) {
		if len(args) > 1 && args[1] == containerdProxyDropIn {
			if node == r.failNode {
				return "", errors.New("node is not ready")
			}
			b, _ := io.ReadAll(in)
			r.mu.Lock()
			r.drops[node] = append(r.drops[node], string(b))
			r.mu.Unlock()
		}
		return "", nil
	}
	return r
}

func (r *addressingRuntime) NetworkSubnet(context.Context, string) (netip.Prefix, error) {
	return r.subnet, r.subnetErr
}

func (r *addressingRuntime) NetworkConnectAt(_ context.Context, network, name string, addr netip.Addr) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.connected = append(r.connected, name+"@"+network+"="+addr.String())
	return nil
}

func (r *addressingRuntime) NetworkDisconnect(_ context.Context, network, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.disconnected = append(r.disconnected, name+"@"+network)
	return nil
}

func (r *addressingRuntime) writes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, v := range r.drops {
		n += len(v)
	}
	return n
}

func TestMinikubeDriverSeedsContainerdProxyThroughTheRelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := newAddressingRuntime()
		var connectedAtStart []string
		d, _ := stubbedMinikube(t, rt, func() error {
			rt.mu.Lock()
			connectedAtStart = append([]string(nil), rt.connected...)
			rt.mu.Unlock()
			// The stub brings the nodes back as the start begins, after the
			// first pass of the seeding. Let one more pass see them.
			time.Sleep(seedPollInterval)
			synctest.Wait()
			rt.mu.Lock()
			seeded := len(rt.drops["demo"]) > 0 && len(rt.drops["demo-m02"]) > 0
			rt.mu.Unlock()
			require.True(t, seeded, "both nodes are seeded while Start is running")
			return nil
		})
		d.cfg.Proxy = true
		d.env.ProxyEnv = map[string]string{"HTTP_PROXY": "http://172.20.0.2:3128", "NO_PROXY": "localhost"}

		_, err := d.Create(t.Context(), createSpec{}, &capture{})

		require.NoError(t, err)
		assert.Equal(t, []string{"kevin-proj-relay@kevin-minikube-demo=172.19.255.254"}, connectedAtStart,
			"the relay joins the cluster network before the start")
		rt.mu.Lock()
		defer rt.mu.Unlock()
		assert.Contains(t, rt.drops["demo"][0], `"HTTP_PROXY=http://172.19.255.254:3128"`)
		assert.Contains(t, rt.drops["demo"][0], `"NO_PROXY=localhost"`)
		assert.Contains(t, rt.drops["demo-m02"][0], `"HTTP_PROXY=http://172.19.255.254:3128"`)
	})
}

func TestMinikubeDriverSeedingStopsWhenTheStartReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := newAddressingRuntime()
		d, _ := stubbedMinikube(t, rt, func() error {
			time.Sleep(3 * seedPollInterval)
			return nil
		})
		d.cfg.Proxy = true
		d.env.ProxyEnv = map[string]string{"HTTP_PROXY": "http://172.20.0.2:3128"}

		_, err := d.Create(t.Context(), createSpec{}, &capture{})
		require.NoError(t, err)

		before := rt.writes()
		time.Sleep(3 * seedPollInterval)
		assert.Equal(t, before, rt.writes(), "nothing writes after Create returns")
	})
}

func TestMinikubeDriverSeedingStopsWhenTheContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := newAddressingRuntime()
		d, _ := stubbedMinikube(t, rt, nil)
		ctx, cancel := context.WithCancel(t.Context())

		stop := d.startSeedingContainerdProxy(ctx, map[string]string{"HTTP_PROXY": "http://172.19.255.254:3128"})
		cancel()

		done := make(chan error, 1)
		go func() { done <- stop(t.Context()) }()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "the seeding did not stop")
		}
	})
}

func TestMinikubeDriverReportsANodeThatHasNoDropIn(t *testing.T) {
	rt := newAddressingRuntime()
	rt.failNode = "demo-m02"
	d, _ := stubbedMinikube(t, rt, nil)
	d.cfg.Proxy = true
	d.env.ProxyEnv = map[string]string{"HTTP_PROXY": "http://172.20.0.2:3128"}

	_, err := d.Create(t.Context(), createSpec{}, &capture{})

	require.ErrorContains(t, err, "node is not ready")
	require.ErrorContains(t, err, "demo-m02")
}

func TestMinikubeDriverRefusesANetworkWithoutASubnet(t *testing.T) {
	rt := newAddressingRuntime()
	rt.subnetErr = container.ErrNoSubnet
	started := false
	d, _ := stubbedMinikube(t, rt, func() error { started = true; return nil })
	d.cfg.Proxy = true
	d.env.ProxyEnv = map[string]string{"HTTP_PROXY": "http://172.20.0.2:3128"}

	_, err := d.Create(t.Context(), createSpec{}, &capture{})

	require.ErrorIs(t, err, container.ErrNoSubnet)
	assert.False(t, started, "the cluster does not start without a place for the relay")
}

func TestMinikubeDriverRefusesANetworkTooSmallForTheRelay(t *testing.T) {
	rt := newAddressingRuntime()
	rt.subnet = netip.MustParsePrefix("172.19.0.0/30")
	d, _ := stubbedMinikube(t, rt, nil)
	d.cfg.Proxy = true
	d.env.ProxyEnv = map[string]string{"HTTP_PROXY": "http://172.20.0.2:3128"}

	_, err := d.Create(t.Context(), createSpec{}, &capture{})

	require.ErrorIs(t, err, ErrRelaySubnet)
}

func TestMinikubeDriverSeedsThroughThePodmanNetwork(t *testing.T) {
	rt := newAddressingRuntime()
	d, _ := stubbedMinikube(t, rt, nil)
	d.env.Engine = plugin.EnginePodman
	d.cfg.Proxy = true
	d.env.ProxyEnv = map[string]string{"HTTP_PROXY": "http://172.20.0.2:3128"}

	_, err := d.Create(t.Context(), createSpec{}, &capture{})
	require.NoError(t, err)
	assert.Equal(t, []string{"kevin-proj-relay@demo=172.19.255.254"}, rt.connected,
		"the relay joins the network that kevin made for podman")

	rt.disconnected = nil
	require.NoError(t, d.Delete(t.Context(), &capture{}))
	assert.Equal(t, []string{"kevin-proj-relay@demo"}, rt.disconnected)
}

func TestMinikubeDriverSeedsNothingWithoutAProxy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := newAddressingRuntime()
		d, _ := stubbedMinikube(t, rt, func() error {
			time.Sleep(3 * seedPollInterval)
			return nil
		})

		_, err := d.Create(t.Context(), createSpec{}, &capture{})

		require.NoError(t, err)
		assert.Empty(t, rt.connected)
		assert.Zero(t, rt.writes())
	})
}

func TestMinikubeDriverDeleteDisconnectsTheRelay(t *testing.T) {
	rt := newAddressingRuntime()
	d, _ := stubbedMinikube(t, rt, nil)

	require.NoError(t, d.Delete(t.Context(), &capture{}))

	assert.Equal(t, []string{"kevin-proj-relay@kevin-minikube-demo"}, rt.disconnected)
}
