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
	"github.com/kevin-env/kevin/plugin"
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

func TestMinikubeDriverStartReportsTheLabelRace(t *testing.T) {
	errStart := errors.New("exit status 80")
	raceText := "Error from server (NotFound): nodes \"demo-m02\" not found\n"

	tests := []struct {
		name     string
		stderr   string
		wantErr  bool
		wantRace bool
	}{
		{name: "no failure"},
		{name: "the race", stderr: raceText, wantErr: true, wantRace: true},
		{name: "a race line followed by a lot of output is still found", stderr: raceText + strings.Repeat("x\n", 1000), wantErr: true, wantRace: true},
		{name: "a missing control plane is not the race", stderr: "Error from server (NotFound): nodes \"demo\" not found\n", wantErr: true},
		{name: "a missing node of another profile is not the race", stderr: "Error from server (NotFound): nodes \"other-m02\" not found\n", wantErr: true},
		{name: "another failure is not the race", stderr: "X Exiting due to GUEST_START: timeout", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cli := newMockminikubeCLI(t)
			cli.EXPECT().Start(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				RunAndReturn(func(_ context.Context, _ minikubecmd.StartSpec, _, stderr io.Writer) error {
					if tt.stderr == "" {
						return nil
					}
					_, _ = io.WriteString(stderr, tt.stderr)
					return errStart
				})
			d := &minikubeDriver{name: "demo", cli: cli}

			err := d.start(t.Context(), minikubecmd.StartSpec{Name: "demo"}, io.Discard, io.Discard)

			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errStart)
			assert.Equal(t, tt.wantRace, errors.Is(err, ErrLabelRace))
		})
	}
}

// raceCluster returns a driver whose minikube start fails with the label race
// for the first races calls, then succeeds. It also returns what the commands
// ran, in order. A start leaves the nodes in the listing, and a delete takes
// them out.
func raceCluster(t *testing.T, races int) (*minikubeDriver, *[]string) {
	t.Helper()
	var calls []string
	var present bool
	cli := newMockminikubeCLI(t)
	cli.EXPECT().Download(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	cli.EXPECT().Delete(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, name, _ string, _ bool, _ io.Writer) error {
			calls = append(calls, "delete "+name)
			present = false
			return nil
		}).Maybe()
	starts := 0
	cli.EXPECT().Start(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ minikubecmd.StartSpec, _, stderr io.Writer) error {
			calls = append(calls, "start")
			present = true
			if starts++; starts <= races {
				_, _ = io.WriteString(stderr, "Error from server (NotFound): nodes \"demo-m02\" not found\n")
				return errors.New("exit status 80")
			}
			return nil
		}).Maybe()

	d := &minikubeDriver{
		name: "demo", kubeconfig: t.TempDir() + "/kubeconfig",
		env: plugin.Env{Workspace: t.TempDir(), Project: "proj"},
		cfg: config{Workers: map[string]map[string]any{"worker": {}}},
		rt: fakeRuntime{listByLabel: func(context.Context, string, string) ([]string, error) {
			if !present {
				return nil, nil
			}
			return []string{"demo", "demo-m02"}, nil
		}},
		cli:      cli,
		cacheDir: func() (string, error) { return t.TempDir(), nil },
	}
	return d, &calls
}

func TestMinikubeDriverCreateLabelRace(t *testing.T) {
	t.Run("the race once removes the cluster and starts a new one", func(t *testing.T) {
		d, calls := raceCluster(t, 1)

		nodes, err := d.Create(t.Context(), createSpec{}, &capture{})

		require.NoError(t, err)
		assert.Equal(t, []string{"demo", "demo-m02"}, nodes)
		assert.Equal(t, 2, startCount(*calls))
		assert.Equal(t, "start", (*calls)[len(*calls)-1])
		assert.Equal(t, "delete demo", (*calls)[len(*calls)-2], "the failed cluster goes before the next start")
	})

	t.Run("retain still creates the cluster again, and keeps the last failure", func(t *testing.T) {
		d, calls := raceCluster(t, maxLabelRaceRetries+1)
		d.cfg.Retain = true

		_, err := d.Create(t.Context(), createSpec{}, &capture{})

		require.ErrorIs(t, err, ErrLabelRace)
		assert.Equal(t, maxLabelRaceRetries+1, startCount(*calls))
		assert.Equal(t, "start", (*calls)[len(*calls)-1], "retain leaves the last attempt for inspection")
	})

	t.Run("the race for ever gives up", func(t *testing.T) {
		d, calls := raceCluster(t, 100)

		_, err := d.Create(t.Context(), createSpec{}, &capture{})

		require.ErrorIs(t, err, ErrLabelRace)
		assert.Equal(t, maxLabelRaceRetries+1, startCount(*calls))
	})

	t.Run("another failure is not repeated, and is rolled back once", func(t *testing.T) {
		d, calls := raceCluster(t, 0)
		d.cli = failingStart(t, calls)

		_, err := d.Create(t.Context(), createSpec{}, &capture{})

		require.Error(t, err)
		require.NotErrorIs(t, err, ErrLabelRace)
		assert.Equal(t, []string{"delete demo", "start", "delete demo"}, *calls, "the stale cluster, the start, then the rollback")
	})

	t.Run("a cancelled context stops the retries", func(t *testing.T) {
		d, calls := raceCluster(t, 100)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		d.cli = cancellingRace(t, calls, cancel)

		_, err := d.Create(ctx, createSpec{}, &capture{})

		require.ErrorIs(t, err, ErrLabelRace)
		assert.Equal(t, 1, startCount(*calls), "a cancelled create does not start again")
	})
}

func TestMinikubeDriverCreateNodeCount(t *testing.T) {
	d, _ := raceCluster(t, 0)
	d.cfg.Workers = map[string]map[string]any{"a": {}, "b": {}}

	_, err := d.Create(t.Context(), createSpec{}, &capture{})

	require.ErrorIs(t, err, ErrNodeCount)
	assert.Contains(t, err.Error(), "2 node(s), want 3")
}

// failingStart returns a minikube that fails to start for a reason that is not
// the label race, and records its calls.
func failingStart(t *testing.T, calls *[]string) *mockminikubeCLI {
	t.Helper()
	cli := newMockminikubeCLI(t)
	cli.EXPECT().Download(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	cli.EXPECT().Delete(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, name, _ string, _ bool, _ io.Writer) error {
			*calls = append(*calls, "delete "+name)
			return nil
		}).Maybe()
	cli.EXPECT().Start(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ minikubecmd.StartSpec, _, stderr io.Writer) error {
			*calls = append(*calls, "start")
			_, _ = io.WriteString(stderr, "X Exiting due to GUEST_START: timeout")
			return errors.New("exit status 80")
		})
	return cli
}

// cancellingRace returns a minikube whose start cancels the context of the
// create, and then fails with the label race.
func cancellingRace(t *testing.T, calls *[]string, cancel context.CancelFunc) *mockminikubeCLI {
	t.Helper()
	cli := newMockminikubeCLI(t)
	cli.EXPECT().Download(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	cli.EXPECT().Delete(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	cli.EXPECT().Start(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ minikubecmd.StartSpec, _, stderr io.Writer) error {
			*calls = append(*calls, "start")
			cancel()
			_, _ = io.WriteString(stderr, "Error from server (NotFound): nodes \"demo-m02\" not found\n")
			return errors.New("exit status 80")
		})
	return cli
}

func startCount(calls []string) int {
	n := 0
	for _, call := range calls {
		if call == "start" {
			n++
		}
	}
	return n
}
