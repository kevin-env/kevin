package main

import (
	"context"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func listenTCP(t *testing.T) net.Listener {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

func listenUDP(t *testing.T) net.PacketConn {
	t.Helper()
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	return pc
}

func dial(t *testing.T, network, addr string) net.Conn {
	t.Helper()
	var d net.Dialer
	c, err := d.DialContext(t.Context(), network, addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.SetDeadline(time.Now().Add(5*time.Second)))
	return c
}

func TestForwardTCP(t *testing.T) {
	t.Run("copies both ways to the target", func(t *testing.T) {
		echo := listenTCP(t)
		go func() {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			defer c.Close() //nolint:errcheck // test helper
			_, _ = io.Copy(c, c)
		}()

		ln := listenTCP(t)
		go func() { _ = forwardTCP(t.Context(), ln, echo.Addr().String()) }()

		c := dial(t, "tcp", ln.Addr().String())
		_, err := c.Write([]byte("ping"))
		require.NoError(t, err)

		got := make([]byte, 4)
		_, err = io.ReadFull(c, got)
		require.NoError(t, err)
		assert.Equal(t, "ping", string(got))
	})
}

func TestForwardUDP(t *testing.T) {
	t.Run("returns each client's reply to that client", func(t *testing.T) {
		echo := listenUDP(t)
		go func() {
			buf := make([]byte, 1024)
			for {
				n, from, readErr := echo.ReadFrom(buf)
				if readErr != nil {
					return
				}
				_, _ = echo.WriteTo(buf[:n], from)
			}
		}()

		fwd := listenUDP(t)
		go func() { _ = forwardUDP(t.Context(), fwd, echo.LocalAddr().String()) }()

		for _, msg := range []string{"one", "two"} {
			c := dial(t, "udp", fwd.LocalAddr().String())
			_, err := c.Write([]byte(msg))
			require.NoError(t, err)

			buf := make([]byte, 16)
			n, err := c.Read(buf)
			require.NoError(t, err)
			assert.Equal(t, msg, string(buf[:n]))
		}
	})
}

func TestPortForwardCommand(t *testing.T) {
	t.Run("requires target and tcp", func(t *testing.T) {
		cmd := portForwardCommand()
		cmd.SetArgs(nil)
		assert.Error(t, cmd.Execute())
	})

	t.Run("rejects a bad udp port range", func(t *testing.T) {
		cmd := portForwardCommand()
		cmd.SetArgs([]string{"--target", "x", "--tcp", "1080", "--udp-relay-ports", "bad"})
		assert.ErrorIs(t, cmd.Execute(), ErrInvalidUDPRelayPorts)
	})
}

// portOf returns the port of a TCP or UDP address.
func portOf(t *testing.T, addr net.Addr) int {
	t.Helper()
	switch a := addr.(type) {
	case *net.TCPAddr:
		return a.Port
	case *net.UDPAddr:
		return a.Port
	default:
		require.FailNow(t, "not an ip address", "%T", addr)
		return 0
	}
}

// freeUDPPorts returns n UDP ports that nothing listens on.
func freeUDPPorts(t *testing.T, n int) []int {
	t.Helper()
	var lc net.ListenConfig
	ports := make([]int, 0, n)
	for range n {
		pc, err := lc.ListenPacket(t.Context(), "udp", ":0")
		require.NoError(t, err)
		ports = append(ports, portOf(t, pc.LocalAddr()))
		_ = pc.Close()
	}
	return ports
}

func TestServePortForward(t *testing.T) {
	t.Run("listens until its context ends and then frees the port", func(t *testing.T) {
		port := int(freeTCPPort(t))
		udpPorts := freeUDPPorts(t, 1)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- servePortForward(ctx, "127.0.0.1", port, udpPorts) }()

		require.Eventually(t, func() bool {
			var d net.Dialer
			c, err := d.DialContext(t.Context(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			if err != nil {
				return false
			}
			_ = c.Close()
			return true
		}, 5*time.Second, 10*time.Millisecond)
		cancel()

		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "servePortForward did not return after its context ended")
		}
		var lc net.ListenConfig
		again, err := lc.Listen(t.Context(), "tcp", ":"+strconv.Itoa(port))
		require.NoError(t, err)
		require.NoError(t, again.Close())
	})

	t.Run("fails when the tcp port is taken", func(t *testing.T) {
		var lc net.ListenConfig
		taken, err := lc.Listen(t.Context(), "tcp", ":0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = taken.Close() })

		err = servePortForward(t.Context(), "127.0.0.1", portOf(t, taken.Addr()), freeUDPPorts(t, 1))

		require.ErrorContains(t, err, "listen tcp")
	})

	t.Run("fails when a udp port is taken and releases the tcp port", func(t *testing.T) {
		var lc net.ListenConfig
		taken, err := lc.ListenPacket(t.Context(), "udp", ":0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = taken.Close() })
		tcpPort := int(freeTCPPort(t))

		udpPorts := append(make([]int, 0, 1), portOf(t, taken.LocalAddr()))

		err = servePortForward(t.Context(), "127.0.0.1", tcpPort, udpPorts)

		require.ErrorContains(t, err, "listen udp")
		again, err := lc.Listen(t.Context(), "tcp", ":"+strconv.Itoa(tcpPort))
		require.NoError(t, err)
		require.NoError(t, again.Close())
	})
}
