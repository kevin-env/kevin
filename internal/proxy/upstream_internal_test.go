package proxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serveRaw runs a TCP server that hands each connection to handle, until the
// test ends, and returns its address.
func serveRaw(t *testing.T, handle func(net.Conn)) string {
	t.Helper()

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func() {
				defer conn.Close() //nolint:errcheck // best effort in a test server
				handle(conn)
			}()
		}
	}()
	return ln.Addr().String()
}

// failingConn is a connection whose writes fail.
type failingConn struct{ net.Conn }

func (failingConn) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestDialViaHTTPProxy(t *testing.T) {
	const password = "s3cret-value"
	var mu sync.Mutex
	var gotAuth string
	answer := func(reply string) func(net.Conn) {
		return func(conn net.Conn) {
			req, err := http.ReadRequest(bufio.NewReader(conn))
			if err != nil {
				return
			}
			mu.Lock()
			gotAuth = req.Header.Get("Proxy-Authorization")
			mu.Unlock()
			_, _ = io.WriteString(conn, reply)
		}
	}

	t.Run("a 200 answer opens the tunnel", func(t *testing.T) {
		addr := serveRaw(t, answer("HTTP/1.1 200 Connection Established\r\n\r\n"))

		conn, err := dialViaHTTPProxy(t.Context(), "tcp", &url.URL{Scheme: "http", Host: addr}, "example.test:443")

		require.NoError(t, err)
		require.NoError(t, conn.Close())
	})

	t.Run("bytes sent with the answer are not lost", func(t *testing.T) {
		addr := serveRaw(t, answer("HTTP/1.1 200 OK\r\n\r\nhello"))

		conn, err := dialViaHTTPProxy(t.Context(), "tcp", &url.URL{Scheme: "http", Host: addr}, "example.test:25")

		require.NoError(t, err)
		defer conn.Close() //nolint:errcheck // test cleanup
		assert.IsType(t, &bufferedConn{}, conn)
		got := make([]byte, 5)
		_, err = io.ReadFull(conn, got)
		require.NoError(t, err)
		assert.Equal(t, "hello", string(got))
	})

	t.Run("the credentials go in a header and in no error", func(t *testing.T) {
		addr := serveRaw(t, answer("HTTP/1.1 407 Proxy Authentication Required\r\n\r\n"))
		proxyURL := &url.URL{Scheme: "http", Host: addr, User: url.UserPassword("user", password)}

		_, err := dialViaHTTPProxy(t.Context(), "tcp", proxyURL, "example.test:443")

		require.Error(t, err)
		assert.NotContains(t, err.Error(), password)
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte("user:"+password)), gotAuth)
	})

	t.Run("a refusal is an error that names the status", func(t *testing.T) {
		addr := serveRaw(t, answer("HTTP/1.1 403 Forbidden\r\n\r\n"))

		_, err := dialViaHTTPProxy(t.Context(), "tcp", &url.URL{Scheme: "http", Host: addr}, "example.test:443")

		require.ErrorContains(t, err, "403 Forbidden")
	})

	t.Run("a proxy that closes without an answer is an error", func(t *testing.T) {
		addr := serveRaw(t, func(net.Conn) {})

		_, err := dialViaHTTPProxy(t.Context(), "tcp", &url.URL{Scheme: "http", Host: addr}, "example.test:443")

		require.ErrorContains(t, err, "read the CONNECT answer")
	})

	t.Run("a proxy that cannot be reached is an error", func(t *testing.T) {
		_, err := dialViaHTTPProxy(t.Context(), "tcp", &url.URL{Scheme: "http", Host: "127.0.0.1:1"}, "example.test:443")

		require.ErrorContains(t, err, "dial the upstream proxy")
	})

	t.Run("a scheme other than http is refused", func(t *testing.T) {
		_, err := dialViaHTTPProxy(t.Context(), "tcp", &url.URL{Scheme: "socks5", Host: "127.0.0.1:1"}, "example.test:443")

		require.ErrorIs(t, err, ErrUpstreamProxyScheme)
	})

	t.Run("a cancelled context ends a handshake that gets no answer", func(t *testing.T) {
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		addr := serveRaw(t, func(net.Conn) { <-release })
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(50*time.Millisecond, cancel)

		done := make(chan error, 1)
		go func() {
			_, err := dialViaHTTPProxy(ctx, "tcp", &url.URL{Scheme: "http", Host: addr}, "example.test:443")
			done <- err
		}()

		select {
		case err := <-done:
			require.Error(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("the handshake did not stop")
		}
	})
}

func TestConnectThroughFailsOnAWriteError(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })

	_, err := connectThrough(t.Context(), failingConn{Conn: client}, nil, "proxy:3128", "example.test:443")

	require.ErrorContains(t, err, "send CONNECT example.test:443")
}

func TestDialUnroutedPicksTheVariableByScheme(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]string{}
	record := func(name string) func(net.Conn) {
		return func(conn net.Conn) {
			req, err := http.ReadRequest(bufio.NewReader(conn))
			if err != nil {
				return
			}
			mu.Lock()
			seen[name] = req.Host
			mu.Unlock()
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
		}
	}
	httpAddr := serveRaw(t, record("HTTP_PROXY"))
	httpsAddr := serveRaw(t, record("HTTPS_PROXY"))
	t.Setenv("HTTP_PROXY", "http://"+httpAddr)
	t.Setenv("HTTPS_PROXY", "http://"+httpsAddr)
	t.Setenv("NO_PROXY", "")
	p := &Proxy{}
	p.upstreamProxy, p.upstreamHosts = upstreamProxyFromEnvironment()

	for _, tc := range []struct {
		name string
		ctx  context.Context //nolint:containedctx // a table of contexts
		want string
	}{
		{name: "an upgrade over plain http", ctx: withDialScheme(t.Context(), "http"), want: "HTTP_PROXY"},
		{name: "a tunnel", ctx: t.Context(), want: "HTTPS_PROXY"},
		{name: "an upgrade over TLS", ctx: withDialScheme(t.Context(), "https"), want: "HTTPS_PROXY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			clear(seen)
			mu.Unlock()

			conn, err := p.dialUnrouted(tc.ctx, "tcp", "example.test:8080")
			require.NoError(t, err)
			require.NoError(t, conn.Close())

			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, map[string]string{tc.want: "example.test:8080"}, seen)
		})
	}

	t.Run("the upstream proxies themselves dial directly", func(t *testing.T) {
		assert.Contains(t, p.upstreamHosts, httpAddr)
		assert.Contains(t, p.upstreamHosts, httpsAddr)
	})
}

func TestProxyHostPort(t *testing.T) {
	tests := []struct {
		raw  string
		want string
		ok   bool
	}{
		{raw: "http://proxy.example:3128", want: "proxy.example:3128", ok: true},
		{raw: "http://proxy.example", want: "proxy.example:80", ok: true},
		{raw: "https://proxy.example", want: "proxy.example:443", ok: true},
		{raw: "proxy.example:3128", want: "proxy.example:3128", ok: true},
		{raw: "", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, ok := proxyHostPort(tt.raw)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}
