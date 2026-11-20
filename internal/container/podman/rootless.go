package podman

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/kevin-env/kevin/internal/container"
)

var _ container.RootlessEngine = Client{}

// Rootless implements [container.RootlessEngine]. It reports the rootless
// flag in the host security information of "podman info".
func (c Client) Rootless(ctx context.Context) (bool, error) {
	out, err := c.Output(ctx, nil, "info", "--format", "{{.Host.Security.Rootless}}")
	if err != nil {
		return false, fmt.Errorf("podman: read the rootless flag: %w", err)
	}
	rootless, err := strconv.ParseBool(strings.TrimSpace(out))
	if err != nil {
		return false, fmt.Errorf("podman: parse the rootless flag %q: %w", strings.TrimSpace(out), err)
	}
	return rootless, nil
}
