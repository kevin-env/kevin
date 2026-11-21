package clirt

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/command/commandtest"
	"github.com/kevin-env/kevin/internal/container"
)

func TestSubnetFromInspect(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		want    string
		wantErr error
	}{
		{name: "one ipv4 subnet", out: "172.20.0.0/16 \n", want: "172.20.0.0/16"},
		{name: "the ipv4 subnet after an ipv6 one", out: "fd00::/64 10.5.0.0/24 ", want: "10.5.0.0/24"},
		{name: "a host address is masked", out: "10.5.0.7/24", want: "10.5.0.0/24"},
		{name: "only ipv6", out: "fd00::/64", wantErr: container.ErrNoSubnet},
		{name: "nothing", out: "", wantErr: container.ErrNoSubnet},
		{name: "not a prefix", out: "<no value>", wantErr: container.ErrNoSubnet},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := subnetFromInspect(tt.out)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.String())
		})
	}
}

func TestNetworkAddrFromInspect(t *testing.T) {
	const out = `{"proj":{"IPAddress":"172.20.0.2"},"mk":{"IPAddress":"172.19.0.7"},"bare":{"IPAddress":""}}`
	tests := []struct {
		name    string
		network string
		want    string
		wantOn  bool
	}{
		{name: "on the network", network: "mk", want: "172.19.0.7", wantOn: true},
		{name: "a network with no address", network: "bare", wantOn: true},
		{name: "not on the network", network: "other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, on, err := networkAddrFromInspect(out, tt.network)
			require.NoError(t, err)
			assert.Equal(t, tt.wantOn, on)
			if tt.want == "" {
				assert.False(t, got.IsValid())
				return
			}
			assert.Equal(t, tt.want, got.String())
		})
	}

	_, _, err := networkAddrFromInspect("nope", "mk")
	require.Error(t, err)
}

func TestNetworkConnectAt(t *testing.T) {
	want := netip.MustParseAddr("172.19.255.254")
	connect := "network connect --ip 172.19.255.254 mk relay"
	failed := errors.New("exit status 1")

	tests := []struct {
		name      string
		inspected string
		wantCalls []string
	}{
		{
			name:      "already at the address",
			inspected: `{"mk":{"IPAddress":"172.19.255.254"}}`,
			wantCalls: []string{connect, "inspect"},
		},
		{
			name:      "at another address moves to the wanted one",
			inspected: `{"mk":{"IPAddress":"172.19.0.5"}}`,
			wantCalls: []string{connect, "inspect", "network disconnect mk relay", connect},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			runner := commandtest.NewMockRunner(t)
			runner.EXPECT().Run(mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, cmd *exec.Cmd) error {
					line := strings.Join(cmd.Args[1:], " ")
					if strings.HasPrefix(line, "inspect") {
						calls = append(calls, "inspect")
						_, _ = io.WriteString(cmd.Stdout, tt.inspected)
						return nil
					}
					calls = append(calls, line)
					// The first connect fails, because the container is on the network.
					if len(calls) == 1 {
						return failed
					}
					return nil
				})

			err := Client[testFlavor]{Runner: runner}.NetworkConnectAt(t.Context(), "mk", "relay", want)
			require.NoError(t, err)
			assert.Equal(t, tt.wantCalls, calls)
		})
	}
}

func TestConnectAtArgs(t *testing.T) {
	got := connectAtArgs("net", "relay", netip.MustParseAddr("172.19.255.254"))

	assert.Equal(t, []string{"network", "connect", "--ip", "172.19.255.254", "net", "relay"}, got)
}
