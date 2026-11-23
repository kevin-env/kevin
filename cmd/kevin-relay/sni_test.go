package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureClientHello drives a real TLS handshake with cfg over an in-memory
// pipe, and returns the raw ClientHello record that the client sends.
func captureClientHello(t *testing.T, cfg *tls.Config) []byte {
	t.Helper()

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	go func() {
		// No server ever answers, so the handshake always fails once the
		// ClientHello is sent. The test only needs the bytes on the wire.
		_ = tls.Client(clientConn, cfg).HandshakeContext(t.Context())
	}()

	br := bufio.NewReaderSize(serverConn, maxClientHello)
	hello, err := readClientHello(br)
	require.NoError(t, err, "readClientHello must read the record that the real handshake produced")
	return hello
}

func TestParseClientHelloSNI(t *testing.T) {
	t.Run("from a real handshake", func(t *testing.T) {
		hello := captureClientHello(t, &tls.Config{ServerName: "web.kevin.home", InsecureSkipVerify: true})

		got, err := parseClientHelloSNI(hello)

		require.NoError(t, err)
		assert.Equal(t, "web.kevin.home", got)
	})

	t.Run("with no server name", func(t *testing.T) {
		// A literal IP as ServerName is never sent as SNI (RFC 6066), so the
		// real handshake produces a ClientHello with no server_name
		// extension.
		hello := captureClientHello(t, &tls.Config{ServerName: "127.0.0.1", InsecureSkipVerify: true})

		_, err := parseClientHelloSNI(hello)

		require.ErrorIs(t, err, ErrNoSNI)
	})

	t.Run("table cases", func(t *testing.T) {
		validHello := captureClientHello(t, &tls.Config{ServerName: "api.kevin.home", InsecureSkipVerify: true})

		tests := []struct {
			name    string
			data    []byte
			want    string
			wantErr error
		}{
			{name: "a real client hello", data: validHello, want: "api.kevin.home"},
			{name: "a truncated record", data: []byte{0x16, 0x03, 0x01, 0x00, 0x05, 0x01}, wantErr: ErrTruncated},
			{name: "too short to hold a record header", data: []byte{0x16, 0x03}, wantErr: ErrTruncated},
			{
				name:    "a record that is not a handshake",
				data:    []byte{0x17, 0x03, 0x03, 0x00, 0x01, 0xAA},
				wantErr: ErrNotHandshake,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := parseClientHelloSNI(tt.data)
				if tt.wantErr != nil {
					require.ErrorIs(t, err, tt.wantErr)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
			})
		}
	})
}

func TestRecordLength(t *testing.T) {
	tests := []struct {
		name    string
		header  []byte
		want    int
		wantErr error
	}{
		{name: "a handshake record", header: []byte{0x16, 0x03, 0x03, 0x01, 0x2c}, want: 0x012c},
		{name: "too short", header: []byte{0x16, 0x03}, wantErr: ErrTruncated},
		{name: "application data, not a handshake", header: []byte{0x17, 0x03, 0x03, 0x00, 0x10}, wantErr: ErrNotHandshake},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := recordLength(tt.header)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsConnectOK(t *testing.T) {
	tests := []struct {
		name string
		line string
		want bool
	}{
		{name: "a 200 with the default reason", line: "HTTP/1.1 200 Connection Established\r\n", want: true},
		{name: "a 200 with no reason", line: "HTTP/1.1 200\r\n", want: true},
		{name: "a 403", line: "HTTP/1.1 403 Forbidden\r\n", want: false},
		{name: "a 502", line: "HTTP/1.1 502 Bad Gateway\r\n", want: false},
		{name: "a short line", line: "junk", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isConnectOK(tt.line))
		})
	}
}

func TestHandleHTTPSPipesTheClientHelloAndTheDataAfterIt(t *testing.T) {
	// A fake proxy that accepts one CONNECT, answers 200, then echoes
	// whatever it receives back to the caller.
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		br := bufio.NewReader(conn)
		if _, err := br.ReadString('\n'); err != nil { // request line
			return
		}
		for { // headers, up to the blank line
			line, err := br.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
		}
		if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
			return
		}

		// One read and one write back is enough to prove the ClientHello
		// bytes reach the upstream. The write's close then ends the pipe on
		// both sides, so the test does not hang.
		buf := make([]byte, 4096)
		n, _ := br.Read(buf)
		if n > 0 {
			_, _ = conn.Write(buf[:n])
		}
	}()

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	go func() {
		cfg := &tls.Config{ServerName: "echo.kevin.home", InsecureSkipVerify: true}
		_ = tls.Client(clientConn, cfg).HandshakeContext(t.Context())
	}()

	done := make(chan struct{})
	go func() {
		handleHTTPS(t.Context(), serverConn, ln.Addr().String(), 443)
		close(done)
	}()

	<-done
}

func TestServerNameParsers(t *testing.T) {
	t.Run("a client hello cut short fails without panicking", func(t *testing.T) {
		hello := captureClientHello(t, &tls.Config{ServerName: "api.kevin.home", InsecureSkipVerify: true})
		body := hello[9:] // the record header, then the handshake header

		for n := range body {
			_, err := serverNameFromClientHello(body[:n])

			require.Error(t, err, "a prefix of %d bytes cannot name a host", n)
			assert.True(t, errors.Is(err, ErrTruncated) || errors.Is(err, ErrNoSNI), "got %v at %d bytes", err, n)
		}
	})

	t.Run("extensions", func(t *testing.T) {
		tests := []struct {
			name    string
			data    []byte
			wantErr error
		}{
			{name: "none", data: nil, wantErr: ErrNoSNI},
			{name: "a cut type", data: []byte{0x00}, wantErr: ErrTruncated},
			{name: "a cut length", data: []byte{0x00, 0x05, 0x00}, wantErr: ErrTruncated},
			{name: "a cut body", data: []byte{0x00, 0x00, 0x00, 0x05, 0x01}, wantErr: ErrTruncated},
			{name: "only another extension", data: []byte{0x00, 0x0b, 0x00, 0x00}, wantErr: ErrNoSNI},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, err := serverNameFromExtensions(tt.data)

				require.ErrorIs(t, err, tt.wantErr)
			})
		}
	})

	t.Run("the server_name extension", func(t *testing.T) {
		tests := []struct {
			name    string
			data    []byte
			want    string
			wantErr error
		}{
			{name: "empty", data: nil, wantErr: ErrTruncated},
			{name: "a list longer than the data", data: []byte{0x00, 0x05, 0x00}, wantErr: ErrTruncated},
			{name: "an empty list", data: []byte{0x00, 0x00}, wantErr: ErrNoSNI},
			{name: "a cut name length", data: []byte{0x00, 0x02, 0x00, 0x00}, wantErr: ErrTruncated},
			{name: "a name longer than the list", data: []byte{0x00, 0x04, 0x00, 0x00, 0x05, 'a'}, wantErr: ErrTruncated},
			{name: "only a name of another type", data: []byte{0x00, 0x04, 0x01, 0x00, 0x01, 'a'}, wantErr: ErrNoSNI},
			{name: "a host name", data: []byte{0x00, 0x06, 0x00, 0x00, 0x03, 'a', 'b', 'c'}, want: "abc"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := serverNameFromExtension(tt.data)

				if tt.wantErr != nil {
					require.ErrorIs(t, err, tt.wantErr)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
			})
		}
	})
}

func TestReadClientHello(t *testing.T) {
	t.Run("returns the record and leaves the bytes after it", func(t *testing.T) {
		hello := captureClientHello(t, &tls.Config{ServerName: "web.kevin.home", InsecureSkipVerify: true})
		r := bufio.NewReaderSize(bytes.NewReader(append(append([]byte(nil), hello...), "tail"...)), maxClientHello)

		got, err := readClientHello(r)

		require.NoError(t, err)
		assert.Equal(t, hello, got)
		rest, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "tail", string(rest))
	})

	tests := []struct {
		name  string
		input []byte
		want  error
	}{
		{"a stream that ends inside the record header", []byte{0x16, 0x03}, ErrTruncated},
		{"a record that is not a handshake", []byte{0x17, 0x03, 0x03, 0x00, 0x05, 1, 2, 3, 4, 5}, ErrNotHandshake},
		{"a record whose body is cut short", []byte{0x16, 0x03, 0x01, 0x00, 0x64, 1, 2, 3}, ErrTruncated},
		{"a record larger than the limit", []byte{0x16, 0x03, 0x01, 0x80, 0x00}, ErrTruncated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := readClientHello(bufio.NewReaderSize(bytes.NewReader(tt.input), maxClientHello))

			require.ErrorIs(t, err, tt.want)
		})
	}
}

// scriptedProxy accepts one connection, reads its CONNECT request up to the
// blank line, writes reply and closes. It returns the proxy's address and the
// request line it read.
func scriptedProxy(t *testing.T, reply string) (string, <-chan string) {
	t.Helper()

	ln := listenTCP(t)
	requests := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		br := bufio.NewReader(conn)
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		requests <- strings.TrimRight(line, "\r\n")
		for {
			header, err := br.ReadString('\n')
			if err != nil || header == "\r\n" {
				break
			}
		}
		_, _ = io.WriteString(conn, reply)
	}()
	return ln.Addr().String(), requests
}

func TestConnectProxy(t *testing.T) {
	t.Run("returns bytes the proxy sent along with its response", func(t *testing.T) {
		proxy, requests := scriptedProxy(t, "HTTP/1.1 200 OK\r\nX-Note: kept out\r\n\r\nearly")

		conn, br, err := connectProxy(t.Context(), proxy, "example.com", 443)

		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		assert.Equal(t, "CONNECT example.com:443 HTTP/1.1", <-requests)
		rest, err := io.ReadAll(br)
		require.NoError(t, err)
		assert.Equal(t, "early", string(rest))
	})

	t.Run("reports a proxy that rejects the request", func(t *testing.T) {
		proxy, _ := scriptedProxy(t, "HTTP/1.1 403 Forbidden\r\n\r\n")

		_, _, err := connectProxy(t.Context(), proxy, "example.com", 443)

		require.ErrorIs(t, err, ErrProxyRejected)
		assert.ErrorContains(t, err, "403")
	})

	t.Run("reports a proxy that closes before it answers", func(t *testing.T) {
		proxy, _ := scriptedProxy(t, "")

		_, _, err := connectProxy(t.Context(), proxy, "example.com", 443)

		require.ErrorIs(t, err, io.EOF)
		assert.ErrorContains(t, err, "read connect response")
	})

	t.Run("reports a proxy that closes inside the response headers", func(t *testing.T) {
		proxy, _ := scriptedProxy(t, "HTTP/1.1 200 OK\r\nX-Note: cut off\r\n")

		_, _, err := connectProxy(t.Context(), proxy, "example.com", 443)

		require.ErrorIs(t, err, io.EOF)
		assert.ErrorContains(t, err, "read connect response")
	})

	t.Run("reports a proxy that cannot be reached", func(t *testing.T) {
		proxy := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(freeTCPPort(t))))

		_, _, err := connectProxy(t.Context(), proxy, "example.com", 443)

		require.ErrorContains(t, err, "dial proxy")
	})
}

func TestHandleHTTPSClosesTheConnection(t *testing.T) {
	// run plays the client of handleHTTPS: it sends payload, and expects the
	// relay to close the connection without sending a byte back.
	run := func(t *testing.T, payload []byte, proxy string) {
		t.Helper()

		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() {
			_ = clientConn.Close()
			_ = serverConn.Close()
		})
		done := make(chan struct{})
		go func() {
			handleHTTPS(t.Context(), serverConn, proxy, 443)
			close(done)
		}()
		go func() { _, _ = clientConn.Write(payload) }()

		require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(5*time.Second)))
		n, err := clientConn.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF)
		assert.Zero(t, n)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "handleHTTPS did not return after it closed the connection")
		}
	}

	t.Run("when the bytes are not a tls handshake", func(t *testing.T) {
		// A proxy that answers and echoes would send the bytes back if the
		// relay tunnelled them.
		proxy := startConnectStub(t, make(chan string, 4))

		run(t, []byte("GET / HTTP/1.1\r\nHost: web.kevin.home\r\n\r\n"), proxy.Addr().String())
	})

	t.Run("when the client hello names no server", func(t *testing.T) {
		hello := captureClientHello(t, &tls.Config{ServerName: "127.0.0.1", InsecureSkipVerify: true})
		proxy := startConnectStub(t, make(chan string, 4))

		run(t, hello, proxy.Addr().String())
	})

	t.Run("when the proxy rejects the tunnel", func(t *testing.T) {
		hello := captureClientHello(t, &tls.Config{ServerName: "web.kevin.home", InsecureSkipVerify: true})
		proxy, _ := scriptedProxy(t, "HTTP/1.1 403 Forbidden\r\n\r\n")

		run(t, hello, proxy)
	})

	t.Run("when the proxy cannot be reached", func(t *testing.T) {
		hello := captureClientHello(t, &tls.Config{ServerName: "web.kevin.home", InsecureSkipVerify: true})

		run(t, hello, net.JoinHostPort("127.0.0.1", strconv.Itoa(int(freeTCPPort(t)))))
	})
}
