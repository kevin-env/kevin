//go:build e2e

package e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

// webCUE brings up nginx and a proxy-free container that probes it, both
// reachable through routes. It matches examples/web, minus the hardcoded ports.
const webCUE = `project: "%s"

env: {
	web: {
		uses:  "builtin:container"
		label: "Web Server"
		with: {
			image:  "nginx:alpine"
			expose: web: {port: 80}
		}
	}
	web_route: {
		uses:  "builtin:route"
		label: "Web Route"
		needs: ["web"]
		with: routes: [{host: "web", address: "${needs.web.out.host_80}"}]
	}
	noproxy: {
		uses:  "builtin:container"
		label: "No Proxy"
		needs: ["web", "web_route"]
		with: {
			proxy: false
			image: "busybox:stable"
			expose: probe: {port: 8080}
			// Retry while nginx finishes starting before exposing the result.
			cmd: ["sh", "-c", "for i in 1 2 3 4 5 6 7 8 9 10; do if wget -qO /dev/null http://web.kevin.home/; then mkdir -p /tmp/probe; echo reached > /tmp/probe/index.html; exec httpd -f -p 8080 -h /tmp/probe; fi; sleep 1; done; exit 1"]
		}
	}
	probe_route: {
		uses: "builtin:route"
		needs: ["noproxy"]
		with: routes: [{host: "probe", address: "${needs.noproxy.out.host_8080}"}]
	}
}
`

var addrRE = regexp.MustCompile(`(?m)^  (console|proxy)\s+http://(\S+)$`)

// ProxySuite covers a user going through the proxy: TLS termination,
// routing, NO_PROXY, and egress control. SetupSuite brings up one
// web-style project once, shared read-only across the TLS/PAC/deny tests;
// the egress-allow and egress-deny-false variants each need their own
// config, so they run their own project per test.
//
// Tier: e2e.
type ProxySuite struct {
	e2eSuite

	dir       string
	proxyAddr string
	rootCAs   *x509.CertPool
}

func TestProxySuite(t *testing.T) {
	suite.Run(t, new(ProxySuite))
}

func (s *ProxySuite) SetupSuite() {
	s.requireDocker()

	project := s.name("kevin-e2e-proxy")
	s.dir = s.project(project, webCUE)

	p := s.startKevin(s.dir, "-C", s.dir, "run")
	s.waitFor(p, stepLine("probe_route", "ready"), defaultTimeout)
	out := p.buf.String()

	m := addrRE.FindAllStringSubmatch(out, -1)
	s.Require().NotEmpty(m, "must print the console/proxy addresses, output:\n%s", out)
	for _, row := range m {
		if row[1] == "proxy" {
			s.proxyAddr = row[2]
		}
	}
	s.Require().NotEmpty(s.proxyAddr, "must find the proxy address, output:\n%s", out)

	pem, err := os.ReadFile(filepath.Join(s.dir, ".kevin", "root.crt"))
	s.Require().NoError(err)
	s.rootCAs = x509.NewCertPool()
	s.Require().True(s.rootCAs.AppendCertsFromPEM(pem), "root.crt must parse as PEM")

	s.T().Cleanup(func() {
		require := s.Require()
		require.NoError(p.interrupt())
		s.waitExit(p, defaultTimeout)
	})
}

// proxyClient returns an http.Client that routes through the suite's proxy
// and trusts the project's own CA - the Go equivalent of curl --proxy
// --cacert.
func (s *ProxySuite) proxyClient() *http.Client {
	return proxyHTTPClient(s.proxyAddr, s.rootCAs)
}

// TestTLSTerminationThroughTheProjectCA covers the curl --proxy --cacert
// case: the proxy MITMs the TLS connection with a certificate signed by the
// project's own CA, and forwards to the nginx container.
func (s *ProxySuite) TestTLSTerminationThroughTheProjectCA() {
	resp := httpGet(s.T(), s.proxyClient(), "https://web.kevin.home/")
	defer resp.Body.Close() //nolint:errcheck // read-only response body

	body, err := io.ReadAll(resp.Body)
	s.Require().NoError(err)
	s.Equal(http.StatusOK, resp.StatusCode)
	s.Contains(string(body), "Welcome to nginx", "must reach the real nginx container")
}

// TestPACFileRoutesChrome points a real Chrome at the PAC URL. The
// environment's hostname must load through the proxy, and an unrelated
// hostname must go direct, which the local server seeing the request
// proves: through the proxy it would have been egress-denied. It runs its
// own project, whose user-state directory is its own, so kevin generates a root the
// machine has never trusted and Chrome can only accept it through the
// public-key hash passed on its command line.
func (s *ProxySuite) TestPACFileRoutesChrome() {
	s.newChromeTab() // skips before the bring-up below when there is no Chrome
	var directHits atomic.Int64
	direct := testServer(s.T(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directHits.Add(1)
		_, _ = io.WriteString(w, "reached directly")
	}))
	direct.Start()
	defer direct.Close()
	_, port, err := net.SplitHostPort(strings.TrimPrefix(direct.URL, "http://"))
	s.Require().NoError(err)

	dir := s.project(s.name("kevin-e2e-proxy-pac"), webCUE)
	p := s.startKevin(dir, "-C", dir, "run")
	s.waitFor(p, stepLine("web_route", "ready"), defaultTimeout)
	var proxyAddr string
	for _, row := range addrRE.FindAllStringSubmatch(p.buf.String(), -1) {
		if row[1] == "proxy" {
			proxyAddr = row[2]
		}
	}
	s.Require().NotEmpty(proxyAddr)
	pemData, err := os.ReadFile(filepath.Join(dir, ".kevin", "root.crt"))
	s.Require().NoError(err)

	open := func(hash string) context.Context {
		return s.newChromeTab(
			chromedp.Flag("proxy-pac-url", "http://"+proxyAddr+"/proxy.pac"),
			chromedp.Flag("ignore-certificate-errors-spki-list", hash),
			chromedp.Flag("host-resolver-rules", "MAP direct.example.test 127.0.0.1"),
		)
	}

	untrusted := open(base64.StdEncoding.EncodeToString(make([]byte, sha256.Size)))
	err = chromedp.Do(untrusted, chromedp.Navigate("https://web.kevin.home/"))
	s.Require().ErrorContains(err, "ERR_CERT_", "without the right key hash Chrome must reject the kevin certificate")

	tab := open(spkiHash(s.T(), pemData))
	s.Require().NoError(chromedp.Do(tab, chromedp.Navigate("https://web.kevin.home/")))
	page, err := chromedp.Run(tab, chromedp.Text(chromedp.CSS("body")))
	s.Require().NoError(err)
	s.Contains(page, "Welcome to nginx", "the environment hostname must load through the proxy")

	s.Require().NoError(chromedp.Do(tab, chromedp.Navigate("http://direct.example.test:"+port+"/")))
	page, err = chromedp.Run(tab, chromedp.Text(chromedp.CSS("body")))
	s.Require().NoError(err)
	s.Contains(page, "reached directly")
	s.Positive(directHits.Load(), "an unrelated host must bypass the proxy")
}

// TestNoProxyStepReachesUpstream checks the proxy-free container's result
// through its route. The container serves the marker only after reaching web.
func (s *ProxySuite) TestNoProxyStepReachesUpstream() {
	client := s.proxyClient()
	client.Timeout = time.Second
	s.Require().Eventually(func() bool {
		req, err := http.NewRequestWithContext(s.T().Context(), http.MethodGet, "http://probe.kevin.home/", nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close() //nolint:errcheck // read-only response body
		body, err := io.ReadAll(resp.Body)
		return err == nil && resp.StatusCode == http.StatusOK && string(body) == "reached\n"
	}, defaultTimeout, 200*time.Millisecond, "proxy-free container must reach web")
}

// TestEgressDefaultDenyReturns403 covers default-deny egress: an unlisted host is
// denied with a 403 naming the host and the CUE fix, and cache-busting
// headers.
func (s *ProxySuite) TestEgressDefaultDenyReturns403() {
	client := s.proxyClient()
	req, err := http.NewRequest(http.MethodGet, "https://denied.example.test/", nil) //nolint:noctx // one-shot test request
	s.Require().NoError(err)
	req.Header.Set("Accept", "text/plain")

	resp, err := client.Do(req)
	s.Require().NoError(err)
	defer resp.Body.Close() //nolint:errcheck // read-only response body

	body, err := io.ReadAll(resp.Body)
	s.Require().NoError(err)
	s.Equal(http.StatusForbidden, resp.StatusCode)
	s.Contains(string(body), "denied.example.test")
	s.Contains(string(body), `proxy: egress: allow: ["denied.example.test"]`)
	s.Contains(resp.Header.Get("Cache-Control"), "no-store")
}

// TestEgressAllowListedHostSucceeds covers proxy: egress: allow: - its own
// project, since it needs a config the shared instance doesn't carry. The
// listed host reaches the origin and an unlisted one is denied.
func (s *ProxySuite) TestEgressAllowListedHostSucceeds() {
	s.testEgressPolicy(`proxy: egress: allow: ["example.com"]`+"\n", s.name("kevin-e2e-proxy-allow"),
		[]string{"example.com"}, []string{"other.example.org"})
}

// TestEgressDenyFalseAllowsEverything covers proxy: egress: deny: false -
// every external host reachable through the proxy with no 403 at all, the
// host the allow-list case denies included.
func (s *ProxySuite) TestEgressDenyFalseAllowsEverything() {
	s.testEgressPolicy(`proxy: egress: deny: false`+"\n", s.name("kevin-e2e-proxy-nodeny"),
		[]string{"example.com", "other.example.org"}, nil)
}

// testEgressPolicy runs a proxy-only project with egressCUE and requests
// every host in reached and denied through it. The origin behind the local
// tunnel must see exactly the reached hosts, and the proxy must answer 403
// for each denied host.
func (s *ProxySuite) testEgressPolicy(egressCUE, project string, reached, denied []string) {
	origin := s.tlsOriginViaTunnel("example.com", "other.example.org")
	dir := s.T().TempDir()
	src := fmt.Sprintf(`project: %s

`, strconv.Quote(project)) + egressCUE
	s.writeCUE(dir, proxyBlock(s.T())+src)

	upstream := "http://" + origin.addr
	p := s.startKevinWithEnv(dir, []string{
		"SSL_CERT_FILE=" + origin.caPath,
		"HTTPS_PROXY=" + upstream, "https_proxy=" + upstream,
		"HTTP_PROXY=" + upstream, "http_proxy=" + upstream,
		// kevin's own docker CLI calls must not go through the tunnel.
		"NO_PROXY=" + dockerHost(s.T().Context()), "no_proxy=" + dockerHost(s.T().Context()),
	}, "-C", dir, "run")
	// no step reaches ready in this project - it's proxy-only - so wait for
	// the address lines instead.
	s.waitFor(p, "proxy    http://", defaultTimeout)
	var proxyAddr string
	for _, row := range addrRE.FindAllStringSubmatch(p.buf.String(), -1) {
		if row[1] == "proxy" {
			proxyAddr = row[2]
		}
	}
	s.Require().NotEmpty(proxyAddr)

	pemData, err := os.ReadFile(filepath.Join(dir, ".kevin", "root.crt"))
	s.Require().NoError(err)
	rootCAs := x509.NewCertPool()
	s.Require().True(rootCAs.AppendCertsFromPEM(pemData), "root.crt must parse as PEM")
	client := proxyHTTPClient(proxyAddr, rootCAs)

	for _, host := range reached {
		resp := httpGet(s.T(), client, "https://"+host+"/")
		body := readAll(s.T(), resp.Body)
		_ = resp.Body.Close()
		s.Equal(http.StatusOK, resp.StatusCode, "%s must reach the origin, kevin output:\n%s", host, p.buf.String())
		s.Equal("local TLS origin", body)
	}
	for _, host := range denied {
		resp := httpGet(s.T(), client, "https://"+host+"/")
		_ = resp.Body.Close()
		s.Equal(http.StatusForbidden, resp.StatusCode, "%s must be denied", host)
	}
	want := make([]string, 0, len(reached))
	for _, host := range reached {
		want = append(want, host+":443")
	}
	s.Equal(want, origin.asked(), "the tunnel must see a CONNECT for each reached host and for no denied one")

	s.Require().NoError(p.interrupt())
	s.waitExit(p, defaultTimeout)
}

// dockerHost returns the host of the docker daemon when it is reached over
// tcp, and "" otherwise, for NO_PROXY.
func dockerHost(ctx context.Context) string {
	endpoint := os.Getenv("DOCKER_HOST")
	if endpoint == "" {
		out, err := exec.CommandContext(ctx, "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
		if err != nil {
			return ""
		}
		endpoint = strings.TrimSpace(string(out))
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "tcp" {
		return ""
	}
	return u.Hostname()
}

// tunnelOrigin is a local TLS origin reached through an HTTPS_PROXY-style
// CONNECT tunnel.
type tunnelOrigin struct {
	addr   string          // the tunnel's host:port, for HTTPS_PROXY
	caPath string          // PEM file trusting the origin, for SSL_CERT_FILE
	asked  func() []string // the CONNECT targets the tunnel has seen
}

// tlsOriginViaTunnel starts a TLS origin whose certificate covers hosts and a
// CONNECT tunnel that sends every request to it. kevin dials an unrouted host
// on port 443 through HTTPS_PROXY, so the tunnel stands in for those hosts
// without any of them resolving.
func (s *ProxySuite) tlsOriginViaTunnel(hosts ...string) tunnelOrigin {
	cert, certPEM := selfSignedCert(s.T(), hosts...)
	origin := testServer(s.T(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "local TLS origin")
	}))
	origin.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	origin.StartTLS()
	s.T().Cleanup(origin.Close)
	caPath := filepath.Join(s.T().TempDir(), "origin.pem")
	s.Require().NoError(os.WriteFile(caPath, certPEM, 0o600))

	var mu sync.Mutex
	var asked []string
	tunnel := testServer(s.T(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		asked = append(asked, r.Host)
		mu.Unlock()
		var d net.Dialer
		upstream, err := d.DialContext(r.Context(), "tcp", origin.Listener.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			_ = upstream.Close()
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		client, buffered, err := hijacker.Hijack()
		if err != nil {
			_ = upstream.Close()
			return
		}
		defer client.Close() //nolint:errcheck // the tunnel ends with the connection
		_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = io.Copy(upstream, buffered)
			_ = upstream.Close()
		}()
		_, _ = io.Copy(client, upstream)
		_ = client.Close()
		<-done
	}))
	tunnel.Start()
	s.T().Cleanup(tunnel.Close)
	return tunnelOrigin{
		addr:   strings.TrimPrefix(tunnel.URL, "http://"),
		caPath: caPath,
		asked: func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(asked)
		},
	}
}

// selfSignedCert returns a server certificate for hosts, signed by itself,
// and its PEM. A client that trusts the PEM as a root accepts the server.
func selfSignedCert(t *testing.T, hosts ...string) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: hosts[0]},
		DNSNames:              hosts,
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
