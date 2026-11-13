package relay

import (
	"context"
	"time"

	"google.golang.org/grpc"

	"github.com/kevin-env/kevin/internal/logging"
	"github.com/kevin-env/kevin/internal/relay/tunnel"
	"github.com/kevin-env/kevin/protos/pb"
)

var log = logging.New("relay")

// openTunnel starts the engine end of the proxy tunnel in the background. It
// opens the ProxyTunnel call once the relay's control endpoint answers, serves
// proxyAddr to it, and opens the call again when it ends, until Close.
func (r *Relay) openTunnel(ctx context.Context, proxyAddr string) {
	// The tunnel outlives an interrupt of ctx, like the proxy it serves: the
	// removal of a step can still need it.
	tunnelCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r.stopTunnel = cancel

	go func() {
		for tunnelCtx.Err() == nil {
			r.serveTunnel(tunnelCtx, proxyAddr)
			select {
			case <-tunnelCtx.Done():
			case <-time.After(tunnelRetry):
			}
		}
	}()
}

// serveTunnel opens one ProxyTunnel call and serves it until it ends.
func (r *Relay) serveTunnel(ctx context.Context, proxyAddr string) {
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The relay container needs a moment to serve its control endpoint.
	stream, err := r.client.ProxyTunnel(callCtx, grpc.WaitForReady(true))
	if err != nil {
		log.Ctx(ctx).Debug("open the proxy tunnel", "error", err)
		return
	}
	// An empty message makes the call reach the relay at once. A reader skips
	// it.
	if err = stream.Send(&pb.TunnelData{}); err != nil {
		log.Ctx(ctx).Debug("start the proxy tunnel", "error", err)
		return
	}
	if err = tunnel.Serve(callCtx, tunnel.NewConn(stream, cancel), proxyAddr); err != nil {
		log.Ctx(ctx).Debug("serve the proxy tunnel", "error", err)
	}
}
