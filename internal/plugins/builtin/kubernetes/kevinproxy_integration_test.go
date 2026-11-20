//go:build integration

package kubernetes

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/pki/ca"
	"github.com/kevin-env/kevin/internal/proxy"
)

// startKevinProxy runs a kevin proxy on a loopback port until the test ends,
// the way a real run does, and returns its address. The proxy signs its leaf
// certificates with authority and reaches the internet the way the host does,
// through the proxy variables of the test process when it has them.
func startKevinProxy(t *testing.T, authority *ca.CA, domain string) string {
	t.Helper()

	p, err := proxy.New(authority, proxy.Options{Domain: domain})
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
	return ln.Addr().String()
}

// kevinProxyEnv is the proxy environment that the engine gives a workload.
// endpoint is the relay's proxy endpoint on the project network.
func kevinProxyEnv(endpoint, network string) map[string]string {
	url := "http://" + endpoint
	direct := strings.Join([]string{"localhost", "127.0.0.1", "::1", network, ".svc", ".cluster.local"}, ",")
	return map[string]string{
		"HTTP_PROXY": url, "HTTPS_PROXY": url, "http_proxy": url, "https_proxy": url,
		"NO_PROXY": direct, "no_proxy": direct,
	}
}
