package relay

import (
	"fmt"
	"net"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/container"
)

func TestUDPPoolSize(t *testing.T) {
	t.Run("defaults to defaultUDPPoolSize when unset", func(t *testing.T) {
		t.Setenv(UDPPoolSizeEnvVar, "")
		n, err := UDPPoolSize()
		require.NoError(t, err)
		assert.Equal(t, defaultUDPPoolSize, n)
	})

	t.Run("reads a configured size", func(t *testing.T) {
		t.Setenv(UDPPoolSizeEnvVar, "4")
		n, err := UDPPoolSize()
		require.NoError(t, err)
		assert.Equal(t, 4, n)
	})

	t.Run("zero disables the pool", func(t *testing.T) {
		t.Setenv(UDPPoolSizeEnvVar, "0")
		n, err := UDPPoolSize()
		require.NoError(t, err)
		assert.Equal(t, 0, n)
	})

	t.Run("rejects a negative size", func(t *testing.T) {
		t.Setenv(UDPPoolSizeEnvVar, "-1")
		_, err := UDPPoolSize()
		require.ErrorIs(t, err, ErrInvalidUDPPoolSize)
	})

	t.Run("rejects a non-integer value", func(t *testing.T) {
		t.Setenv(UDPPoolSizeEnvVar, "many")
		_, err := UDPPoolSize()
		require.ErrorIs(t, err, ErrInvalidUDPPoolSize)
	})
}

func TestUDPPublishSpecs(t *testing.T) {
	t.Run("lets docker pick the host port when unset", func(t *testing.T) {
		t.Setenv(UDPHostPortsEnvVar, "")
		got, err := UDPPublishSpecs(t.Context(), []int{40000, 40001})
		require.NoError(t, err)
		assert.Equal(t, []string{"127.0.0.1::40000/udp", "127.0.0.1::40001/udp"}, got)
	})

	t.Run("pins a distinct free port inside the configured range", func(t *testing.T) {
		t.Setenv(UDPHostPortsEnvVar, "41000-41099")
		got, err := UDPPublishSpecs(t.Context(), []int{40000, 40001})
		require.NoError(t, err)
		require.Len(t, got, 2)
		seen := map[string]bool{}
		for i, spec := range got {
			var port, target int
			_, err := fmt.Sscanf(spec, "127.0.0.1:%d:%d/udp", &port, &target)
			require.NoError(t, err, spec)
			assert.Equal(t, 40000+i, target)
			assert.GreaterOrEqual(t, port, 41000)
			assert.LessOrEqual(t, port, 41099)
			assert.False(t, seen[strconv.Itoa(port)], "host ports must be distinct")
			seen[strconv.Itoa(port)] = true
		}
	})

	t.Run("skips a port something holds", func(t *testing.T) {
		var lc net.ListenConfig
		held, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
		require.NoError(t, err)
		defer held.Close()                           //nolint:errcheck // test socket
		port := held.LocalAddr().(*net.UDPAddr).Port //nolint:errcheck // a UDP listener has a UDPAddr
		t.Setenv(UDPHostPortsEnvVar, fmt.Sprintf("%d-%d", port, port+1))
		got, err := UDPPublishSpecs(t.Context(), []int{40000})
		if err != nil {
			require.ErrorIs(t, err, ErrUDPHostPortsExhausted, "port+1 may itself be taken")
			return
		}
		assert.Equal(t, []string{fmt.Sprintf("127.0.0.1:%d:40000/udp", port+1)}, got)
	})

	t.Run("fails when the range has too few free ports", func(t *testing.T) {
		t.Setenv(UDPHostPortsEnvVar, "41000-41001")
		_, err := UDPPublishSpecs(t.Context(), []int{40000, 40001, 40002})
		require.ErrorIs(t, err, ErrUDPHostPortsExhausted)
	})

	t.Run("ignores an invalid range when there are no ports", func(t *testing.T) {
		t.Setenv(UDPHostPortsEnvVar, "nope")
		got, err := UDPPublishSpecs(t.Context(), nil)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	for _, v := range []string{"41000", "a-b", "41099-41000", "0-10", "1-70000"} {
		t.Run("rejects "+v, func(t *testing.T) {
			t.Setenv(UDPHostPortsEnvVar, v)
			_, err := UDPPublishSpecs(t.Context(), []int{40000})
			require.ErrorIs(t, err, ErrInvalidUDPHostPorts)
		})
	}
}

func TestUDPRelayPorts(t *testing.T) {
	assert.Equal(t, []int{40000, 40001, 40002}, udpRelayPorts(3))
	assert.Empty(t, udpRelayPorts(0))
}

func TestUDPRelayPortsArg(t *testing.T) {
	t.Run("appends the pool range when n is positive", func(t *testing.T) {
		assert.Equal(t, []string{"forward", "--udp-relay-ports", "40000-40002"}, udpRelayPortsArg(3, []string{"forward"}))
	})

	t.Run("leaves args untouched when n is zero", func(t *testing.T) {
		assert.Equal(t, []string{"forward"}, udpRelayPortsArg(0, []string{"forward"}))
	})
}

func TestUDPAddrsFromInfo(t *testing.T) {
	t.Run("extracts every udp port, trimming the /udp suffix", func(t *testing.T) {
		info := container.Container{Ports: map[string]string{
			"1080/tcp":  "127.0.0.1:54321",
			"40000/udp": "127.0.0.1:41000",
			"40001/udp": "127.0.0.1:41001",
		}}
		assert.Equal(t, map[int]string{40000: "127.0.0.1:41000", 40001: "127.0.0.1:41001"}, UDPAddrsFromInfo(info))
	})

	t.Run("reports nil when the container publishes no udp port", func(t *testing.T) {
		info := container.Container{Ports: map[string]string{"1080/tcp": "127.0.0.1:54321"}}
		assert.Nil(t, UDPAddrsFromInfo(info))
	})
}
