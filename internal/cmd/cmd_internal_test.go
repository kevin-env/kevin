package cmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/engine"
	"github.com/kevin-env/kevin/internal/step"
)

func TestResolveIPv6(t *testing.T) {
	for value, want := range map[string]engine.IPv6Mode{"": engine.IPv6Auto, "auto": engine.IPv6Auto, "off": engine.IPv6Off} {
		got, err := resolveIPv6(&options{ipv6: value})
		require.NoError(t, err, "value %q", value)
		assert.Equal(t, want, got, "value %q", value)
	}

	_, err := resolveIPv6(&options{ipv6: "on"})
	require.ErrorIs(t, err, ErrUnknownIPv6Mode)
}

func TestPrintEnvironmentInfo(t *testing.T) {
	var buf bytes.Buffer
	printEnvironmentInfo(&buf, step.Env{
		ConsoleAddr:   "127.0.0.1:18081",
		HTTPProxyAddr: "127.0.0.1:18080",
	})

	out := buf.String()
	assert.Contains(t, out, "http://127.0.0.1:18081")
	assert.Contains(t, out, "http://127.0.0.1:18080")
	assert.Contains(t, out, "http://127.0.0.1:18081/_mcp")
	assert.Contains(t, out, "export HTTP_PROXY=http://127.0.0.1:18080 HTTPS_PROXY=http://127.0.0.1:18080")
	assert.Contains(t, out, "claude mcp add --transport http kevin http://127.0.0.1:18081/_mcp")
}

func TestPrintSignHint(t *testing.T) {
	var buf bytes.Buffer

	require.NoError(t, printSignHint(&buf, "/tmp/pkg.tar.gz"))

	assert.Contains(t, buf.String(), "minisign -Sm /tmp/pkg.tar.gz")
	assert.Contains(t, buf.String(), "cosign sign-blob --bundle /tmp/pkg.tar.gz.sigstore.json /tmp/pkg.tar.gz")
}
