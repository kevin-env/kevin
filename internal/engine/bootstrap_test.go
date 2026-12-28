package engine

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/dag"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/internal/statedir"
	"github.com/kevin-env/kevin/internal/step"
)

// scopeRuntime is a projectRuntime double whose ListByLabel reports a fixed
// set of containers for the other scope.
type scopeRuntime struct {
	stubRuntime

	otherLive []string
	relays    []string
	err       error
}

func (f *scopeRuntime) ListByLabel(_ context.Context, label, _ string) ([]string, error) {
	if label == container.LabelRole {
		return f.relays, f.err
	}
	return f.otherLive, f.err
}

func TestValidateSetupEnsure(t *testing.T) {
	h := &host{
		Config: &config.Config{Setup: map[string]config.Step{
			"group.member": {Uses: config.StepRef{Plugin: "p", Step: "persistent"}},
		}, Env: map[string]config.Step{
			"ephemeral": {Uses: config.StepRef{Plugin: "p", Step: "ephemeral"}},
		}},
		Caps: map[string]launcher.Info{"p": {Steps: []launcher.StepInfo{
			{Name: "persistent", Ensure: true}, {Name: "ephemeral"},
		}}},
	}
	require.NoError(t, validateSetupEnsure(h))
	h.Caps["p"] = launcher.Info{Steps: []launcher.StepInfo{{Name: "persistent"}}}
	err := validateSetupEnsure(h)
	require.ErrorContains(t, err, `setup step "group.member"`)
	require.ErrorContains(t, err, "p:persistent does not support Ensure")
}

func TestStopRelayIfAlone(t *testing.T) {
	newRun := func(rt projectRuntime) *run {
		return &run{cfg: &config.Config{Project: "p"}, runtime: rt}
	}

	t.Run("closes the relay when the other scope is not live", func(t *testing.T) {
		rl := newMocktrafficRelay(t)
		rl.EXPECT().Close().Return(nil)

		require.NoError(t, newRun(&scopeRuntime{}).stopRelayIfAlone(t.Context(), rl, config.ScopeEnv))
	})

	t.Run("leaves the relay when the other scope is live", func(t *testing.T) {
		rl := newMocktrafficRelay(t)

		require.NoError(t, newRun(&scopeRuntime{otherLive: []string{"setup-step"}}).stopRelayIfAlone(t.Context(), rl, config.ScopeEnv))
	})

	t.Run("the relay does not keep itself alive", func(t *testing.T) {
		rl := newMocktrafficRelay(t)
		rl.EXPECT().Close().Return(nil)
		rt := &scopeRuntime{otherLive: []string{"kevin-p-relay"}, relays: []string{"kevin-p-relay"}}

		require.NoError(t, newRun(rt).stopRelayIfAlone(t.Context(), rl, config.ScopeSetup))
	})

	t.Run("leaves the relay when liveness cannot be read", func(t *testing.T) {
		rl := newMocktrafficRelay(t)

		err := newRun(&scopeRuntime{err: assert.AnError}).stopRelayIfAlone(t.Context(), rl, config.ScopeEnv)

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

type cleanupRuntime struct {
	localRuntime

	removed        []string
	networkRemoved bool
	inspected      bool
}

func (r *cleanupRuntime) Inspect(context.Context, string) (container.Container, error) {
	r.inspected = true
	return container.Container{}, nil
}

func (r *cleanupRuntime) NetworkCreate(context.Context, string, container.NetworkOptions) error {
	return assert.AnError
}

func (r *cleanupRuntime) ListByLabel(_ context.Context, label, value string) ([]string, error) {
	switch {
	case label == container.LabelProject:
		return []string{"retained-setup", "env-orphan"}, nil
	case label == container.LabelScope && value == container.ScopeLabel("cleanup", config.ScopeSetup.String()):
		return []string{"retained-setup"}, nil
	default:
		return nil, nil
	}
}

func (r *cleanupRuntime) Remove(_ context.Context, name string) error {
	r.removed = append(r.removed, name)
	return nil
}

func (r *cleanupRuntime) NetworkRemove(context.Context, string) error {
	r.networkRemoved = true
	return nil
}

func TestRunEarlyCleanup(t *testing.T) {
	for _, mode := range []RunMode{RunSetup, RunEnvironment} {
		t.Run(strconv.Itoa(int(mode)), func(t *testing.T) {
			t.Setenv(statedir.ProjectStateDirEnv, t.TempDir())
			dir := configDir(t, proxyBlock(t)+"project: \"cleanup\"\nsetup: {}\nenv: {}\n")
			rt := &cleanupRuntime{}

			err := Run(t.Context(), Options{Dir: dir, Mode: mode, Runtime: rt, Events: io.Discard})

			require.ErrorIs(t, err, assert.AnError)
			if mode == RunSetup {
				assert.Empty(t, rt.removed)
				assert.False(t, rt.networkRemoved)
			} else {
				assert.Equal(t, []string{"env-orphan"}, rt.removed)
				assert.False(t, rt.networkRemoved)
			}
		})
	}
}

func TestTeardownPreservesResourcesOnDownFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   string
		failed  bool
		capture bool
	}{
		{name: "failure", setup: `setup: action: {uses: "builtin:exec", with: {up: command: ["true"], down: command: ["false"]}}`, failed: true},
		{name: "skipped", setup: `setup: {
			a: {uses: "builtin:exec", with: up: command: ["true"]}
			b: {uses: "builtin:exec", needs: ["a"], with: {up: command: ["${needs.a.out.stdout}"], down: command: ["true"]}}
		}`, failed: true},
		{name: "render error", setup: `setup: {
			a: {uses: "builtin:exec", with: up: command: ["true"]}
			b: {uses: "builtin:exec", needs: ["a"], with: {up: command: ["${needs.a.out.missing}"], down: command: ["true"]}}
		}`, failed: true, capture: true},
		{name: "success", setup: `setup: action: {uses: "builtin:exec", with: {up: command: ["true"], down: command: ["true"]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(statedir.ProjectStateDirEnv, t.TempDir())
			dir := configDir(t, proxyBlock(t)+"project: \"cleanup\"\n"+tc.setup+"\nenv: {}")
			if tc.capture {
				capture := filepath.Join(statedir.For(dir, "").Workspace(), "exec-stdout", "setup", "a")
				require.NoError(t, os.MkdirAll(filepath.Dir(capture), 0o700))
				require.NoError(t, os.WriteFile(capture, []byte("captured"), 0o600))
			}
			rt := &cleanupRuntime{}

			err := Teardown(t.Context(), Options{Dir: dir, Runtime: rt, Events: io.Discard})

			if tc.failed {
				require.Error(t, err)
				if tc.capture {
					require.ErrorContains(t, err, "no such key")
				}
				assert.Empty(t, rt.removed)
				assert.False(t, rt.networkRemoved)
				assert.False(t, rt.inspected)
			} else {
				require.NoError(t, err)
				assert.True(t, rt.inspected)
				assert.Equal(t, []string{"retained-setup", "env-orphan"}, rt.removed)
				assert.True(t, rt.networkRemoved)
			}
		})
	}
}

func TestSetupShutdownRetainsResources(t *testing.T) {
	rt := &cleanupRuntime{}
	rl := newMocktrafficRelay(t)
	r, plugin := configuredRun(t, `env: a: uses: "echo:echo"`)
	plugin.EXPECT().Up(mock.Anything, mock.Anything, mock.Anything).Return(step.Result{}, nil).Once()
	require.NoError(t, r.up(t.Context()))
	r.runtime = rt
	r.mode = RunSetup

	require.NoError(t, r.shutdown(t.Context(), rl, false))
	assert.Empty(t, rt.removed)
	assert.False(t, rt.networkRemoved)
}

type localRelay struct{ *mocktrafficRelay }

func (localRelay) Addr() string                   { return "127.0.0.2" }
func (localRelay) ProxyEndpoint() string          { return "127.0.0.2:8080" }
func (localRelay) SOCKS5Addr() string             { return "127.0.0.2:1080" }
func (localRelay) SOCKS5UDPAddrs() map[int]string { return map[int]string{4: "127.0.0.2:1081"} }

func TestSetupRejectsUnsupportedBeforeResources(t *testing.T) {
	t.Setenv(statedir.ProjectStateDirEnv, t.TempDir())
	dir := configDir(t, proxyBlock(t)+`project: "unsupported"
setup: pause: {uses: "builtin:fault", with: delay_ms: 1}
env: {}`)
	for _, mode := range []RunMode{RunSetup, RunEnvironment} {
		t.Run(strconv.Itoa(int(mode)), func(t *testing.T) {
			rt := &cleanupRuntime{}
			err := Run(t.Context(), Options{Dir: dir, Mode: mode, Runtime: rt, NoWait: true, Events: io.Discard})
			require.ErrorContains(t, err, "does not support Ensure")
			assert.False(t, rt.inspected)
			assert.Empty(t, rt.removed)
		})
	}
	require.NoError(t, Teardown(t.Context(), Options{Dir: dir, Runtime: &cleanupRuntime{}, Events: io.Discard}))
}

func TestRunRejectsCycleBeforePrepare(t *testing.T) {
	for _, mode := range []RunMode{RunSetup, RunEnvironment} {
		t.Run(strconv.Itoa(int(mode)), func(t *testing.T) {
			dir := configDir(t, proxyBlock(t)+`project: "cycle"
setup: {
 a: {uses: "builtin:exec", needs: ["b"], with: {up: command: ["true"], check: command: ["true"]}}
 b: {uses: "builtin:exec", needs: ["a"], with: {up: command: ["true"], check: command: ["true"]}}
}
env: {}`)
			err := Run(t.Context(), Options{Dir: dir, Mode: mode, Runtime: localRuntime{}, NoWait: true})
			require.ErrorIs(t, err, dag.ErrCycle)
			assert.NoDirExists(t, statedir.For(dir, "").Workspace())
		})
	}
}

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
				Dir: dir, Mode: RunEnvironment, NoWait: noWait, Keep: noWait, Runtime: rt, Events: io.Discard,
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
