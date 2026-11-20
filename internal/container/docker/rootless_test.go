package docker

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
		wantErr string
	}{
		{name: "rootless daemon", out: `["name=seccomp,profile=builtin","name=rootless","name=cgroupns"]`, want: true},
		{name: "rootful daemon", out: `["name=seccomp,profile=builtin","name=cgroupns"]`},
		{name: "no security options", out: "null"},
		{name: "empty list", out: "[]"},
		{name: "output that is not JSON", out: "oops", wantErr: "docker: parse the security options"},
		{name: "a failing docker", runErr: errors.New("exit status 1"), wantErr: "docker: read the security options"},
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

			assert.Equal(t, []string{"docker", "info", "--format", "{{json .SecurityOptions}}"}, args)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, "docker:")
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
