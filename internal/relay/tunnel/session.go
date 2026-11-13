package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

// openWait is how long Open waits for the engine to attach a tunnel.
const openWait = 10 * time.Second

// openPoll is how often Open checks for a tunnel while it waits.
const openPoll = 50 * time.Millisecond

// sessionConfig is the yamux configuration of both ends.
func sessionConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	return cfg
}

// Serve runs the engine end of a tunnel on conn. It dials proxyAddr for each
// stream that the relay opens, and returns when conn ends or ctx is done.
func Serve(ctx context.Context, conn net.Conn, proxyAddr string) error {
	session, err := yamux.Server(conn, sessionConfig())
	if err != nil {
		return fmt.Errorf("tunnel: start the engine end: %w", err)
	}
	defer func() { _ = session.Close() }()

	go func() {
		select {
		case <-ctx.Done():
			_ = session.Close()
		case <-session.CloseChan():
		}
	}()

	for {
		stream, err := session.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, io.EOF) || errors.Is(err, yamux.ErrSessionShutdown) {
				return nil
			}
			return fmt.Errorf("tunnel: accept a stream: %w", err)
		}
		go forwardTo(ctx, stream, proxyAddr)
	}
}

// forwardTo pipes stream to a new connection to proxyAddr.
func forwardTo(ctx context.Context, stream net.Conn, proxyAddr string) {
	var d net.Dialer
	upstream, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		_ = stream.Close()
		return
	}
	pipe(stream, upstream)
}

// Bridge is the relay end of a tunnel. A Bridge is safe for concurrent use.
// The zero value is ready to use.
type Bridge struct {
	mu      sync.Mutex
	session *yamux.Session
}

// Attach makes conn the tunnel that Open uses, and replaces an earlier one.
// It returns when conn ends or ctx is done.
func (b *Bridge) Attach(ctx context.Context, conn net.Conn) error {
	session, err := yamux.Client(conn, sessionConfig())
	if err != nil {
		return fmt.Errorf("tunnel: start the relay end: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = session.Close() })
	defer stop()

	b.mu.Lock()
	old := b.session
	b.session = session
	b.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}

	<-session.CloseChan()
	return nil
}

// Open starts a connection through the tunnel. It waits a short time for the
// engine to attach one.
func (b *Bridge) Open(ctx context.Context) (net.Conn, error) {
	deadline := time.Now().Add(openWait)
	for {
		b.mu.Lock()
		session := b.session
		b.mu.Unlock()

		if session != nil && !session.IsClosed() {
			stream, err := session.Open()
			if err != nil {
				return nil, fmt.Errorf("tunnel: open a stream: %w", err)
			}
			return stream, nil
		}
		if time.Now().After(deadline) {
			return nil, ErrNoTunnel
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("tunnel: wait for the engine: %w", ctx.Err())
		case <-time.After(openPoll):
		}
	}
}

// Serve accepts connections on ln until ctx is done, and pipes each one
// through the tunnel. A connection that cannot open a stream is closed.
func (b *Bridge) Serve(ctx context.Context, ln net.Listener) error {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil //nolint:nilerr // an accept error after cancellation is the shutdown
			}
			return fmt.Errorf("tunnel: accept: %w", err)
		}
		go func() {
			stream, openErr := b.Open(ctx)
			if openErr != nil {
				_ = conn.Close()
				return
			}
			pipe(conn, stream)
		}()
	}
}

// pipe copies between a and b until both directions end, then closes both.
func pipe(a, b net.Conn) {
	var wg sync.WaitGroup
	copyHalf := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		closeWrite(dst)
	}
	wg.Add(2)
	go copyHalf(a, b)
	go copyHalf(b, a)
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

// closeWrite ends the sending direction of c, and keeps the other open. A
// yamux stream ends only its sending side on Close.
func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}
