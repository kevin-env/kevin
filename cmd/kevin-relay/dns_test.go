package main

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMatchesDomain(t *testing.T) {
	tests := []struct {
		name   string
		qname  string
		domain string
		want   bool
	}{
		{name: "the bare domain", qname: "kevin.home.", domain: "kevin.home", want: true},
		{name: "a subdomain", qname: "web.kevin.home.", domain: "kevin.home", want: true},
		{name: "a deeper subdomain", qname: "api.web.kevin.home.", domain: "kevin.home", want: true},
		{
			name: "a name that merely ends with the same letters", qname: "notkevin.home.",
			domain: "kevin.home", want: false,
		},
		{name: "a different domain", qname: "web.other.test.", domain: "kevin.home", want: false},
		{name: "mixed case", qname: "WEB.Kevin.Home.", domain: "kevin.home", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := matchesDomain(tt.qname, tt.domain)
			assert.Equal(t, tt.want, got, "a suffix match must require a dot boundary")
		})
	}
}

func TestDNSRelayAnswers(t *testing.T) {
	t.Run("an A query under the domain", func(t *testing.T) {
		relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5"}, "127.0.0.11:53", testFakeIPPool(t))

		req := new(dns.Msg)
		req.SetQuestion("web.kevin.home.", dns.TypeA)

		reply := relay.answer(req, relay.self)

		require.Len(t, reply.Answer, 1, "an A query under the domain must get one answer")
		a, ok := reply.Answer[0].(*dns.A)
		require.True(t, ok, "the answer must be an A record")
		assert.Equal(t, "10.0.0.5", a.A.String())
		assert.Equal(t, dns.RcodeSuccess, reply.Rcode)
	})

	t.Run("an AAAA query with no v6 address gets no records and no error", func(t *testing.T) {
		relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5"}, "127.0.0.11:53", testFakeIPPool(t))

		req := new(dns.Msg)
		req.SetQuestion("web.kevin.home.", dns.TypeAAAA)

		reply := relay.answer(req, relay.self)

		assert.Empty(t, reply.Answer, "an AAAA query must get no answer, not an error")
		assert.Equal(t, dns.RcodeSuccess, reply.Rcode, "an empty AAAA must answer NOERROR, not NXDOMAIN")
	})

	t.Run("an AAAA query under the domain, dual-stack", func(t *testing.T) {
		relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5", V6: "fd00::5"}, "127.0.0.11:53", testFakeIPPool(t))

		req := new(dns.Msg)
		req.SetQuestion("web.kevin.home.", dns.TypeAAAA)

		reply := relay.answer(req, relay.self)

		require.Len(t, reply.Answer, 1, "an AAAA query under the domain must get one answer when the relay has a v6 address")
		aaaa, ok := reply.Answer[0].(*dns.AAAA)
		require.True(t, ok, "the answer must be an AAAA record")
		assert.Equal(t, "fd00::5", aaaa.AAAA.String())
		assert.Equal(t, dns.RcodeSuccess, reply.Rcode)
	})
}

func TestDNSRelayIntercept(t *testing.T) {
	t.Run("an exact intercepted host", func(t *testing.T) {
		relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5"}, "127.0.0.11:53", testFakeIPPool(t))
		relay.SetIntercepts([]string{"s3.us-east-1.amazonaws.com"})

		assert.True(t, relay.matchesIntercept("s3.us-east-1.amazonaws.com."))
		assert.False(t, relay.matchesIntercept("other.example.com."))
	})

	t.Run("a wildcard intercepted host", func(t *testing.T) {
		relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5"}, "127.0.0.11:53", testFakeIPPool(t))
		relay.SetIntercepts([]string{"*.s3.us-east-1.amazonaws.com"})

		assert.True(t, relay.matchesIntercept("bucket.s3.us-east-1.amazonaws.com."))
		assert.False(t, relay.matchesIntercept("s3.us-east-1.amazonaws.com."),
			"a wildcard must not match the bare domain")
	})

	t.Run("listing the same host twice is a no-op", func(t *testing.T) {
		relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5"}, "127.0.0.11:53", testFakeIPPool(t))
		relay.SetIntercepts([]string{"s3.us-east-1.amazonaws.com", "s3.us-east-1.amazonaws.com"})

		assert.Len(t, relay.intercepts, 1)
	})

	t.Run("a second call replaces the hosts of the first", func(t *testing.T) {
		relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5"}, "127.0.0.11:53", testFakeIPPool(t))
		relay.SetIntercepts([]string{"old.example.com", "*.old.example.com"})

		relay.SetIntercepts([]string{"new.example.com"})

		assert.False(t, relay.matchesIntercept("old.example.com."))
		assert.False(t, relay.matchesIntercept("a.old.example.com."))
		assert.True(t, relay.matchesIntercept("new.example.com."))
	})

	t.Run("an intercepted host resolves to an allocated fake address, not self", func(t *testing.T) {
		relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5"}, "127.0.0.11:53", testFakeIPPool(t))
		relay.SetIntercepts([]string{"s3.us-east-1.amazonaws.com"})

		req := new(dns.Msg)
		req.SetQuestion("s3.us-east-1.amazonaws.com.", dns.TypeA)

		addrs, err := relay.fakeIPs.allocate("s3.us-east-1.amazonaws.com")
		require.NoError(t, err)
		reply := relay.answer(req, addrs)

		require.Len(t, reply.Answer, 1)
		a, ok := reply.Answer[0].(*dns.A)
		require.True(t, ok)
		assert.Equal(t, addrs.V4, a.A.String())
		assert.NotEqual(t, "10.0.0.5", a.A.String(), "an intercept must never answer with the relay's own address")
	})
}

// testFakeIPPool builds a fakeIPPool from real, if tiny, default-sized
// ranges - large enough that a single test never exhausts one.
func testFakeIPPool(t *testing.T) *fakeIPPool {
	t.Helper()
	p, err := newFakeIPPool("198.18.0.0/15", "100::/64")
	require.NoError(t, err)
	return p
}

func TestDNSServerForwardsAQueryOutsideTheDomain(t *testing.T) {
	upstream := startFakeUpstreamDNS(t)

	relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5"}, upstream, testFakeIPPool(t))
	srv, err := bindDNSServer(t.Context(), "127.0.0.1:0", relay)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() { _ = srv.run(ctx) }()

	client := dns.Client{Timeout: 2 * time.Second}
	req := new(dns.Msg)
	req.SetQuestion("example.com.", dns.TypeA)

	reply, _, err := client.Exchange(req, srv.addr())
	require.NoError(t, err)
	require.Len(t, reply.Answer, 1, "a query outside the domain must reach the upstream and come back unchanged")
	a, ok := reply.Answer[0].(*dns.A)
	require.True(t, ok)
	assert.Equal(t, "93.184.216.34", a.A.String())
}

// fakeUpstreamHandler answers every A query with a fixed address.
func fakeUpstreamHandler() *dns.ServeMux {
	mux := dns.NewServeMux()
	mux.HandleFunc(".", func(w dns.ResponseWriter, req *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(req)
		rr, err := dns.NewRR(req.Question[0].Name + " 30 IN A 93.184.216.34")
		if err == nil {
			m.Answer = append(m.Answer, rr)
		}
		_ = w.WriteMsg(m)
	})
	return mux
}

// startFakeUpstreamDNS runs a minimal DNS server over UDP that answers every
// A query with a fixed address, and returns its address.
func startFakeUpstreamDNS(t *testing.T) string {
	t.Helper()

	var lc net.ListenConfig
	pc, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := &dns.Server{PacketConn: pc, Handler: fakeUpstreamHandler()}
	startFakeDNSServer(t, srv)
	return pc.LocalAddr().String()
}

// startFakeUpstreamDNSTCP is startFakeUpstreamDNS over TCP only.
func startFakeUpstreamDNSTCP(t *testing.T) string {
	t.Helper()

	ln := listenTCP(t)
	startFakeDNSServer(t, &dns.Server{Listener: ln, Net: "tcp", Handler: fakeUpstreamHandler()})
	return ln.Addr().String()
}

// startFakeDNSServer serves srv until the test ends, and returns once it
// accepts queries.
func startFakeDNSServer(t *testing.T, srv *dns.Server) {
	t.Helper()

	ready := make(chan struct{})
	srv.NotifyStartedFunc = func() { close(ready) }
	go func() { _ = srv.ActivateAndServe() }()
	t.Cleanup(func() { _ = srv.ShutdownContext(t.Context()) })
	<-ready
}

func TestDNSServerRun(t *testing.T) {
	t.Run("stops when its context ended before the servers started", func(t *testing.T) {
		relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5"}, "127.0.0.1:1", testFakeIPPool(t))
		srv, err := bindDNSServer(t.Context(), "127.0.0.1:0", relay)
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		done := make(chan error, 1)
		go func() { done <- srv.run(ctx) }()

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "run kept serving after its context ended")
		}
	})
}

func TestBindEphemeral(t *testing.T) {
	inUse := fmt.Errorf("relay: listen dns tcp: %w", syscall.EADDRINUSE)
	// bindAfter returns a bind function that fails with err n times, then succeeds.
	bindAfter := func(calls *int, n int, err error) func() (*dnsServer, error) {
		return func() (*dnsServer, error) {
			*calls++
			if *calls <= n {
				return nil, err
			}
			return &dnsServer{}, nil
		}
	}

	t.Run("binds a fresh port when the ephemeral one is taken", func(t *testing.T) {
		var calls int

		srv, err := bindEphemeral("127.0.0.1:0", bindAfter(&calls, 3, inUse))

		require.NoError(t, err)
		assert.NotNil(t, srv)
		assert.Equal(t, 4, calls)
	})

	t.Run("gives up after the attempt limit", func(t *testing.T) {
		var calls int

		_, err := bindEphemeral(":0", bindAfter(&calls, dnsBindAttempts+5, inUse))

		require.ErrorIs(t, err, syscall.EADDRINUSE)
		assert.Equal(t, dnsBindAttempts, calls)
	})

	t.Run("reports a taken fixed port at once", func(t *testing.T) {
		var calls int

		_, err := bindEphemeral("127.0.0.1:5353", bindAfter(&calls, 3, inUse))

		require.ErrorIs(t, err, syscall.EADDRINUSE)
		assert.Equal(t, 1, calls)
	})

	t.Run("does not retry an error that a new port cannot fix", func(t *testing.T) {
		var calls int

		_, err := bindEphemeral("127.0.0.1:0", bindAfter(&calls, 3, syscall.EACCES))

		require.ErrorIs(t, err, syscall.EACCES)
		assert.Equal(t, 1, calls)
	})
}

// recordingWriter keeps the reply that a handler writes.
type recordingWriter struct {
	dns.ResponseWriter

	remote net.Addr
	reply  *dns.Msg
}

func (w *recordingWriter) RemoteAddr() net.Addr { return w.remote }

func (w *recordingWriter) WriteMsg(m *dns.Msg) error {
	w.reply = m
	return nil
}

func TestServeDNS(t *testing.T) {
	udpClient := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5353}
	tcpClient := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5353}

	t.Run("fails an intercepted query once the fake addresses run out", func(t *testing.T) {
		pool, err := newFakeIPPool("198.18.0.0/30", "100::/64")
		require.NoError(t, err)
		for _, host := range []string{"a.example.com", "b.example.com", "c.example.com"} {
			_, err = pool.allocate(host)
			require.NoError(t, err)
		}
		relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5"}, "127.0.0.1:1", pool)
		relay.SetIntercepts([]string{"d.example.com"})
		req := new(dns.Msg)
		req.SetQuestion("d.example.com.", dns.TypeA)
		w := &recordingWriter{remote: udpClient}

		relay.ServeDNS(w, req)

		require.NotNil(t, w.reply)
		assert.Equal(t, dns.RcodeServerFailure, w.reply.Rcode)
		assert.Empty(t, w.reply.Answer)
	})

	t.Run("fails a forwarded query when the upstream cannot be reached", func(t *testing.T) {
		upstream := net.JoinHostPort("127.0.0.1", strconv.Itoa(freeUDPPorts(t, 1)[0]))
		relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5"}, upstream, testFakeIPPool(t))
		relay.client.Timeout = 2 * time.Second
		req := new(dns.Msg)
		req.SetQuestion("example.com.", dns.TypeA)
		w := &recordingWriter{remote: udpClient}

		relay.ServeDNS(w, req)

		require.NotNil(t, w.reply)
		assert.Equal(t, dns.RcodeServerFailure, w.reply.Rcode)
	})

	t.Run("forwards a query from a tcp client over tcp", func(t *testing.T) {
		relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5"}, startFakeUpstreamDNSTCP(t), testFakeIPPool(t))
		relay.client.Timeout = 2 * time.Second
		req := new(dns.Msg)
		req.SetQuestion("example.com.", dns.TypeA)
		w := &recordingWriter{remote: tcpClient}

		relay.ServeDNS(w, req)

		require.NotNil(t, w.reply)
		require.Len(t, w.reply.Answer, 1, "an upstream that only serves tcp answers only if the relay used tcp")
	})

	t.Run("forwards a query that carries two questions unchanged", func(t *testing.T) {
		// A DNS server library refuses such a query before any handler runs,
		// so the upstream here is a bare socket that reports what it received.
		pc := listenUDP(t)
		questions := make(chan int, 1)
		go func() {
			buf := make([]byte, 1500)
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var got dns.Msg
			if got.Unpack(buf[:n]) != nil {
				return
			}
			questions <- len(got.Question)
			reply := new(dns.Msg)
			reply.SetReply(&got)
			reply.Answer = append(reply.Answer, &dns.A{
				Hdr: dns.RR_Header{Name: got.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 30},
				A:   net.IPv4(192, 0, 2, 7),
			})
			if packed, err := reply.Pack(); err == nil {
				_, _ = pc.WriteTo(packed, from)
			}
		}()
		relay := newDNSRelay("kevin.home", selfAddrs{V4: "10.0.0.5"}, pc.LocalAddr().String(), testFakeIPPool(t))
		relay.client.Timeout = 2 * time.Second
		req := new(dns.Msg)
		req.SetQuestion("web.kevin.home.", dns.TypeA)
		req.Question = append(req.Question, dns.Question{Name: "example.com.", Qtype: dns.TypeA, Qclass: dns.ClassINET})
		w := &recordingWriter{remote: udpClient}

		relay.ServeDNS(w, req)

		require.NotNil(t, w.reply)
		require.Len(t, w.reply.Answer, 1)
		a, ok := w.reply.Answer[0].(*dns.A)
		require.True(t, ok)
		require.Equal(t, "192.0.2.7", a.A.String(), "the upstream answers it, not the relay's own address")
		select {
		case got := <-questions:
			assert.Equal(t, 2, got)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "the upstream never received the query")
		}
	})
}
