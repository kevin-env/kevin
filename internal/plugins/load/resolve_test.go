package load

import (
	"archive/tar"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cuelabs.dev/go/oci/ociregistry/ocimem"
	"cuelabs.dev/go/oci/ociregistry/ociserver"
	"github.com/jedisct1/go-minisign"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/command"
	"github.com/kevin-env/kevin/internal/command/cosign"
	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/plugins/pkg"
	"github.com/kevin-env/kevin/internal/plugins/signing"
	"github.com/kevin-env/kevin/internal/plugins/source/httpsrc"
	"github.com/kevin-env/kevin/internal/plugins/source/ocisrc"
	"github.com/kevin-env/kevin/internal/statedir"
)

// writePackage builds a fixture plugin package tar at dir/pkg.tar, with a
// manifest built from edit, and returns its path.
func writePackage(t *testing.T, dir string, edit func(*pkg.Manifest)) string {
	t.Helper()
	m := pkg.Manifest{
		ManifestVersion: pkg.CurrentManifestVersion,
		Name:            "acme",
		Version:         "1.0.0",
		Entrypoint:      "acme-plugin",
		Args:            []string{"--from-manifest"},
	}
	if edit != nil {
		edit(&m)
	}
	data, err := json.Marshal(m)
	require.NoError(t, err)

	path := filepath.Join(dir, "pkg.tar")
	f, err := os.Create(path)
	require.NoError(t, err)

	tw := tar.NewWriter(f)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: pkg.ManifestFile, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data)),
	}))
	_, err = tw.Write(data)
	require.NoError(t, err)

	body := []byte("#!/bin/sh\n")
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "acme-plugin", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body)),
	}))
	_, err = tw.Write(body)
	require.NoError(t, err)

	require.NoError(t, tw.Close())
	require.NoError(t, f.Close())
	return path
}

// signingKey is a freshly generated, unencrypted minisign key pair, for
// exercising the signing verification path in resolveSpec.
type signingKey struct {
	sk minisign.PrivateKey
}

func newSigningKey(t *testing.T) signingKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	var keyID [8]byte
	_, err = rand.Read(keyID[:])
	require.NoError(t, err)

	sk := minisign.PrivateKey{SignatureAlgorithm: [2]byte{'E', 'd'}, KeyId: keyID}
	copy(sk.SecretKey[:], priv)
	return signingKey{sk: sk}
}

// trust adds k's public key to the trust store (HOME must already point at
// a temp dir).
func (k signingKey) trust(t *testing.T) {
	t.Helper()
	pub := k.sk.PublicKey()
	raw := make([]byte, 0, 42)
	raw = append(raw, pub.SignatureAlgorithm[:]...)
	raw = append(raw, pub.KeyId[:]...)
	raw = append(raw, pub.PublicKey[:]...)
	text := "untrusted comment: test key\n" + base64.StdEncoding.EncodeToString(raw) + "\n"

	dir := t.TempDir()
	path := filepath.Join(dir, "signer.pub")
	require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	_, err := signing.Add(path)
	require.NoError(t, err)
}

// signFile signs path's content and writes the detached signature to
// path+".minisig".
func (k signingKey) signFile(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	sig, err := k.sk.Sign(data, minisign.SignOptions{Hashed: true})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path+".minisig", sig.Encode(), 0o600))
}

// otherPlatform is a known platform that is not the host's.
func otherPlatform() pkg.Platform {
	if pkg.HostPlatform() == (pkg.Platform{OS: "linux", Arch: "amd64"}) {
		return pkg.Platform{OS: "darwin", Arch: "arm64"}
	}
	return pkg.Platform{OS: "linux", Arch: "amd64"}
}

// stubExecutablePath replaces executablePath for the duration of the test,
// and restores it on cleanup.
func stubExecutablePath(t *testing.T, path string, err error) {
	t.Helper()
	original := executablePath
	t.Cleanup(func() { executablePath = original })
	executablePath = func() (string, error) { return path, err }
}

func TestFetch(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		envName string
		want    []string
		wantErr error
		extract bool
	}{
		{name: "missing environment", wantErr: config.ErrNotFound},
		{name: "invalid environment", src: `project: 42`, wantErr: config.ErrInvalid},
		{name: "reserved provider", src: `plugins: docker: cmd: "unused"`, wantErr: config.ErrReservedNamespace},
		{name: "bad step reference", src: `env: a: uses: "Not Valid"`, wantErr: config.ErrBadStepRef},
		{name: "builtin only", src: `env: a: uses: "builtin:exec"`, want: []string{}},
		{
			name: "distinct sorted providers across scopes and groups",
			src: `plugins: {
				zebra: cmd: "not-an-executable"
				acme: cmd: "not-an-executable"
				unused: file: "missing.tar"
			}
			setup: a: uses: "zebra:one"
			env: {
				a: uses: "zebra:two"
				g: steps: member: uses: "acme:one"
				b: uses: "builtin:exec"
			}`,
			want: []string{"acme", "zebra"},
		},
		{
			name: "extracts a file package",
			src: `plugins: acme: file: "pkg.tar"
			setup: a: uses: "acme:one"`,
			want: []string{"acme"}, extract: true,
		},
		{
			name: "returns resolved providers before a later failure",
			src: `plugins: {
				acme: cmd: "not-an-executable"
				zebra: file: "missing.tar"
			}
			env: {a: uses: "acme:one", z: uses: "zebra:one"}`,
			want: []string{"acme"}, wantErr: os.ErrNotExist,
		},
		{
			name: "selects a named environment",
			src: `plugins: acme: cmd: "not-an-executable"
			env: a: uses: "acme:one"`,
			envName: "staging", want: []string{"acme"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.src != "" {
				name := "kevin.cue"
				if tt.envName != "" {
					name = tt.envName + ".kevin.cue"
					require.NoError(t, os.WriteFile(filepath.Join(dir, "kevin.cue"), []byte(`project: 42`), 0o600))
				}
				src := "project: \"demo\"\nproxy: {listen: \"127.0.0.1:18080\", gateway_port: 18081, egress: deny: true}\nconsole: listen: \"127.0.0.1:18082\"\n" + tt.src
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600))
			}
			if tt.extract {
				writePackage(t, dir, nil)
			}

			got, err := Fetch(t.Context(), Options{Dir: dir, Name: tt.envName})
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.want, got)
			if tt.extract {
				entrypoint := filepath.Join(dir, statedir.WorkspaceDir, pluginPkgDir, "acme", "acme-plugin")
				data, err := os.ReadFile(entrypoint)
				require.NoError(t, err)
				assert.Equal(t, "#!/bin/sh\n", string(data))
			}
		})
	}
}

func TestResolveSpec(t *testing.T) {
	tests := []struct {
		name            string
		setup           func(t *testing.T) (plugin, dir string, specs map[string]config.PluginSpec)
		wantErr         error
		wantAnyErr      bool
		wantErrContains string
		check           func(t *testing.T, dir string, spec launcher.Spec)
	}{
		{
			name: "builds a builtin command",
			setup: func(t *testing.T) (string, string, map[string]config.PluginSpec) {
				t.Helper()
				stubExecutablePath(t, "/path/to/kevin", nil)
				return "builtin", "/project", nil
			},
			check: func(t *testing.T, _ string, spec launcher.Spec) {
				t.Helper()
				assert.Equal(t, "/path/to/kevin", spec.Cmd)
				assert.Equal(t, []string{"plugin", "run", "builtin"}, spec.Args)
				assert.Equal(t, "/project", spec.Dir)
			},
		},
		{
			name: "reports a failure to locate the binary",
			setup: func(t *testing.T) (string, string, map[string]config.PluginSpec) {
				t.Helper()
				stubExecutablePath(t, "", os.ErrNotExist)
				return "builtin", "/project", nil
			},
			wantAnyErr: true,
		},
		{
			name: "uses the declared plugin",
			setup: func(*testing.T) (string, string, map[string]config.PluginSpec) {
				return "acme", "/project", map[string]config.PluginSpec{
					"acme": {Cmd: "./widget", Args: []string{"--verbose"}, Env: map[string]string{"K": "V"}},
				}
			},
			check: func(t *testing.T, _ string, spec launcher.Spec) {
				t.Helper()
				assert.Equal(t, "./widget", spec.Cmd)
				assert.Equal(t, []string{"--verbose"}, spec.Args)
				assert.Equal(t, map[string]string{"K": "V"}, spec.Env)
				assert.Equal(t, "/project", spec.Dir)
			},
		},
		{
			name: "reports an unknown plugin",
			setup: func(*testing.T) (string, string, map[string]config.PluginSpec) {
				return "nope", "/project", map[string]config.PluginSpec{"acme": {Cmd: "./widget"}}
			},
			wantErr:         config.ErrUnknownPlugin,
			wantErrContains: "acme",
		},
		{
			name: "extracts a file-source plugin",
			setup: func(t *testing.T) (string, string, map[string]config.PluginSpec) {
				t.Helper()
				dir := t.TempDir()
				pkgPath := writePackage(t, dir, nil)
				return "acme", dir, map[string]config.PluginSpec{
					"acme": {File: pkgPath, Env: map[string]string{"K": "V"}},
				}
			},
			check: func(t *testing.T, dir string, spec launcher.Spec) {
				t.Helper()
				wantDir := filepath.Join(dir, statedir.WorkspaceDir, pluginPkgDir, "acme")
				assert.Equal(t, filepath.Join(wantDir, "acme-plugin"), spec.Cmd)
				assert.Equal(t, wantDir, spec.Dir)
				assert.Equal(t, map[string]string{"K": "V"}, spec.Env, "env must come from kevin.cue, never the manifest")
				assert.Equal(t, []string{"--from-manifest"}, spec.Args, "unconfigured args fall through from the manifest")
			},
		},
		{
			name: "overrides manifest args with configured args",
			setup: func(t *testing.T) (string, string, map[string]config.PluginSpec) {
				t.Helper()
				dir := t.TempDir()
				pkgPath := writePackage(t, dir, nil)
				return "acme", dir, map[string]config.PluginSpec{
					"acme": {File: pkgPath, Args: []string{"--from-kevin-cue"}},
				}
			},
			check: func(t *testing.T, _ string, spec launcher.Spec) {
				t.Helper()
				assert.Equal(t, []string{"--from-kevin-cue"}, spec.Args)
			},
		},
		{
			name: "reports a file-source name mismatch",
			setup: func(t *testing.T) (string, string, map[string]config.PluginSpec) {
				t.Helper()
				dir := t.TempDir()
				pkgPath := writePackage(t, dir, func(m *pkg.Manifest) { m.Name = "other" })
				return "acme", dir, map[string]config.PluginSpec{"acme": {File: pkgPath}}
			},
			wantErr: launcher.ErrNameMismatch,
		},
		{
			name: "launches a package built for this host",
			setup: func(t *testing.T) (string, string, map[string]config.PluginSpec) {
				t.Helper()
				dir := t.TempDir()
				pkgPath := writePackage(t, dir, func(m *pkg.Manifest) { m.Platform = pkg.HostPlatform() })
				return "acme", dir, map[string]config.PluginSpec{"acme": {File: pkgPath}}
			},
			check: func(t *testing.T, _ string, spec launcher.Spec) {
				t.Helper()
				assert.Equal(t, "acme-plugin", filepath.Base(spec.Cmd))
			},
		},
		{
			name: "refuses a package built for another platform",
			setup: func(t *testing.T) (string, string, map[string]config.PluginSpec) {
				t.Helper()
				dir := t.TempDir()
				pkgPath := writePackage(t, dir, func(m *pkg.Manifest) { m.Platform = otherPlatform() })
				return "acme", dir, map[string]config.PluginSpec{"acme": {File: pkgPath}}
			},
			wantErr:         ErrPlatformMismatch,
			wantErrContains: "plugins.acme: package is built for " + otherPlatform().String() + ", this host is " + pkg.HostPlatform().String(),
		},
		{
			name: "reports a missing file-source package",
			setup: func(t *testing.T) (string, string, map[string]config.PluginSpec) {
				t.Helper()
				return "acme", t.TempDir(), map[string]config.PluginSpec{"acme": {File: "./does-not-exist.tar"}}
			},
			wantAnyErr: true,
		},
		{
			name: "reports a bad OCI reference",
			setup: func(t *testing.T) (string, string, map[string]config.PluginSpec) {
				t.Helper()
				return "acme", t.TempDir(), map[string]config.PluginSpec{"acme": {OCI: "not a valid ref!!"}}
			},
			wantErr: ocisrc.ErrBadReference,
		},
		{
			name: "reports a bad HTTP URL",
			setup: func(t *testing.T) (string, string, map[string]config.PluginSpec) {
				t.Helper()
				return "acme", t.TempDir(), map[string]config.PluginSpec{"acme": {HTTP: "not a valid url!!"}}
			},
			wantErr: httpsrc.ErrBadURL,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin, dir, specs := tt.setup(t)
			spec, err := resolveSpec(t.Context(), plugin, dir, specs, command.Default)

			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
			case tt.wantAnyErr:
				require.Error(t, err)
			default:
				require.NoError(t, err)
			}
			if tt.wantErrContains != "" {
				assert.Contains(t, err.Error(), tt.wantErrContains)
			}
			if tt.check != nil {
				tt.check(t, dir, spec)
			}
		})
	}

	t.Run("signed via a local file", testResolveSpecSignedFile)
	t.Run("signed via HTTP", testResolveSpecSignedHTTP)
	t.Run("sigstore-signed via a local file", testResolveSpecSigstoreFile)
	t.Run("signed via an OCI image index", testResolveSpecSignedOCIIndex)
}

func testResolveSpecSignedFile(t *testing.T) {
	t.Run("launches when the package is signed by a trusted key", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		dir := t.TempDir()
		pkgPath := writePackage(t, dir, nil)

		k := newSigningKey(t)
		k.trust(t)
		k.signFile(t, pkgPath)

		specs := map[string]config.PluginSpec{"acme": {File: pkgPath, Signing: &config.SigningSpec{Scheme: config.SigningSchemeMinisign}}}
		spec, err := resolveSpec(t.Context(), "acme", dir, specs, command.Default)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, statedir.WorkspaceDir, pluginPkgDir, "acme", "acme-plugin"), spec.Cmd)
	})

	t.Run("fails closed with no signature file", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		dir := t.TempDir()
		pkgPath := writePackage(t, dir, nil)

		specs := map[string]config.PluginSpec{"acme": {File: pkgPath, Signing: &config.SigningSpec{Scheme: config.SigningSchemeMinisign}}}
		_, err := resolveSpec(t.Context(), "acme", dir, specs, command.Default)
		require.ErrorIs(t, err, signing.ErrSignatureMissing)
	})

	t.Run("fails closed with a malformed signature file", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		dir := t.TempDir()
		pkgPath := writePackage(t, dir, nil)
		require.NoError(t, os.WriteFile(pkgPath+".minisig", []byte("not a minisig file"), 0o600))

		specs := map[string]config.PluginSpec{"acme": {File: pkgPath, Signing: &config.SigningSpec{Scheme: config.SigningSchemeMinisign}}}
		_, err := resolveSpec(t.Context(), "acme", dir, specs, command.Default)
		require.ErrorIs(t, err, signing.ErrSignatureInvalid)
	})

	t.Run("fails closed when the signer is not in the trust store", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		dir := t.TempDir()
		pkgPath := writePackage(t, dir, nil)

		untrusted := newSigningKey(t)
		untrusted.signFile(t, pkgPath)

		specs := map[string]config.PluginSpec{"acme": {File: pkgPath, Signing: &config.SigningSpec{Scheme: config.SigningSchemeMinisign}}}
		_, err := resolveSpec(t.Context(), "acme", dir, specs, command.Default)
		require.ErrorIs(t, err, signing.ErrUnknownKeyID)
	})

	t.Run("fails closed when the package bytes do not match the signature", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		dir := t.TempDir()
		pkgPath := writePackage(t, dir, nil)

		k := newSigningKey(t)
		k.trust(t)
		k.signFile(t, pkgPath)

		// Rewrite the package after signing - same manifest/entrypoint, so
		// it still extracts fine, but the bytes no longer match the
		// signature.
		require.NoError(t, os.WriteFile(pkgPath, []byte("tampered"), 0o600))

		specs := map[string]config.PluginSpec{"acme": {File: pkgPath, Signing: &config.SigningSpec{Scheme: config.SigningSchemeMinisign}}}
		_, err := resolveSpec(t.Context(), "acme", dir, specs, command.Default)
		require.ErrorIs(t, err, signing.ErrSignatureInvalid)
	})

	t.Run("skips verification when signing is unset", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		dir := t.TempDir()
		pkgPath := writePackage(t, dir, nil)

		specs := map[string]config.PluginSpec{"acme": {File: pkgPath}}
		_, err := resolveSpec(t.Context(), "acme", dir, specs, command.Default)
		require.NoError(t, err)
	})
}

func testResolveSpecSigstoreFile(t *testing.T) {
	sigstoreSpec := func(pkgPath string) map[string]config.PluginSpec {
		return map[string]config.PluginSpec{"acme": {File: pkgPath, Signing: &config.SigningSpec{
			Scheme:   config.SigningSchemeSigstore,
			Identity: "ci@acme.example",
			Issuer:   "https://token.actions.githubusercontent.com",
		}}}
	}

	t.Run("fails closed with no bundle file", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		dir := t.TempDir()
		pkgPath := writePackage(t, dir, nil)

		_, err := resolveSpec(t.Context(), "acme", dir, sigstoreSpec(pkgPath), command.Default)
		require.ErrorIs(t, err, signing.ErrSignatureMissing)
	})

	t.Run("fails closed when the identity is not trusted", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		dir := t.TempDir()
		pkgPath := writePackage(t, dir, nil)
		require.NoError(t, os.WriteFile(pkgPath+".sigstore.json", []byte("{}"), 0o600))

		_, err := resolveSpec(t.Context(), "acme", dir, sigstoreSpec(pkgPath), command.Default)
		require.ErrorIs(t, err, signing.ErrIdentityUntrusted)
	})

	t.Run("fails closed when cosign is not installed", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("PATH", t.TempDir()) // an empty PATH: cosign cannot resolve
		dir := t.TempDir()
		pkgPath := writePackage(t, dir, nil)
		require.NoError(t, os.WriteFile(pkgPath+".sigstore.json", []byte("{}"), 0o600))
		require.NoError(t, signing.AddIdentity("ci@acme.example", "https://token.actions.githubusercontent.com"))

		_, err := resolveSpec(t.Context(), "acme", dir, sigstoreSpec(pkgPath), command.Default)
		require.ErrorIs(t, err, cosign.ErrCosignNotFound)
	})
}

func testResolveSpecSignedHTTP(t *testing.T) {
	t.Run("launches when the package is signed by a trusted key", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		srcDir := t.TempDir()
		pkgPath := writePackage(t, srcDir, nil)
		pkgData, err := os.ReadFile(pkgPath)
		require.NoError(t, err)

		k := newSigningKey(t)
		k.trust(t)
		k.signFile(t, pkgPath)
		sigData, err := os.ReadFile(pkgPath + ".minisig")
		require.NoError(t, err)

		mux := http.NewServeMux()
		mux.HandleFunc("/pkg.tar", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(pkgData) })
		mux.HandleFunc("/pkg.tar.minisig", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(sigData) })
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		specs := map[string]config.PluginSpec{"acme": {HTTP: srv.URL + "/pkg.tar", Signing: &config.SigningSpec{Scheme: config.SigningSchemeMinisign}}}
		spec, err := resolveSpec(t.Context(), "acme", t.TempDir(), specs, command.Default)
		require.NoError(t, err)
		assert.Equal(t, "acme-plugin", filepath.Base(spec.Cmd))
	})

	t.Run("fails closed with no signature published", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		srcDir := t.TempDir()
		pkgPath := writePackage(t, srcDir, nil)
		pkgData, err := os.ReadFile(pkgPath)
		require.NoError(t, err)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/pkg.tar" {
				_, _ = w.Write(pkgData)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(srv.Close)

		specs := map[string]config.PluginSpec{"acme": {HTTP: srv.URL + "/pkg.tar", Signing: &config.SigningSpec{Scheme: config.SigningSchemeMinisign}}}
		_, err = resolveSpec(t.Context(), "acme", t.TempDir(), specs, command.Default)
		require.ErrorIs(t, err, httpsrc.ErrFetch)
	})

	t.Run("fetches a sigstore bundle before verifying, when the identity is trusted", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("PATH", t.TempDir()) // an empty PATH: cosign cannot resolve
		srcDir := t.TempDir()
		pkgPath := writePackage(t, srcDir, nil)
		pkgData, err := os.ReadFile(pkgPath)
		require.NoError(t, err)

		mux := http.NewServeMux()
		mux.HandleFunc("/pkg.tar", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(pkgData) })
		mux.HandleFunc("/pkg.tar.sigstore.json", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) })
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		require.NoError(t, signing.AddIdentity("ci@acme.example", "https://token.actions.githubusercontent.com"))
		specs := map[string]config.PluginSpec{"acme": {HTTP: srv.URL + "/pkg.tar", Signing: &config.SigningSpec{
			Scheme:   config.SigningSchemeSigstore,
			Identity: "ci@acme.example",
			Issuer:   "https://token.actions.githubusercontent.com",
		}}}
		// The bundle fetches fine and the identity is trusted, so this
		// reaches cosign.VerifyBlob - proving verifySigstoreBlobBytes'
		// temp-file plumbing works, not just the identity gate.
		_, err = resolveSpec(t.Context(), "acme", t.TempDir(), specs, command.Default)
		require.ErrorIs(t, err, cosign.ErrCosignNotFound)
	})
}

func testResolveSpecSignedOCIIndex(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	srv := httptest.NewTLSServer(ociserver.New(ocimem.New(), nil))
	t.Cleanup(srv.Close)
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	require.NoError(t, os.WriteFile(caPath, caPEM, 0o600))
	t.Setenv("KEVIN_PLUGIN_CA_FILE", caPath)
	ref := strings.TrimPrefix(srv.URL, "https://") + "/acme/plugin:v1"

	k := newSigningKey(t)
	k.trust(t)
	hostTar := writePackage(t, t.TempDir(), func(m *pkg.Manifest) { m.Platform = pkg.HostPlatform() })
	otherTar := writePackage(t, t.TempDir(), func(m *pkg.Manifest) { m.Platform = otherPlatform() })
	k.signFile(t, hostTar)
	k.signFile(t, otherTar)
	_, err := ocisrc.PushPackage(t.Context(), ref+"-other", otherTar)
	require.NoError(t, err)
	_, err = ocisrc.PushPackage(t.Context(), ref+"-host", hostTar)
	require.NoError(t, err)
	_, err = ocisrc.CreateManifest(t.Context(), ref, []string{ref + "-other", ref + "-host"})
	require.NoError(t, err)

	dir := t.TempDir()
	specs := map[string]config.PluginSpec{"acme": {OCI: ref, Signing: &config.SigningSpec{Scheme: config.SigningSchemeMinisign}}}
	spec, err := resolveSpec(t.Context(), "acme", dir, specs, command.Default)
	require.NoError(t, err, "the host's package and its own signature must verify through the index")
	assert.Equal(t, filepath.Join(dir, statedir.WorkspaceDir, pluginPkgDir, "acme", "acme-plugin"), spec.Cmd)
}
