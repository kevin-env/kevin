package tunnel_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/relay/tunnel"
	"github.com/kevin-env/kevin/protos/pb"
)

// pipeStream is one end of an in-memory stream pair.
type pipeStream struct {
	in  <-chan *pb.TunnelData
	out chan<- *pb.TunnelData
}

// Send copies the payload, as a real gRPC stream does when it marshals the
// message: the caller reuses its buffer when Send returns.
func (s pipeStream) Send(msg *pb.TunnelData) error {
	s.out <- &pb.TunnelData{Data: append([]byte(nil), msg.GetData()...)}
	return nil
}

func (s pipeStream) Recv() (*pb.TunnelData, error) {
	msg, ok := <-s.in
	if !ok {
		return nil, io.EOF
	}
	return msg, nil
}

// streamPair returns the two ends of a stream. Closing the first end's
// connection closes the channel that the second end reads.
func streamPair() (pipeStream, pipeStream) {
	a, b := make(chan *pb.TunnelData, 16), make(chan *pb.TunnelData, 16)
	return pipeStream{in: a, out: b}, pipeStream{in: b, out: a}
}

func TestTunnelCarriesAConnectionToTheProxy(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "proxied "+r.URL.Path)
	}))
	t.Cleanup(proxy.Close)

	relaySide, engineSide := streamPair()
	engineConn := tunnel.NewConn(engineSide, func() {})
	relayConn := tunnel.NewConn(relaySide, func() {})

	go func() { _ = tunnel.Serve(t.Context(), engineConn, proxy.Listener.Addr().String()) }()
	bridge := &tunnel.Bridge{}
	go func() { _ = bridge.Attach(t.Context(), relayConn) }()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = bridge.Serve(t.Context(), ln) }()

	client := &http.Client{Timeout: 5 * time.Second}
	paths := []string{"/a", "/b", "/c"}
	bodies := make([]string, len(paths))
	errs := make([]error, len(paths))
	var wg sync.WaitGroup
	for i, path := range paths {
		wg.Go(func() {
			bodies[i], errs[i] = get(t.Context(), client, "http://"+ln.Addr().String()+path)
		})
	}
	wg.Wait()

	for i, path := range paths {
		require.NoError(t, errs[i])
		assert.Equal(t, "proxied "+path, bodies[i])
	}
}

// get returns the body of a GET request to url.
func get(ctx context.Context, client *http.Client, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return "", fmt.Errorf("new request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("do request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read body: %w", err)
	}
	return string(body), nil
}
