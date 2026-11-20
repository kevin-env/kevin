package proxy_test

import (
	"context"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/proxy"
)

// fakeUpstreamProxy is an upstream proxy. It forwards every request and every
// CONNECT to target, whatever they name, and records what they named.
type fakeUpstreamProxy struct {
	URL string

	mu   sync.Mutex
	seen []string
}

// Seen returns what the proxy was asked, such as "CONNECT example.test:443" or
// "GET http://example.test/".
func (f *fakeUpstreamProxy) Seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seen...)
}

// startUpstreamProxy runs a fake upstream proxy until the test ends. status
// is the answer to every request, and anything but 200 refuses it.
func startUpstreamProxy(t *testing.T, target string, status int) *fakeUpstreamProxy {
	t.Helper()

	f := &fakeUpstreamProxy{}
	forward := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme = "http"
		r.Out.URL.Host = target
		r.Out.Host = r.In.Host
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entry := r.Method + " " + r.Host
		if r.Method != http.MethodConnect {
			entry = r.Method + " " + r.URL.String()
		}
		f.mu.Lock()
		f.seen = append(f.seen, entry)
		f.mu.Unlock()

		if status != http.StatusOK {
			http.Error(w, "refused", status)
			return
		}
		if r.Method != http.MethodConnect {
			forward.ServeHTTP(w, r)
			return
		}
		upstream, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", target)
		if err != nil {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			_ = upstream.Close()
			return
		}
		client, _, err := hijacker.Hijack()
		if err != nil {
			_ = upstream.Close()
			return
		}
		_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() { _, _ = io.Copy(upstream, client); _ = upstream.Close() }()
		go func() { _, _ = io.Copy(client, upstream); _ = client.Close() }()
	}))
	t.Cleanup(srv.Close)
	f.URL = srv.URL
	return f
}

// deadProxy is a proxy URL that refuses connections, for a variable that a
// test wants to prove unused.
const deadProxy = "http://127.0.0.1:1"

// setUpstreamProxyEnv sets the proxy variables of the process. Call it before
// proxy.New, which reads them.
func setUpstreamProxyEnv(t *testing.T, httpProxy, httpsProxy, noProxy string) {
	t.Helper()
	for _, key := range []string{"HTTP_PROXY", "http_proxy"} {
		t.Setenv(key, httpProxy)
	}
	for _, key := range []string{"HTTPS_PROXY", "https_proxy"} {
		t.Setenv(key, httpsProxy)
	}
	for _, key := range []string{"NO_PROXY", "no_proxy"} {
		t.Setenv(key, noProxy)
	}
}

func TestUpstreamProxyTerminated(t *testing.T) {
	t.Run("plain http on port 80 goes to HTTP_PROXY as an absolute-form request", func(t *testing.T) {
		target := createTestUpstream(t, "from the internet")
		fake := startUpstreamProxy(t, getTestURLHost(t, target.URL), http.StatusOK)
		setUpstreamProxyEnv(t, fake.URL, deadProxy, "")
		_, client := startTestProxyWithClientAndEgressFiltering(t, nil, false)

		resp, body := getTestURL(t, client, "http://example.test/")

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "from the internet", body)
		assert.Equal(t, []string{"GET http://example.test/"}, fake.Seen(), "no CONNECT to port 80")
	})

	t.Run("plain http on port 8080 uses HTTP_PROXY when only HTTP_PROXY is set", func(t *testing.T) {
		target := createTestUpstream(t, "from port 8080")
		fake := startUpstreamProxy(t, getTestURLHost(t, target.URL), http.StatusOK)
		setUpstreamProxyEnv(t, fake.URL, "", "")
		_, client := startTestProxyWithClientAndEgressFiltering(t, nil, false)

		_, body := getTestURL(t, client, "http://example.test:8080/")

		assert.Equal(t, "from port 8080", body)
		assert.Equal(t, []string{"GET http://example.test:8080/"}, fake.Seen())
	})

	t.Run("a NO_PROXY host dials directly", func(t *testing.T) {
		fake := startUpstreamProxy(t, "127.0.0.1:1", http.StatusOK)
		setUpstreamProxyEnv(t, fake.URL, fake.URL, "example.test")
		_, client := startTestProxyWithClientAndEgressFiltering(t, nil, false)

		resp, _ := getTestURL(t, client, "http://example.test/")

		assert.Equal(t, http.StatusBadGateway, resp.StatusCode, "the direct dial to an unresolvable name fails")
		assert.Empty(t, fake.Seen(), "the upstream proxy must not see a NO_PROXY host")
	})

	t.Run("a route never uses the upstream proxy", func(t *testing.T) {
		target := createTestUpstream(t, "from the cluster")
		fake := startUpstreamProxy(t, "127.0.0.1:1", http.StatusOK)
		setUpstreamProxyEnv(t, fake.URL, fake.URL, "")
		p, client := startTestProxyWithClientAndEgressFiltering(t, nil, false)
		addRoutes(p, proxy.Route{Host: "app.kevin.test", Upstream: getTestURLHost(t, target.URL)})

		_, body := getTestURL(t, client, "http://app.kevin.test/")

		assert.Equal(t, "from the cluster", body)
		assert.Empty(t, fake.Seen())
	})

	t.Run("a refusal by the upstream proxy reaches the client", func(t *testing.T) {
		fake := startUpstreamProxy(t, "127.0.0.1:1", http.StatusForbidden)
		setUpstreamProxyEnv(t, fake.URL, "", "")
		_, client := startTestProxyWithClientAndEgressFiltering(t, nil, false)

		resp, _ := getTestURL(t, client, "http://example.test/")

		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		assert.Equal(t, []string{"GET http://example.test/"}, fake.Seen())
	})

	t.Run("without proxy variables a request dials directly", func(t *testing.T) {
		target := createTestUpstream(t, "direct")
		setUpstreamProxyEnv(t, "", "", "")
		_, client := startTestProxyWithClientAndEgressFiltering(t, nil, false)

		_, body := getTestURL(t, client, target.URL)

		assert.Equal(t, "direct", body)
	})
}

func TestUpstreamProxyPassthrough(t *testing.T) {
	startPassthrough := func(t *testing.T) *proxy.Proxy {
		t.Helper()
		p, err := proxy.New(newTestIntermediateCA(t), proxy.Options{
			Domain: "kevin.home", Allow: []string{"up.kevin.test"}, Deny: true, Passthrough: true,
		})
		require.NoError(t, err)

		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- p.Serve(ctx, ln) }()
		t.Cleanup(func() {
			cancel()
			require.NoError(t, <-done)
		})
		return p
	}

	t.Run("a tunnel goes through HTTPS_PROXY with CONNECT", func(t *testing.T) {
		const host = "up.kevin.test"
		target := selfSignedTLSUpstream(t, host, "tunneled")
		fake := startUpstreamProxy(t, getTestURLHost(t, target.URL), http.StatusOK)
		setUpstreamProxyEnv(t, deadProxy, fake.URL, "")
		p := startPassthrough(t)
		ownPool := x509.NewCertPool()
		ownPool.AddCert(target.Certificate())
		client := clientTrusting(t, p, ownPool)
		client.Timeout = 10 * time.Second

		resp, body := getTestURL(t, client, "https://"+host+"/")

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "tunneled", body)
		assert.Equal(t, []string{"CONNECT " + host + ":443"}, fake.Seen())
	})

	t.Run("a tunnel ignores HTTP_PROXY", func(t *testing.T) {
		fake := startUpstreamProxy(t, "127.0.0.1:1", http.StatusOK)
		setUpstreamProxyEnv(t, fake.URL, "", "")
		p := startPassthrough(t)
		client := clientTrusting(t, p, newTestIntermediateCA(t).Pool())

		_, err := client.Get("https://up.kevin.test/") //nolint:noctx // test-only request
		require.Error(t, err, "the direct dial to an unresolvable name fails")
		assert.Empty(t, fake.Seen())
	})

	t.Run("a NO_PROXY host tunnels directly", func(t *testing.T) {
		fake := startUpstreamProxy(t, "127.0.0.1:1", http.StatusOK)
		setUpstreamProxyEnv(t, deadProxy, fake.URL, "up.kevin.test")
		p := startPassthrough(t)
		client := clientTrusting(t, p, newTestIntermediateCA(t).Pool())

		_, err := client.Get("https://up.kevin.test/") //nolint:noctx // test-only request
		require.Error(t, err, "the direct dial to an unresolvable name fails")
		assert.Empty(t, fake.Seen())
	})

	t.Run("a refused CONNECT fails the tunnel", func(t *testing.T) {
		fake := startUpstreamProxy(t, "127.0.0.1:1", http.StatusForbidden)
		setUpstreamProxyEnv(t, "", fake.URL, "")
		p := startPassthrough(t)
		client := clientTrusting(t, p, newTestIntermediateCA(t).Pool())

		_, err := client.Get("https://up.kevin.test/") //nolint:noctx // test-only request
		require.Error(t, err)
		assert.Equal(t, []string{"CONNECT up.kevin.test:443"}, fake.Seen())
	})
}
