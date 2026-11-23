package tunnel_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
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

// failingStream fails every call with err.
type failingStream struct{ err error }

func (s failingStream) Send(*pb.TunnelData) error     { return s.err }
func (s failingStream) Recv() (*pb.TunnelData, error) { return nil, s.err }

func TestConn(t *testing.T) {
	t.Run("Close ends the call once however often it is called", func(t *testing.T) {
		a, _ := streamPair()
		var done int
		conn := tunnel.NewConn(a, func() { done++ })

		require.NoError(t, conn.Close())
		require.NoError(t, conn.Close())

		assert.Equal(t, 1, done)
	})

	t.Run("Write splits a large payload into messages that Read returns whole", func(t *testing.T) {
		a, b := streamPair()
		payload := bytes.Repeat([]byte("x"), 100<<10)

		n, err := tunnel.NewConn(a, func() {}).Write(payload)
		require.NoError(t, err)
		require.Equal(t, len(payload), n)

		var received []byte
		var messages int
		for len(received) < len(payload) {
			select {
			case msg := <-b.in:
				assert.LessOrEqual(t, len(msg.GetData()), 32<<10)
				received = append(received, msg.GetData()...)
				messages++
			case <-time.After(5 * time.Second):
				require.FailNow(t, "Write sent fewer bytes than it reported", "received %d of %d", len(received), len(payload))
			}
		}
		assert.Equal(t, payload, received)
		assert.Greater(t, messages, 1, "a payload larger than one chunk takes several messages")
	})

	t.Run("Read hands out the rest of a message on the next call", func(t *testing.T) {
		a, b := streamPair()
		_, err := tunnel.NewConn(a, func() {}).Write([]byte("abcdef"))
		require.NoError(t, err)
		receiver := tunnel.NewConn(b, func() {})

		first := make([]byte, 4)
		n, err := receiver.Read(first)
		require.NoError(t, err)
		assert.Equal(t, "abcd", string(first[:n]))

		second := make([]byte, 4)
		n, err = receiver.Read(second)
		require.NoError(t, err)
		assert.Equal(t, "ef", string(second[:n]))
	})

	t.Run("Read returns io.EOF when the peer ends the call", func(t *testing.T) {
		a, b := streamPair()
		close(a.out)

		_, err := tunnel.NewConn(b, func() {}).Read(make([]byte, 1))

		require.ErrorIs(t, err, io.EOF)
	})

	t.Run("a failed receive is wrapped", func(t *testing.T) {
		_, err := tunnel.NewConn(failingStream{err: assert.AnError}, func() {}).Read(make([]byte, 1))

		require.ErrorIs(t, err, assert.AnError)
		require.NotErrorIs(t, err, io.EOF)
		assert.ErrorContains(t, err, "tunnel: receive")
	})

	t.Run("a failed send reports the bytes sent and wraps the error", func(t *testing.T) {
		n, err := tunnel.NewConn(failingStream{err: assert.AnError}, func() {}).Write([]byte("abc"))

		require.ErrorIs(t, err, assert.AnError)
		require.ErrorContains(t, err, "tunnel: send")
		assert.Zero(t, n)
	})
}

func TestBridgeOpen(t *testing.T) {
	t.Run("gives up with ErrNoTunnel when the engine never attaches", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, err := (&tunnel.Bridge{}).Open(t.Context())

			require.ErrorIs(t, err, tunnel.ErrNoTunnel)
		})
	})

	t.Run("stops waiting when the context ends", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := (&tunnel.Bridge{}).Open(ctx)

		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestBridgeAttach(t *testing.T) {
	t.Run("a new tunnel replaces and closes the earlier one", func(t *testing.T) {
		relaySide, engineSide := streamPair()
		go func() { _ = tunnel.Serve(t.Context(), tunnel.NewConn(engineSide, func() {}), "127.0.0.1:1") }()
		bridge := &tunnel.Bridge{}
		first := make(chan error, 1)
		go func() { first <- bridge.Attach(t.Context(), tunnel.NewConn(relaySide, func() {})) }()
		stream, err := bridge.Open(t.Context())
		require.NoError(t, err)
		require.NoError(t, stream.Close())

		replacement, _ := streamPair()
		go func() { _ = bridge.Attach(t.Context(), tunnel.NewConn(replacement, func() {})) }()

		select {
		case err = <-first:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "the earlier tunnel stayed open after a new one attached")
		}
	})
}

func TestServe(t *testing.T) {
	t.Run("returns nil when its context ends", func(t *testing.T) {
		relaySide, engineSide := streamPair()
		// Closing the conn ends the call, which unblocks the Recv that yamux waits on.
		engineConn := tunnel.NewConn(engineSide, func() { close(relaySide.out) })
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- tunnel.Serve(ctx, engineConn, "127.0.0.1:1") }()

		cancel()

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "Serve did not return after its context ended")
		}
	})

	t.Run("ends a stream whose proxy is unreachable instead of hanging", func(t *testing.T) {
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		unreachable := ln.Addr().String()
		require.NoError(t, ln.Close())

		relaySide, engineSide := streamPair()
		go func() { _ = tunnel.Serve(t.Context(), tunnel.NewConn(engineSide, func() {}), unreachable) }()
		bridge := &tunnel.Bridge{}
		go func() { _ = bridge.Attach(t.Context(), tunnel.NewConn(relaySide, func() {})) }()

		stream, err := bridge.Open(t.Context())
		require.NoError(t, err)
		require.NoError(t, stream.SetReadDeadline(time.Now().Add(5*time.Second)))

		_, err = stream.Read(make([]byte, 1))

		require.ErrorIs(t, err, io.EOF)
	})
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
