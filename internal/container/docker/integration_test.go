//go:build integration

package docker

import (
	"context"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"

	"github.com/kevin-env/kevin/internal/container/containertest"
)

func TestRuntimeSuite(t *testing.T) {
	suite.Run(t, &containertest.RuntimeSuite{Runtime: Client{}, Binary: "docker", RemoveImage: func(t *testing.T, image string) {
		t.Helper()
		out, err := exec.CommandContext(context.WithoutCancel(t.Context()), "docker", "image", "rm", image).CombinedOutput()
		assert.NoError(t, err, "%s", out)
	}})
}
