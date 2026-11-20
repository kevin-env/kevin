// Package relaytest builds the relay image from this checkout for tests that
// start a real relay.
package relaytest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/container/engines"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/plugin"
)

// Tag is the docker image that Build produces. It matches RelayImageTag in
// build/main.go.
const Tag = "kevin-relay:dev"

// TagFor returns the image name that Build produces with engine e.
func TagFor(e plugin.Engine) string {
	if e == plugin.EnginePodman {
		// Podman stores a built image as localhost/<tag>, and the cluster
		// node keeps that name when it loads the saved archive. The relay
		// pod never pulls, so it must name the image the same way.
		return "localhost/" + Tag
	}
	return Tag
}

var (
	buildDocker = sync.OnceValues(func() (string, error) { return build(plugin.EngineDocker) })
	buildPodman = sync.OnceValues(func() (string, error) { return build(plugin.EnginePodman) })
)

// Build builds the relay image from this checkout with engine e, once per
// engine per test binary, and returns its [TagFor] name. It returns
// [ErrUnsupportedEngine] when e is neither docker nor podman.
func Build(e plugin.Engine) (string, error) {
	switch e {
	case plugin.EngineDocker:
		return buildDocker()
	case plugin.EnginePodman:
		return buildPodman()
	default:
		return "", fmt.Errorf("%w: %d", ErrUnsupportedEngine, e)
	}
}

// UseDevImage builds the relay image with engine e and points relay.Ref at
// it for the rest of t. It fails t when the image does not build.
func UseDevImage(t *testing.T, e plugin.Engine) {
	t.Helper()

	tag, err := Build(e)
	require.NoError(t, err)
	t.Setenv(relay.ImageEnvVar, tag)
}

func build(e plugin.Engine) (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", ErrNoRepoRoot
	}
	root := filepath.Join(filepath.Dir(file), "..", "..", "..")

	dir, err := os.MkdirTemp("", "kevin-relay-image")
	if err != nil {
		return "", fmt.Errorf("relaytest: %w", err)
	}
	defer os.RemoveAll(dir) //nolint:errcheck // best effort cleanup of a temp directory

	bin := filepath.Join(dir, "linux", runtime.GOARCH, "kevin-relay")
	goBuild := exec.CommandContext(context.Background(), "go", "build", "-o", bin, "./cmd/kevin-relay") //nolint:gosec // bin is a path under a fresh temp directory
	goBuild.Dir = root
	goBuild.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := goBuild.CombinedOutput(); err != nil {
		return "", fmt.Errorf("relaytest: build kevin-relay: %w: %s", err, out)
	}

	tag := TagFor(e)
	var out bytes.Buffer
	if err := engines.Of(e).Build(context.Background(), container.BuildSpec{
		Context:    dir,
		Dockerfile: filepath.Join(root, "build", "relay.Dockerfile"),
		Tag:        tag,
		Args:       map[string]string{"TARGETARCH": runtime.GOARCH},
	}, &out); err != nil {
		return "", fmt.Errorf("relaytest: build %s: %w: %s", tag, err, out.String())
	}
	return tag, nil
}
