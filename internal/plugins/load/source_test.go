package load

import (
	"context"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"cuelabs.dev/go/oci/ociregistry/ocimem"
	"cuelabs.dev/go/oci/ociregistry/ociserver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/command"
	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/plugins/signing"
	"github.com/kevin-env/kevin/internal/plugins/source/cache"
	"github.com/kevin-env/kevin/internal/plugins/source/ocisrc"
)

func TestSourceFor(t *testing.T) {
	t.Run("file joins a relative path onto the project directory", func(t *testing.T) {
		src := sourceFor(config.PluginSpec{File: "pkg/acme.tar", Checksum: "sha256:abc"}, "/work")
		assert.Equal(t, fileSource{path: "/work/pkg/acme.tar", checksum: "sha256:abc"}, src)
	})

	t.Run("file keeps an absolute path", func(t *testing.T) {
		src := sourceFor(config.PluginSpec{File: "/opt/acme.tar"}, "/work")
		assert.Equal(t, fileSource{path: "/opt/acme.tar"}, src)
	})

	t.Run("oci and http", func(t *testing.T) {
		assert.Equal(t, ociSource{ref: "ghcr.io/acme/p:v1"}, sourceFor(config.PluginSpec{OCI: "ghcr.io/acme/p:v1"}, "/work"))
		assert.Equal(t,
			httpSource{url: "https://x.test/p.tar", checksum: "sha256:abc"},
			sourceFor(config.PluginSpec{HTTP: "https://x.test/p.tar", Checksum: "sha256:abc"}, "/work"))
	})

	t.Run("a cmd entry has no source", func(t *testing.T) {
		assert.Nil(t, sourceFor(config.PluginSpec{Cmd: "./plugin"}, "/work"))
	})
}

func TestFileSourceSignature(t *testing.T) {
	pkg := filepath.Join(t.TempDir(), "acme.tar")
	src := fileSource{path: pkg}
	entry, err := src.fetch(t.Context())
	require.NoError(t, err)

	t.Run("a missing signature file is ErrSignatureMissing", func(t *testing.T) {
		_, err := src.signature(t.Context(), entry, config.SigningSchemeMinisign)
		require.ErrorIs(t, err, signing.ErrSignatureMissing)
	})

	t.Run("reads the suffix the scheme names", func(t *testing.T) {
		require.NoError(t, os.WriteFile(pkg+".minisig", []byte("mini"), 0o600))
		require.NoError(t, os.WriteFile(pkg+".sigstore.json", []byte("bundle"), 0o600))

		got, err := src.signature(t.Context(), entry, config.SigningSchemeMinisign)
		require.NoError(t, err)
		assert.Equal(t, "mini", string(got))

		got, err = src.signature(t.Context(), entry, config.SigningSchemeSigstore)
		require.NoError(t, err)
		assert.Equal(t, "bundle", string(got))
	})
}

func TestOCISourceSignature(t *testing.T) {
	tests := []struct {
		name   string
		scheme config.SigningScheme
		suffix string
		data   string
		other  config.SigningScheme
	}{
		{name: "minisign", scheme: config.SigningSchemeMinisign, suffix: ".minisig", data: "minisign signature", other: config.SigningSchemeSigstore},
		{name: "sigstore", scheme: config.SigningSchemeSigstore, suffix: ".sigstore.json", data: `{"bundle":"sigstore"}`, other: config.SigningSchemeMinisign},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("DOCKER_CONFIG", t.TempDir())
			srv := httptest.NewTLSServer(ociserver.New(ocimem.New(), nil))
			t.Cleanup(srv.Close)
			caPath := filepath.Join(t.TempDir(), "ca.pem")
			caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
			require.NoError(t, os.WriteFile(caPath, caPEM, 0o600))
			t.Setenv("KEVIN_PLUGIN_CA_FILE", caPath)

			path := filepath.Join(t.TempDir(), "pkg.tar")
			require.NoError(t, os.WriteFile(path, []byte("package bytes"), 0o600))
			require.NoError(t, os.WriteFile(path+tt.suffix, []byte(tt.data), 0o600))
			ref := strings.TrimPrefix(srv.URL, "https://") + "/acme/plugin:v1"
			_, err := ocisrc.PushPackage(t.Context(), ref, path)
			require.NoError(t, err)
			src := ociSource{ref: ref}
			entry, err := src.fetch(t.Context())
			require.NoError(t, err)

			got, err := src.signature(t.Context(), entry, tt.scheme)
			require.NoError(t, err)
			assert.Equal(t, tt.data, string(got))

			_, err = src.signature(t.Context(), entry, tt.other)
			require.ErrorIs(t, err, ocisrc.ErrMediaType)

			_, err = src.signature(t.Context(), cache.Entry{Digest: "invalid"}, tt.scheme)
			require.ErrorIs(t, err, ocisrc.ErrBadReference)
		})
	}
}

// fakeSource returns canned signature bytes.
type fakeSource struct {
	sig []byte
	err error
}

func (fakeSource) fetch(context.Context) (cache.Entry, error) { return cache.Entry{}, nil }

func (s fakeSource) signature(context.Context, cache.Entry, config.SigningScheme) ([]byte, error) {
	return s.sig, s.err
}

// recordingRunner records the command it is asked to run instead of running it.
type recordingRunner struct {
	cmd *exec.Cmd
}

func (r *recordingRunner) Run(_ context.Context, cmd *exec.Cmd) error {
	r.cmd = cmd
	return nil
}

func TestVerifySource(t *testing.T) {
	t.Run("no signing block skips the check", func(t *testing.T) {
		require.NoError(t, verifySource(t.Context(), fakeSource{err: signing.ErrSignatureMissing}, cache.Entry{}, nil, command.Default))
	})

	t.Run("a signature lookup failure is returned", func(t *testing.T) {
		spec := &config.SigningSpec{Scheme: config.SigningSchemeMinisign}
		err := verifySource(t.Context(), fakeSource{err: signing.ErrSignatureMissing}, cache.Entry{}, spec, command.Default)
		require.ErrorIs(t, err, signing.ErrSignatureMissing)
	})

	t.Run("a malformed minisign signature is invalid", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("KEVIN_USER_STATE_DIR", "")
		spec := &config.SigningSpec{Scheme: config.SigningSchemeMinisign}
		err := verifySource(t.Context(), fakeSource{sig: []byte("garbage")}, cache.Entry{}, spec, command.Default)
		require.ErrorIs(t, err, signing.ErrSignatureInvalid)
	})

	t.Run("sigstore runs cosign with the signing identity through the runner", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("KEVIN_USER_STATE_DIR", "")
		require.NoError(t, signing.AddIdentity("ci@acme.example", "https://issuer.example"))

		runner := &recordingRunner{}

		spec := &config.SigningSpec{
			Scheme: config.SigningSchemeSigstore, Identity: "ci@acme.example", Issuer: "https://issuer.example",
		}
		err := verifySource(t.Context(), fakeSource{sig: []byte("{}")}, cache.Entry{Path: "/cache/pkg"}, spec, runner)
		require.NoError(t, err)
		require.NotNil(t, runner.cmd)
		assert.Contains(t, runner.cmd.Args, "ci@acme.example")
		assert.Contains(t, runner.cmd.Args, "https://issuer.example")
		assert.Equal(t, "/cache/pkg", runner.cmd.Args[len(runner.cmd.Args)-1])
	})
}
