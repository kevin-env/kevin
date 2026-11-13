// Package tunnel carries a relay's traffic to kevin's proxy over the one
// connection that the engine opens to the relay.
//
// The engine calls the relay's ProxyTunnel RPC. Both sides then run yamux over
// the two byte streams of that call: the relay opens one yamux stream for each
// connection it forwards, and the engine dials the proxy for each stream. The
// relay needs no address of the host.
package tunnel

import (
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/kevin-env/kevin/protos/pb"
)

// chunkSize is the largest payload that Conn sends in one message.
const chunkSize = 32 << 10

// Stream is one end of a ProxyTunnel call: the client stream of the engine,
// or the server stream of the relay.
type Stream interface {
	Send(msg *pb.TunnelData) error
	Recv() (*pb.TunnelData, error)
}

// Conn presents a [Stream] as a [net.Conn]. A Conn is safe for concurrent use
// by one reader and any number of writers. A deadline has no effect: yamux,
// the only caller, keeps its own timers.
type Conn struct {
	stream Stream
	onDone func()

	sendMu sync.Mutex
	rest   []byte

	closeOnce sync.Once
}

// NewConn wraps stream. Close calls onDone once, which must end the call: the
// engine cancels the call, and the relay returns from its handler.
func NewConn(stream Stream, onDone func()) *Conn {
	return &Conn{stream: stream, onDone: onDone}
}

// Read implements [net.Conn]. It returns [io.EOF] when the peer ends the call.
func (c *Conn) Read(p []byte) (int, error) {
	for len(c.rest) == 0 {
		msg, err := c.stream.Recv()
		if err != nil {
			if err == io.EOF { //nolint:errorlint // the stream returns the bare io.EOF
				return 0, io.EOF
			}
			return 0, fmt.Errorf("tunnel: receive: %w", err)
		}
		c.rest = msg.GetData()
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

// Write implements [net.Conn]. It splits p into messages of at most chunkSize
// bytes.
func (c *Conn) Write(p []byte) (int, error) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()

	sent := 0
	for sent < len(p) {
		end := min(sent+chunkSize, len(p))
		if err := c.stream.Send(&pb.TunnelData{Data: p[sent:end]}); err != nil {
			return sent, fmt.Errorf("tunnel: send: %w", err)
		}
		sent = end
	}
	return sent, nil
}

// Close implements [net.Conn]. It ends the call. Close is idempotent.
func (c *Conn) Close() error {
	c.closeOnce.Do(c.onDone)
	return nil
}

// addr is the address of both ends of a Conn.
type addr struct{}

func (addr) Network() string { return "grpc" }
func (addr) String() string  { return "relay-tunnel" }

// LocalAddr implements [net.Conn].
func (*Conn) LocalAddr() net.Addr { return addr{} }

// RemoteAddr implements [net.Conn].
func (*Conn) RemoteAddr() net.Addr { return addr{} }

// SetDeadline implements [net.Conn]. It does nothing.
func (*Conn) SetDeadline(time.Time) error { return nil }

// SetReadDeadline implements [net.Conn]. It does nothing.
func (*Conn) SetReadDeadline(time.Time) error { return nil }

// SetWriteDeadline implements [net.Conn]. It does nothing.
func (*Conn) SetWriteDeadline(time.Time) error { return nil }

var _ net.Conn = (*Conn)(nil)
