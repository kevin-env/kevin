package main

import (
	"context"
	"fmt"
	"net"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	proxytunnel "github.com/kevin-env/kevin/internal/relay/tunnel"
	"github.com/kevin-env/kevin/protos/pb"
)

// tunnelledProxy is the listener through which the engine's proxy reaches the
// network.
type tunnelledProxy struct {
	ln     net.Listener
	bridge *proxytunnel.Bridge

	// addr is where the relay's own forwarders dial the proxy.
	addr string
}

// listenProxy binds cfg.proxyListen for a tunnelled proxy. With cfg.proxyAddr
// set, the relay dials that address directly and listenProxy binds nothing.
func listenProxy(ctx context.Context, cfg config) (tunnelledProxy, error) {
	if cfg.proxyAddr != "" {
		return tunnelledProxy{addr: cfg.proxyAddr}, nil
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.proxyListen)
	if err != nil {
		return tunnelledProxy{}, fmt.Errorf("relay: listen proxy: %w", err)
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		return tunnelledProxy{}, fmt.Errorf("relay: parse the proxy address: %w", err)
	}
	// The relay's own forwarders use the same tunnel as a workload does.
	return tunnelledProxy{ln: ln, bridge: &proxytunnel.Bridge{}, addr: net.JoinHostPort("127.0.0.1", port)}, nil
}

// ProxyTunnel implements [pb.RelayControlServer]. It makes the call the
// connection that the relay's forwarders and its proxy listener use to reach
// kevin's proxy, and it returns when the engine ends the call, another call
// replaces it, or the relay stops.
func (p *relayProcess) ProxyTunnel(stream pb.RelayControl_ProxyTunnelServer) error {
	if p.bridge == nil {
		return status.Error(codes.FailedPrecondition, "relay: the relay dials its proxy directly") //nolint:wrapcheck // a gRPC status is the error a handler returns
	}

	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	stop := context.AfterFunc(p.runCtx, cancel)
	defer stop()

	return p.bridge.Attach(ctx, proxytunnel.NewConn(stream, cancel))
}
