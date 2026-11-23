package engine

import (
	"context"
	"io"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/internal/statedir"
	"github.com/kevin-env/kevin/internal/step"
)

// scopeRuntime is a projectRuntime double whose ListByLabel reports a fixed
// set of containers for the other scope.
type scopeRuntime struct {
	stubRuntime

	otherLive []string
	err       error
}

func (f *scopeRuntime) ListByLabel(context.Context, string, string) ([]string, error) {
	return f.otherLive, f.err
}

func TestStopRelayIfAlone(t *testing.T) {
	newRun := func(rt projectRuntime) *run {
		return &run{cfg: &config.Config{Project: "p"}, runtime: rt, scope: config.ScopeEnv}
	}

	t.Run("closes the relay when the other scope is not live", func(t *testing.T) {
		rl := newMocktrafficRelay(t)
		rl.EXPECT().Close().Return(nil)

		require.NoError(t, newRun(&scopeRuntime{}).stopRelayIfAlone(t.Context(), rl))
	})

	t.Run("leaves the relay when the other scope is live", func(t *testing.T) {
		rl := newMocktrafficRelay(t)

		require.NoError(t, newRun(&scopeRuntime{otherLive: []string{"setup-step"}}).stopRelayIfAlone(t.Context(), rl))
	})

	t.Run("leaves the relay when liveness cannot be read", func(t *testing.T) {
		rl := newMocktrafficRelay(t)

		err := newRun(&scopeRuntime{err: assert.AnError}).stopRelayIfAlone(t.Context(), rl)

		require.ErrorIs(t, err, assert.AnError)
	})
}

// localRuntime leaves network operations in memory and exposes no bridge gateway.
type localRuntime struct{ stubRuntime }

func (localRuntime) Available(context.Context) error { return nil }
func (localRuntime) NetworkCreate(context.Context, string, container.NetworkOptions) error {
	return nil
}

func (localRuntime) NetworkGateway(context.Context, string) (container.Gateway, error) {
	return container.Gateway{}, nil
}

type localRelay struct{ *mocktrafficRelay }

func (localRelay) Addr() string                   { return "127.0.0.2" }
func (localRelay) ProxyEndpoint() string          { return "127.0.0.2:8080" }
func (localRelay) SOCKS5Addr() string             { return "127.0.0.2:1080" }
func (localRelay) SOCKS5UDPAddrs() map[int]string { return map[int]string{4: "127.0.0.2:1081"} }

func TestRunDependencies(t *testing.T) {
	for _, noWait := range []bool{false, true} {
		t.Run(strconv.FormatBool(noWait), func(t *testing.T) {
			t.Setenv(statedir.UserStateDirEnv, t.TempDir())
			t.Setenv(statedir.ProjectStateDirEnv, t.TempDir())
			t.Setenv("DOCKER_HOST", "unix:///unavailable-kevin-test.sock")
			dir := configDir(t, proxyBlock(t)+"project: \"injected\"\nenv: {}\n")
			rt := localRuntime{}
			rl := localRelay{newMocktrafficRelay(t)}
			if !noWait {
				rl.EXPECT().Close().Return(nil).Once()
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var env step.Env
			err := Run(ctx, Options{
				Dir: dir, Scope: config.ScopeEnv, NoWait: noWait, Keep: noWait, Runtime: rt, Events: io.Discard,
				StartRelay: func(_ context.Context, got container.Containers, opts relay.Options) (Relay, error) {
					assert.Equal(t, rt, got)
					assert.Equal(t, "injected", opts.Project)
					assert.Equal(t, "kevin-injected", opts.Network)
					assert.Equal(t, config.ScopeEnv, opts.Scope)
					assert.NotEmpty(t, opts.ProxyAddr)
					assert.NotNil(t, opts.Authority)
					return rl, nil
				},
				OnEnvironment: func(e step.Env) {
					env = e
					if !noWait {
						cancel()
					}
				},
			})
			require.NoError(t, err)
			assert.Equal(t, rl.Addr(), env.Relay)
			assert.Equal(t, rl.SOCKS5Addr(), env.RelaySOCKS5Addr)
			assert.Equal(t, rl.SOCKS5UDPAddrs(), env.RelaySOCKS5UDPAddrs)
			assert.Equal(t, "http://"+rl.ProxyEndpoint(), env.ProxyEnv["HTTP_PROXY"])
			assert.DirExists(t, env.Workspace)
			assert.FileExists(t, env.CAPath)
		})
	}
}
