package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/kevin-env/kevin/internal/container"
)

// securityRootless is the entry in the security options of the daemon that
// marks a rootless daemon.
const securityRootless = "name=rootless"

var _ container.RootlessEngine = Client{}

// Rootless implements [container.RootlessEngine]. It reports whether the
// security options in "docker info" include the rootless entry.
func (c Client) Rootless(ctx context.Context) (bool, error) {
	out, err := c.Output(ctx, nil, "info", "--format", "{{json .SecurityOptions}}")
	if err != nil {
		return false, fmt.Errorf("docker: read the security options: %w", err)
	}
	return rootlessFromOptions(out)
}

// rootlessFromOptions reports whether out, the JSON list that "docker info"
// prints for the security options, names a rootless daemon.
func rootlessFromOptions(out string) (bool, error) {
	var options []string
	if err := json.Unmarshal([]byte(out), &options); err != nil {
		return false, fmt.Errorf("docker: parse the security options: %w", err)
	}
	return slices.Contains(options, securityRootless), nil
}
