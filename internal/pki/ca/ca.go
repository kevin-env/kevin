// Package ca creates the certificate authorities of kevin.
//
//	m := ca.NewManager(cwd, "", "demo", ca.Options{})
//	root, err := m.LoadOrGenerateRoot()
//	project, err := m.LoadOrGenerateIntermediate()
//	signer, err := project.TLSCertificate()
package ca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kevin-env/kevin/internal/statedir"
)

// Manager loads or generates the root and per-project certificate
// authorities of kevin. The zero value is not usable. Call [NewManager].
type Manager struct {
	rootLifetime         time.Duration
	intermediateLifetime time.Duration
	rootDir              string
	projectName          string
	projectDir           string

	root *CA
}

// Options configures a Manager. A zero Options uses the default lifetimes.
type Options struct {
	RootLifetime         time.Duration
	IntermediateLifetime time.Duration
}

// NewManager creates a Manager for a project rooted at cwd. name isolates
// the manager's state directory for one named environment in cwd ("" for
// the unnamed environment, see [github.com/kevin-env/kevin/internal/config.Load]);
// project names the CA cert's CommonName.
func NewManager(cwd, name, project string, opt Options) *Manager {
	if opt.RootLifetime == 0 {
		opt.RootLifetime = rootLifetime
	}
	if opt.IntermediateLifetime == 0 {
		opt.IntermediateLifetime = intermediateLifetime
	}
	paths := statedir.For(cwd, name)
	return &Manager{
		rootLifetime:         opt.RootLifetime,
		intermediateLifetime: opt.IntermediateLifetime,
		rootDir:              paths.User,
		projectDir:           paths.Project,
		projectName:          project,
	}
}

// lockFile serializes the generation of an authority in a directory.
const lockFile = "ca.lock"

// RootKeyFile holds the Root private key.
const RootKeyFile = "root.key"

// RootCommonName is the common name of the Root Certificate Authority.
const RootCommonName = "Kevin Local Root CA"

// IntermediateCommonName is the common name of the Intermediate Certificate Authority.
const IntermediateCommonName = "Kevin Local Intermediate CA"

// Lifetimes of the two levels.
const (
	rootLifetime         = 10 * 365 * 24 * time.Hour
	intermediateLifetime = 2 * 365 * 24 * time.Hour

	// backdate covers a clock that runs a little behind on another machine or
	// inside a container.
	backdate = time.Hour
)

// LeafLifetime is how long a leaf that [CA.NewLeaf] mints is valid.
const LeafLifetime = 7 * 24 * time.Hour

// CA is a certificate authority. A CA is safe for concurrent use.
type CA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
	keyPEM  []byte

	// rootPEM is the certificate that a client must trust. For a root it is
	// the same as certPEM.
	rootPEM []byte
}

// LoadOrGenerateRoot loads or generates the Root CA. It waits for another
// process that is generating the root, and then loads that root. A root
// whose key does not match its certificate is an error that wraps
// [ErrInvalid]: the files stay, because a user may have trusted that root.
func (m *Manager) LoadOrGenerateRoot() (*CA, error) {
	ca, err := m.loadOrGenerateRoot(m.rootDir)
	if err != nil {
		return nil, err
	}
	m.root = ca
	return ca, nil
}

func (m *Manager) loadOrGenerateRoot(dir string) (*CA, error) {
	root, err := loadRoot(dir)
	if !errors.Is(err, ErrNotFound) && !errors.Is(err, errKeyMismatch) {
		return root, err
	}

	// Another process may be generating the root right now, and a reader can
	// catch its key before its certificate. Whoever holds the lock generates,
	// and every other process loads that root.
	unlock, err := lock(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	root, err = loadRoot(dir)
	if !errors.Is(err, ErrNotFound) {
		return root, err
	}
	return m.generateRoot()
}

func loadRoot(dir string) (*CA, error) {
	root, err := loadPair(dir, statedir.RootCertFile, RootKeyFile)
	if err != nil {
		return nil, err
	}
	root.rootPEM = root.certPEM
	return root, nil
}

// LoadOrGenerateIntermediate loads or generates a project's Certificate Authority.
// If the project CA is found, matches its key, and is signed by the root CA,
// it is returned. If it is missing, has the wrong key, or was signed by
// another root, a new CA is generated and signed by the root CA. Files that
// are not a certificate and key are an error that wraps [ErrInvalid].
func (m *Manager) LoadOrGenerateIntermediate() (*CA, error) {
	if m.root == nil {
		_, err := m.LoadOrGenerateRoot()
		if err != nil {
			return nil, err
		}
	}
	return m.loadOrGenerateIntermediate()
}

func (m *Manager) loadOrGenerateIntermediate() (*CA, error) {
	authority, err := m.loadIntermediate()
	if !replaceable(err) {
		return authority, err
	}

	unlock, err := lock(m.projectDir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	authority, err = m.loadIntermediate()
	if !replaceable(err) {
		return authority, err
	}
	return m.generateIntermediate()
}

// replaceable reports whether err says that an intermediate is absent or
// unusable in a way that a new one fixes.
func replaceable(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, errKeyMismatch) || errors.Is(err, errStale)
}

// loadIntermediate loads the authority of the project. The error is
// [ErrNotFound], or wraps errKeyMismatch or errStale, when the authority
// needs replacing.
func (m *Manager) loadIntermediate() (*CA, error) {
	authority, err := loadPair(m.projectDir, statedir.CACertFile, statedir.CAKeyFile)
	if err != nil {
		return nil, err
	}
	authority.rootPEM = m.root.certPEM
	// A root that changed leaves an intermediate that no client can verify.
	if authority.cert.CheckSignatureFrom(m.root.cert) != nil {
		return nil, fmt.Errorf("ca: %s is not signed by the root: %w", statedir.CACertFile, errStale)
	}
	return authority, nil
}

func (m *Manager) generateRoot() (*CA, error) {
	template := baseTemplate(RootCommonName, m.rootLifetime)
	// One level below the root, which is the authority of a project.
	template.MaxPathLen = 1

	authority, err := create(template, nil)
	if err != nil {
		return nil, err
	}
	authority.rootPEM = authority.certPEM

	if err = write(m.rootDir, []file{
		{RootKeyFile, authority.keyPEM},
		{statedir.RootCertFile, authority.certPEM},
	}); err != nil {
		return nil, err
	}
	return authority, nil
}

func (m *Manager) generateIntermediate() (*CA, error) {
	template := baseTemplate(fmt.Sprintf("%s - Project %s", IntermediateCommonName, m.projectName), m.intermediateLifetime)
	// This authority signs leaves only.
	template.MaxPathLen = 0
	template.MaxPathLenZero = true

	authority, err := create(template, m.root)
	if err != nil {
		return nil, err
	}
	authority.rootPEM = m.root.certPEM

	// The certificate file carries the chain so that the proxy serves the
	// intermediate along with each leaf.
	chain := append(append([]byte{}, authority.certPEM...), m.root.certPEM...)
	authority.certPEM = chain

	if err = write(m.projectDir, []file{
		{statedir.RootCertFile, m.root.certPEM},
		{statedir.CAKeyFile, authority.keyPEM},
		{statedir.CACertFile, chain},
	}); err != nil {
		return nil, err
	}
	return authority, nil
}

// baseTemplate builds the common parts of an authority certificate.
func baseTemplate(commonName string, lifetime time.Duration) *x509.Certificate {
	now := time.Now()
	return &x509.Certificate{
		// SerialNumber: nil, // This will be automatically set by x509.CreateCertificate
		Subject: pkix.Name{
			CommonName:   commonName,
			Organization: []string{"Kevin"},
		},
		NotBefore:             now.Add(-backdate),
		NotAfter:              now.Add(lifetime),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
}

// create signs a template. A nil parent produces a self-signed certificate.
func create(template *x509.Certificate, parent *CA) (*CA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("ca: generate key: %w", err)
	}

	issuer, signer := template, any(key)
	if parent != nil {
		issuer, signer = parent.cert, parent.key
	}

	der, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, signer)
	if err != nil {
		return nil, fmt.Errorf("ca: create certificate: %w", err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("ca: parse certificate: %w", err)
	}

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("ca: marshal key: %w", err)
	}

	return &CA{
		cert:    cert,
		key:     key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}, nil
}

// write puts the files of an authority into dir, in the order given. Each
// file appears whole or not at all, so a reader never sees a half-written
// one. A new authority writes its certificate last: a reader that sees only
// the key reports the authority as not found.
func write(dir string, files []file) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("ca: create %s: %w", dir, err)
	}
	for _, f := range files {
		if err := writeFile(dir, f); err != nil {
			return fmt.Errorf("ca: write %s: %w", f.name, err)
		}
	}
	return nil
}

type file struct {
	name string
	data []byte
}

// writeFile writes through a temporary file in the same directory, which a
// rename then puts in place.
func writeFile(dir string, f file) error {
	mode := os.FileMode(0o644)
	if filepath.Ext(f.name) == ".key" {
		mode = 0o600
	}
	tmp, err := os.CreateTemp(dir, "."+f.name+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	if err = fillAndClose(tmp, f.data, mode); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err = os.Rename(tmp.Name(), filepath.Join(dir, f.name)); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}

func fillAndClose(tmp *os.File, data []byte, mode os.FileMode) error {
	err := tmp.Chmod(mode)
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write temporary file: %w", err)
	}
	return nil
}

// lock serializes the generation of an authority in dir across processes.
// Generation takes a few milliseconds and a second process needs its result,
// so waiting is the point (ADR-0004 allows blocking when the caller needs to
// wait). The lock file is never removed: unlinking it while another process
// waits would let a third lock a fresh file and skip the wait.
func lock(dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("ca: create %s: %w", dir, err)
	}
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // a file of this tool
	if err != nil {
		return nil, fmt.Errorf("ca: open %s: %w", lockFile, err)
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("ca: lock %s: %w", lockFile, err)
	}
	return func() { _ = f.Close() }, nil
}

// loadPair reads a certificate and a key from dir.
func loadPair(dir, certFile, keyFile string) (*CA, error) {
	certPEM, err := readFile(dir, certFile)
	if err != nil {
		return nil, err
	}
	keyPEM, err := readFile(dir, keyFile)
	if err != nil {
		return nil, err
	}

	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil, fmt.Errorf("ca: %s holds no PEM block: %w", certFile, ErrInvalid)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("ca: parse %s: %w: %w", certFile, ErrInvalid, err)
	}
	if !cert.IsCA {
		return nil, fmt.Errorf("ca: %s is not an authority: %w", certFile, ErrInvalid)
	}

	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, fmt.Errorf("ca: %s holds no PEM block: %w", keyFile, ErrInvalid)
	}
	key, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("ca: parse %s: %w: %w", keyFile, ErrInvalid, err)
	}

	if !key.PublicKey.Equal(cert.PublicKey) {
		return nil, fmt.Errorf("ca: %s does not belong to %s: %w: %w",
			filepath.Join(dir, keyFile), filepath.Join(dir, certFile), ErrInvalid, errKeyMismatch)
	}

	return &CA{cert: cert, key: key, certPEM: certPEM, keyPEM: keyPEM}, nil
}

func readFile(dir, name string) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // an authority of this tool
	if os.IsNotExist(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("ca: read %s: %w", name, err)
	}
	return data, nil
}

// PEM returns the certificate of this authority. For a project it is the
// chain: the authority of the project, then the root.
func (c *CA) PEM() string { return string(c.certPEM) }

// RootPEM returns the certificate that a client must trust.
func (c *CA) RootPEM() string { return string(c.rootPEM) }

// Certificate returns the parsed certificate of this authority.
func (c *CA) Certificate() *x509.Certificate { return c.cert }

// Pool returns a certificate pool that trusts the root alone.
func (c *CA) Pool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(c.rootPEM)
	return pool
}

// TLSCertificate returns this authority as a signing certificate.
func (c *CA) TLSCertificate() (tls.Certificate, error) {
	cert, err := tls.X509KeyPair(c.certPEM, c.keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("ca: build the signing certificate: %w", err)
	}
	return cert, nil
}

// NewLeaf mints a short-lived leaf certificate for commonName - a hostname
// or an IP address, either becomes the matching SAN type - signed by this
// authority, chained after it (and, for an intermediate, the root in turn).
// eku sets the leaf's extended key usage: ServerAuth for a certificate this
// authority's owner presents to a caller, ClientAuth for one it presents as
// its own identity to another party.
func (c *CA) NewLeaf(commonName string, eku []x509.ExtKeyUsage, lifetime time.Duration) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("ca: generate leaf key for %q: %w", commonName, err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("ca: leaf serial for %q: %w", commonName, err)
	}

	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    now.Add(-backdate),
		NotAfter:     now.Add(lifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  eku,
	}
	if ip := net.ParseIP(commonName); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{commonName}
	}

	der, err := x509.CreateCertificate(rand.Reader, template, c.cert, &key.PublicKey, c.key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("ca: sign leaf for %q: %w", commonName, err)
	}

	signer, err := c.TLSCertificate()
	if err != nil {
		return tls.Certificate{}, err
	}
	chain := make([][]byte, 0, 1+len(signer.Certificate))
	chain = append(chain, der)
	chain = append(chain, signer.Certificate...)
	return tls.Certificate{Certificate: chain, PrivateKey: key}, nil
}
