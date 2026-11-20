package proxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/net/http/httpproxy"
)

// routedKey is the request-context key that marks a request for a registered
// route.
type routedKey struct{}

// withRouted marks ctx as the context of a request for a registered route,
// for dialContext to read.
func withRouted(ctx context.Context) context.Context {
	return context.WithValue(ctx, routedKey{}, true)
}

// routedFromContext reports whether withRouted marked ctx.
func routedFromContext(ctx context.Context) bool {
	routed, _ := ctx.Value(routedKey{}).(bool)
	return routed
}

// dialSchemeKey is the request-context key that carries the URL scheme of the
// request that an unrouted dial serves.
type dialSchemeKey struct{}

// withDialScheme records the URL scheme of the request that a dial serves, for
// dialUnrouted to pick HTTP_PROXY or HTTPS_PROXY by.
func withDialScheme(ctx context.Context, scheme string) context.Context {
	return context.WithValue(ctx, dialSchemeKey{}, scheme)
}

// dialSchemeFromContext returns the scheme that withDialScheme recorded. A
// dial without one serves a tunnel, and tunnels follow HTTPS_PROXY.
func dialSchemeFromContext(ctx context.Context) string {
	if scheme, ok := ctx.Value(dialSchemeKey{}).(string); ok {
		return scheme
	}
	return schemeHTTPS
}

// upstreamProxyFromEnvironment returns the function that picks the proxy for
// an outbound URL from HTTP_PROXY, HTTPS_PROXY and NO_PROXY, the same way the
// standard library does, and the host:port of every proxy those variables
// name. It reads the variables when called, not when the function runs.
func upstreamProxyFromEnvironment() (func(*url.URL) (*url.URL, error), map[string]struct{}) {
	config := httpproxy.FromEnvironment()
	hosts := map[string]struct{}{}
	for _, raw := range []string{config.HTTPProxy, config.HTTPSProxy} {
		if hostPort, ok := proxyHostPort(raw); ok {
			hosts[hostPort] = struct{}{}
		}
	}
	return config.ProxyFunc(), hosts
}

// proxyHostPort returns the host:port that a proxy variable names. It reports
// false for an empty or unparsable value.
func proxyHostPort(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		if u, err = url.Parse(schemeHTTP + "://" + raw); err != nil || u.Host == "" {
			return "", false
		}
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == schemeHTTPS {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port), true
}

// proxyForRequest is p.rp's Transport.Proxy. A plain HTTP request that no
// route claims goes to the upstream proxy named by HTTP_PROXY as an
// absolute-form request, the way a client sends it, so that the proxy need not
// allow a CONNECT to port 80. A TLS request does not come here: it dials
// through dialTLSContext, which tunnels with CONNECT. A routed request never
// uses a proxy.
func (p *Proxy) proxyForRequest(r *http.Request) (*url.URL, error) {
	if routedFromContext(r.Context()) || r.URL.Scheme != schemeHTTP {
		return nil, nil //nolint:nilnil // a nil URL is how Transport.Proxy asks for a direct dial
	}
	proxyURL, err := p.upstreamProxy(r.URL)
	if err != nil {
		return nil, fmt.Errorf("proxy: choose the upstream proxy for %s: %w", r.URL.Host, err)
	}
	return proxyURL, nil
}

// dialUnrouted dials addr for a connection that no route claims. It dials the
// address directly, unless the environment names a proxy for it: then it asks
// that proxy to CONNECT, so that a host whose only way out is an HTTP proxy
// still reaches the internet. Loopback addresses, NO_PROXY entries and the
// upstream proxies themselves dial directly.
func (p *Proxy) dialUnrouted(ctx context.Context, network, addr string) (net.Conn, error) {
	var proxyURL *url.URL
	if _, isProxy := p.upstreamHosts[addr]; !isProxy {
		var err error
		proxyURL, err = p.upstreamProxy(&url.URL{Scheme: dialSchemeFromContext(ctx), Host: addr})
		if err != nil {
			return nil, fmt.Errorf("proxy: choose the upstream proxy for %s: %w", addr, err)
		}
	}
	if proxyURL == nil {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, fmt.Errorf("proxy: dial %s: %w", addr, err)
		}
		return conn, nil
	}
	return dialViaHTTPProxy(ctx, network, proxyURL, addr)
}

// dialViaHTTPProxy dials proxyURL and asks it to CONNECT to target.
func dialViaHTTPProxy(ctx context.Context, network string, proxyURL *url.URL, target string) (net.Conn, error) {
	if proxyURL.Scheme != schemeHTTP {
		return nil, fmt.Errorf("%w: got %q", ErrUpstreamProxyScheme, proxyURL.Scheme)
	}
	proxyAddr := proxyURL.Host
	if _, _, err := net.SplitHostPort(proxyAddr); err != nil {
		proxyAddr = net.JoinHostPort(proxyURL.Hostname(), "80")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, network, proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("proxy: dial the upstream proxy %s: %w", proxyAddr, err)
	}
	tunnel, err := connectThrough(ctx, conn, proxyURL.User, proxyAddr, target)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return tunnel, nil
}

// connectThrough sends CONNECT target over conn, a connection to the proxy at
// proxyAddr, and waits for the answer. The credentials in user go in a
// Proxy-Authorization header and in no error.
func connectThrough(ctx context.Context, conn net.Conn, user *url.Userinfo, proxyAddr, target string) (net.Conn, error) {
	// A cancelled ctx unblocks the reads and writes below.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: target},
		Host:   target,
		Header: make(http.Header),
	}
	if user != nil {
		password, _ := user.Password()
		credentials := base64.StdEncoding.EncodeToString([]byte(user.Username() + ":" + password))
		req.Header.Set("Proxy-Authorization", "Basic "+credentials)
	}
	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("proxy: send CONNECT %s to the upstream proxy %s: %w", target, proxyAddr, err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, fmt.Errorf("proxy: read the CONNECT answer for %s from the upstream proxy %s: %w", target, proxyAddr, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("proxy: the upstream proxy %s refused CONNECT %s: %s", proxyAddr, target, resp.Status)
	}
	if !stop() {
		return nil, fmt.Errorf("proxy: connect through the upstream proxy %s: %w", proxyAddr, ctx.Err())
	}
	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}
