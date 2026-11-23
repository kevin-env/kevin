package main

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	proxytunnel "github.com/kevin-env/kevin/internal/relay/tunnel"
	"github.com/kevin-env/kevin/protos/pb"
)

// tunnelServerStream is the relay end of a ProxyTunnel call over channels.
type tunnelServerStream struct {
	grpc.ServerStream

	ctx context.Context //nolint:containedctx // a gRPC stream carries its call's context
	in  <-chan *pb.TunnelData
	out chan<- *pb.TunnelData
}

func (s *tunnelServerStream) Context() context.Context { return s.ctx }

func (s *tunnelServerStream) Send(msg *pb.TunnelData) error {
	select {
	case s.out <- &pb.TunnelData{Data: append([]byte(nil), msg.GetData()...)}:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *tunnelServerStream) Recv() (*pb.TunnelData, error) {
	select {
	case msg, ok := <-s.in:
		if !ok {
			return nil, io.EOF
		}
		return msg, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

// tunnelClientStream is the engine end of the same call.
type tunnelClientStream struct {
	in  <-chan *pb.TunnelData
	out chan<- *pb.TunnelData
}

func (s tunnelClientStream) Send(msg *pb.TunnelData) error {
	s.out <- &pb.TunnelData{Data: append([]byte(nil), msg.GetData()...)}
	return nil
}

func (s tunnelClientStream) Recv() (*pb.TunnelData, error) {
	msg, ok := <-s.in
	if !ok {
		return nil, io.EOF
	}
	return msg, nil
}

func TestListenProxy(t *testing.T) {
	t.Run("dials the given proxy directly and binds nothing", func(t *testing.T) {
		got, err := listenProxy(t.Context(), config{proxyAddr: "10.0.0.1:3128", proxyListen: "127.0.0.1:0"})

		require.NoError(t, err)
		assert.Equal(t, "10.0.0.1:3128", got.addr)
		assert.Nil(t, got.ln)
		assert.Nil(t, got.bridge)
	})

	t.Run("listens for the tunnel and points its forwarders at the listener", func(t *testing.T) {
		got, err := listenProxy(t.Context(), config{proxyListen: "127.0.0.1:0"})
		require.NoError(t, err)
		t.Cleanup(func() { _ = got.ln.Close() })

		_, port, err := net.SplitHostPort(got.ln.Addr().String())
		require.NoError(t, err)
		assert.Equal(t, "127.0.0.1:"+port, got.addr)
		assert.NotNil(t, got.bridge)
	})

	t.Run("fails when the address is taken", func(t *testing.T) {
		taken := listenTCP(t)

		_, err := listenProxy(t.Context(), config{proxyListen: taken.Addr().String()})

		require.ErrorContains(t, err, "relay: listen proxy")
	})
}

func TestProxyTunnel(t *testing.T) {
	t.Run("refuses a call when the relay dials its proxy directly", func(t *testing.T) {
		err := (&relayProcess{}).ProxyTunnel(nil)

		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	})

	// attach runs one ProxyTunnel call against a relay that tunnels its proxy,
	// with a real engine end serving proxy. It returns once the tunnel is up.
	attach := func(t *testing.T, runCtx, callCtx context.Context, proxy string) (*relayProcess, <-chan error) {
		t.Helper()
		toRelay, toEngine := make(chan *pb.TunnelData, 16), make(chan *pb.TunnelData, 16)
		proc := &relayProcess{bridge: &proxytunnel.Bridge{}, runCtx: runCtx}

		done := make(chan error, 1)
		go func() {
			//nolint:contextcheck // a handler takes its call's context from the stream
			done <- proc.ProxyTunnel(&tunnelServerStream{ctx: callCtx, in: toRelay, out: toEngine})
		}()
		engine := proxytunnel.NewConn(tunnelClientStream{in: toEngine, out: toRelay}, func() {})
		go func() { _ = proxytunnel.Serve(runCtx, engine, proxy) }()

		conn, err := proc.bridge.Open(runCtx)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		return proc, done
	}

	t.Run("carries a connection of the relay to the proxy", func(t *testing.T) {
		echo := listenTCP(t)
		go func() {
			for {
				c, err := echo.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close() //nolint:errcheck // test helper
					_, _ = io.Copy(c, c)
				}()
			}
		}()
		proc, _ := attach(t, t.Context(), t.Context(), echo.Addr().String())

		conn, err := proc.bridge.Open(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		_, err = conn.Write([]byte("ping"))
		require.NoError(t, err)

		got := make([]byte, 4)
		_, err = io.ReadFull(conn, got)
		require.NoError(t, err)
		assert.Equal(t, "ping", string(got))
	})

	t.Run("returns when the engine ends the call", func(t *testing.T) {
		callCtx, endCall := context.WithCancel(t.Context())
		_, done := attach(t, t.Context(), callCtx, "127.0.0.1:1")

		endCall()

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "ProxyTunnel did not return after the engine ended the call")
		}
	})

	t.Run("returns when the relay stops", func(t *testing.T) {
		runCtx, stopRelay := context.WithCancel(t.Context())
		_, done := attach(t, runCtx, t.Context(), "127.0.0.1:1")

		stopRelay()

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "ProxyTunnel did not return after the relay stopped")
		}
	})
}
