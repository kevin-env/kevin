package podman

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/command/commandtest"
	"github.com/kevin-env/kevin/internal/container/clirt"
)

func TestRootless(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		runErr  error
		want    bool
		wantErr bool
	}{
		{name: "rootless podman", out: "true\n", want: true},
		{name: "rootful podman", out: "false\n"},
		{name: "output that is not a boolean", out: "<no value>\n", wantErr: true},
		{name: "empty output", out: "", wantErr: true},
		{name: "a failing podman", runErr: errors.New("exit status 125"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var args []string
			runner := commandtest.NewMockRunner(t)
			runner.EXPECT().Run(mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, cmd *exec.Cmd) error {
					args = cmd.Args
					_, _ = io.WriteString(cmd.Stdout, tt.out)
					return tt.runErr
				})
			c := Client{Client: clirt.Client[flavor]{Runner: runner}}

			got, err := c.Rootless(t.Context())

			assert.Equal(t, []string{"podman", "info", "--format", "{{.Host.Security.Rootless}}"}, args)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
