package kubernetes

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	minikubecmd "github.com/kevin-env/kevin/internal/command/minikube"
)

func TestTailWriter(t *testing.T) {
	var tail tailWriter
	n, err := tail.Write([]byte(strings.Repeat("a", labelRaceTailSize)))
	require.NoError(t, err)
	assert.Equal(t, labelRaceTailSize, n)
	_, _ = tail.Write([]byte("end"))

	assert.Len(t, tail.buf, labelRaceTailSize)
	assert.True(t, strings.HasSuffix(string(tail.buf), "aaend"))
}

func TestMinikubeDriverStartRetriesTheLabelRace(t *testing.T) {
	errStart := errors.New("exit status 80")
	raceText := "Error from server (NotFound): nodes \"demo-m02\" not found\n"

	tests := []struct {
		name      string
		stderr    []string // what each call prints; "" succeeds
		wantCalls int
		wantErr   bool
	}{
		{name: "no failure", stderr: []string{""}, wantCalls: 1},
		{name: "the race once", stderr: []string{raceText, ""}, wantCalls: 2},
		{name: "the race twice", stderr: []string{raceText, raceText, ""}, wantCalls: 3},
		{name: "the race for ever gives up", stderr: []string{raceText, raceText, raceText, raceText}, wantCalls: 3, wantErr: true},
		{name: "a missing control plane is not repeated", stderr: []string{"Error from server (NotFound): nodes \"demo\" not found\n"}, wantCalls: 1, wantErr: true},
		{name: "a missing node of another profile is not repeated", stderr: []string{"Error from server (NotFound): nodes \"other-m02\" not found\n"}, wantCalls: 1, wantErr: true},
		{name: "a race line followed by a lot of output is still found", stderr: []string{raceText + strings.Repeat("x\n", 1000), ""}, wantCalls: 2},
		{name: "another failure is not repeated", stderr: []string{"X Exiting due to GUEST_START: timeout"}, wantCalls: 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			cli := newMockminikubeCLI(t)
			cli.EXPECT().Start(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				RunAndReturn(func(_ context.Context, _ minikubecmd.StartSpec, _, stderr io.Writer) error {
					text := tt.stderr[calls]
					calls++
					if text == "" {
						return nil
					}
					_, _ = io.WriteString(stderr, text)
					return errStart
				}).Maybe()
			d := &minikubeDriver{name: "demo", cli: cli}

			err := d.startRetryingLabelRace(t.Context(), minikubecmd.StartSpec{Name: "demo"}, io.Discard, io.Discard)

			assert.Equal(t, tt.wantCalls, calls)
			if tt.wantErr {
				require.ErrorIs(t, err, errStart)
				return
			}
			require.NoError(t, err)
		})
	}
}
