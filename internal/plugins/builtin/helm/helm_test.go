package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	helmcmd "github.com/kevin-env/kevin/internal/command/helm"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/plugins/plugintest"
	"github.com/kevin-env/kevin/plugin"
)

// serveEnv makes the test binary serve the helm step as a plugin, so a test
// can read what the SDK reports about it over the real protocol.
const (
	serveEnv   = "KEVIN_HELM_TEST_SERVE"
	pluginName = "helmtest"
)

func TestMain(m *testing.M) {
	if os.Getenv(serveEnv) != "" {
		plugin.Serve(plugin.Plugin{Name: pluginName, Steps: map[string]plugin.Step{"helm": New()}})
		return
	}
	os.Exit(m.Run())
}

type capture struct {
	logs  []string
	owned []plugin.Ownership
}

func (c *capture) Log(_, text string)            { c.logs = append(c.logs, text) }
func (c *capture) Progress(string, int64, int64) {}

func (c *capture) Own(entry plugin.Ownership) { c.owned = append(c.owned, entry) }

func TestSchemaCarriesTheEmbeddedSchema(t *testing.T) {
	assert.NotEmpty(t, schema, "Schema must return the embedded schema.cue")
}

func TestDecode(t *testing.T) {
	t.Run("a with block carries the schema's defaults", func(t *testing.T) {
		cfg, err := decode(withDefaults(t, `{"kubeconfig":"/kc","chart":"c","release":"r"}`))
		require.NoError(t, err)
		assert.Equal(t, "default", cfg.Namespace)
		assert.True(t, cfg.CreateNamespace, "create_namespace must default to true")
		assert.Equal(t, "5m", cfg.Wait)
		assert.True(t, cfg.Atomic, "atomic must default to true")
		assert.False(t, cfg.Keep, "keep must default to false")
	})

	t.Run("reports broken JSON", func(t *testing.T) {
		_, err := decode([]byte("{"))
		assert.Error(t, err, "expected an error for malformed JSON")
	})
}

func TestResolveChart(t *testing.T) {
	cases := []struct {
		name, chart, repo, projectDir, want string
	}{
		{name: "relative path joins the project dir", chart: "./charts/demo", repo: "", projectDir: "/proj", want: "/proj/charts/demo"},
		{name: "a repo chart name is untouched", chart: "nginx", repo: "https://charts.example.com", projectDir: "/proj", want: "nginx"},
		{name: "an oci reference is untouched", chart: "oci://example.com/nginx", repo: "", projectDir: "/proj", want: "oci://example.com/nginx"},
		{name: "an absolute path is untouched", chart: "/abs/chart", repo: "", projectDir: "/proj", want: "/abs/chart"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, resolveChart(c.chart, c.repo, c.projectDir))
		})
	}
}

func TestParseWait(t *testing.T) {
	t.Run("empty disables wait", func(t *testing.T) {
		d, err := parseDuration("")
		require.NoError(t, err)
		assert.Zero(t, d)
	})

	t.Run("rejects a bad duration", func(t *testing.T) {
		_, err := parseDuration("not-a-duration")
		assert.Error(t, err, "expected an error for a malformed duration")
	})
}

func TestKindIsAction(t *testing.T) {
	assert.Equal(t, plugin.StepKindAction, Step{}.Kind(), "a helm step is apply-only")
}

func TestStepImplementsDowner(t *testing.T) {
	_, ok := any(Step{}).(plugin.TypedDowner[config])
	assert.True(t, ok, "a helm step must uninstall its release on teardown")
}

func TestStepIsIdempotent(t *testing.T) {
	assert.True(t, Step{}.Idempotent(), "helm upgrade --install reconciles the release rather than erroring on a rerun")
}

func TestDownKeepSkipsUninstall(t *testing.T) {
	cfg, err := json.Marshal(map[string]any{
		"release": "demo",
		"keep":    true,
	})
	require.NoError(t, err)

	out := &capture{}
	err = typed(Step{}).Down(t.Context(), &plugin.DownRequest{Config: cfg}, out)
	require.NoError(t, err)
	assert.Contains(t, out.logs, "keeping release demo")
}

func TestUp(t *testing.T) {
	cfg := withDefaults(t, `{"kubeconfig":"/kc","release":"demo","chart":"./charts/demo"}`)
	req := &plugin.UpRequest{Config: cfg, Env: plugin.Env{ProjectDir: "/proj"}}

	t.Run("installs the release and publishes outputs", func(t *testing.T) {
		cli := newMockcli(t)
		cli.EXPECT().UpgradeInstall(mock.Anything, mock.MatchedBy(func(spec helmcmd.UpgradeSpec) bool {
			return spec.Release == "demo" && spec.Chart == "/proj/charts/demo" && spec.Kubeconfig == "/kc"
		})).Return("", nil)

		res, err := typed(Step{cli: cli}).Up(t.Context(), req, &capture{})
		require.NoError(t, err)
		assert.Equal(t, plugin.StringMap(map[string]string{
			"release": "demo", "namespace": "default", "kubeconfig": "/kc", "context": "",
		}), res.Outputs)
	})

	t.Run("wraps a helm failure", func(t *testing.T) {
		cli := newMockcli(t)
		cli.EXPECT().UpgradeInstall(mock.Anything, mock.Anything).Return("", errors.New("boom"))

		_, err := typed(Step{cli: cli}).Up(t.Context(), req, &capture{})
		require.ErrorContains(t, err, "helm: boom")
	})
}

func TestDown(t *testing.T) {
	cfg := withDefaults(t, `{"kubeconfig":"/kc","release":"demo","chart":"c"}`)
	req := &plugin.DownRequest{Config: cfg}

	t.Run("uninstalls the release", func(t *testing.T) {
		cli := newMockcli(t)
		cli.EXPECT().Uninstall(mock.Anything, helmcmd.UninstallSpec{
			Kubeconfig: "/kc", Release: "demo", Namespace: "default",
		}).Return("", nil)

		out := &capture{}
		require.NoError(t, typed(Step{cli: cli}).Down(t.Context(), req, out))
		assert.Contains(t, out.logs, "release demo uninstalled")
	})

	t.Run("has nothing to remove when the cluster has no kubeconfig", func(t *testing.T) {
		ws := t.TempDir()
		cfg := withDefaults(t, fmt.Sprintf(`{"kubeconfig":%q,"release":"demo","chart":"c"}`, filepath.Join(ws, "kubeconfig", "gone")))
		gone := &plugin.DownRequest{Config: cfg, Env: plugin.Env{Workspace: ws}}

		out := &capture{}
		require.NoError(t, typed(Step{cli: newMockcli(t)}).Down(t.Context(), gone, out))
		assert.Contains(t, out.logs, "release demo already gone: its cluster has no kubeconfig")
	})

	t.Run("has nothing to remove when its cluster does not answer", func(t *testing.T) {
		ws := t.TempDir()
		kc := filepath.Join(ws, "kubeconfig", "dead")
		require.NoError(t, os.MkdirAll(filepath.Dir(kc), 0o750))
		require.NoError(t, os.WriteFile(kc, nil, 0o600))
		cfg := withDefaults(t, fmt.Sprintf(`{"kubeconfig":%q,"release":"demo","chart":"c"}`, kc))
		dead := &plugin.DownRequest{Config: cfg, Env: plugin.Env{Workspace: ws}}

		cli := newMockcli(t)
		cli.EXPECT().Uninstall(mock.Anything, mock.Anything).Return("", helmcmd.ErrClusterUnreachable)

		out := &capture{}
		require.NoError(t, typed(Step{cli: cli}).Down(t.Context(), dead, out))
		assert.Contains(t, out.logs, "release demo already gone: its cluster does not answer")
	})

	t.Run("a cluster of the user's own that does not answer is an error", func(t *testing.T) {
		cli := newMockcli(t)
		cli.EXPECT().Uninstall(mock.Anything, mock.Anything).Return("", helmcmd.ErrClusterUnreachable)

		require.ErrorIs(t, typed(Step{cli: cli}).Down(t.Context(), req, &capture{}), helmcmd.ErrClusterUnreachable)
	})

	t.Run("treats a missing release as done", func(t *testing.T) {
		cli := newMockcli(t)
		cli.EXPECT().Uninstall(mock.Anything, mock.Anything).Return("", helmcmd.ErrReleaseNotFound)

		out := &capture{}
		require.NoError(t, typed(Step{cli: cli}).Down(t.Context(), req, out))
		assert.Contains(t, out.logs, "release demo already gone")
	})

	t.Run("reports any other failure", func(t *testing.T) {
		cli := newMockcli(t)
		cli.EXPECT().Uninstall(mock.Anything, mock.Anything).Return("", errors.New("boom"))

		require.ErrorContains(t, typed(Step{cli: cli}).Down(t.Context(), req, &capture{}), "helm: boom")
	})
}

func TestStepSupportsEnsure(t *testing.T) {
	// The typed adapter has an Ensure method whatever it wraps, and reports
	// the capability to Info only when the step is a TypedEnsurer.
	_, ok := any(Step{}).(plugin.TypedEnsurer[config])
	require.True(t, ok, "a helm step must be usable in setup")

	cli := newMockcli(t)
	cli.EXPECT().UpgradeInstall(mock.Anything, mock.Anything).Return("", errors.New("boom"))
	req := &plugin.UpRequest{Config: withDefaults(t, `{"kubeconfig":"/kc","release":"demo","chart":"c"}`)}
	_, err := typed(Step{cli: cli}).Ensure(t.Context(), req, &capture{})
	require.ErrorContains(t, err, "boom")
}

// The fixtures of one helm step, "app" of the project "proj", and the calls it
// makes.
const (
	// The digest in ensureKey is that of "/kc\x00ctx".
	ensureKey     = "helm/release/583b0aa6f50a/default/demo"
	firstDeployed = "2026-12-05T12:27:29.940307987-05:00"
)

var (
	ensureStatus    = helmcmd.StatusSpec{Kubeconfig: "/kc", Context: "ctx", Release: "demo", Namespace: "default"}
	deployedRelease = helmcmd.Release{Name: "demo", Namespace: "default", Status: "deployed", FirstDeployed: firstDeployed}
)

// scopes are the two scopes of a step, which must behave the same.
var scopes = []plugin.Scope{plugin.ScopeSetup, plugin.ScopeEnv}

// ensureEnv is the environment of the step "app" in scope.
func ensureEnv(scope plugin.Scope) plugin.Env {
	return plugin.Env{Project: "proj", ProjectDir: "/proj", Scope: scope}
}

// ensureUpgrade is the helm upgrade --install call of the step "app".
func ensureUpgrade() helmcmd.UpgradeSpec {
	return helmcmd.UpgradeSpec{
		Kubeconfig: "/kc", Context: "ctx", Release: "demo", Namespace: "default", CreateNamespace: true,
		Chart: "/proj/charts/demo", ValuesFiles: []string{}, Wait: 5 * time.Minute, Atomic: true,
	}
}

// ensureRequest is a request for the step "app" in scope.
func ensureRequest(t *testing.T, scope plugin.Scope) *plugin.UpRequest {
	t.Helper()
	return &plugin.UpRequest{
		Step:   "app",
		Env:    ensureEnv(scope),
		Config: withDefaults(t, `{"kubeconfig":"/kc","context":"ctx","release":"demo","chart":"./charts/demo"}`),
	}
}

func TestPrepare(t *testing.T) {
	prepare := func(t *testing.T, with string) []string {
		t.Helper()
		// The mock fails the test on any call.
		res, err := plugin.Typed(schema, Step{cli: newMockcli(t)}).(plugin.Preparer). //nolint:errcheck // the adapter implements it
												Prepare(t.Context(), &plugin.UpRequest{Config: withDefaults(t, with)})
		require.NoError(t, err)
		assert.Empty(t, res.EgressAllow)
		return res.OwnershipKeys
	}
	const with = `{"kubeconfig":"/kc","context":"ctx","release":"demo","chart":"c"}`

	t.Run("names the release and its cluster", func(t *testing.T) {
		assert.Equal(t, []string{ensureKey}, prepare(t, with))
	})

	t.Run("keeps the key when the chart changes", func(t *testing.T) {
		assert.Equal(t, prepare(t, with), prepare(t, `{"kubeconfig":"/kc","context":"ctx","release":"demo","chart":"d","version":"2"}`))
	})

	others := map[string]string{
		"kubeconfig":   `{"kubeconfig":"/other","context":"ctx","release":"demo","chart":"c"}`,
		"kube context": `{"kubeconfig":"/kc","context":"other","release":"demo","chart":"c"}`,
		"namespace":    `{"kubeconfig":"/kc","context":"ctx","release":"demo","chart":"c","namespace":"web"}`,
		"release":      `{"kubeconfig":"/kc","context":"ctx","release":"other","chart":"c"}`,
	}
	for name, other := range others {
		t.Run("differs with the "+name, func(t *testing.T) {
			assert.NotEqual(t, prepare(t, with), prepare(t, other))
		})
	}
}

// TestEnsure proves that Up and Ensure do the same in both scopes: one
// helm upgrade --install, which installs a missing release and takes over one
// that exists whoever installed it, with no question asked first and no
// ownership reported.
func TestEnsure(t *testing.T) {
	for _, scope := range scopes {
		step := func(cli *mockcli) stepAll { return typed(Step{cli: cli}) }
		calls := map[string]func(stepAll, context.Context, *plugin.UpRequest, plugin.Emitter) (*plugin.Result, error){
			"Up":     stepAll.Up,
			"Ensure": stepAll.Ensure,
		}
		for name, call := range calls {
			t.Run(name+" in the "+scope.String()+" scope", func(t *testing.T) {
				t.Run("runs helm upgrade --install and publishes outputs", func(t *testing.T) {
					out := &capture{}
					// The mock fails the test on any other call.
					cli := newMockcli(t)
					cli.EXPECT().UpgradeInstall(mock.Anything, ensureUpgrade()).Return("", nil).Once()

					res, err := call(step(cli), t.Context(), ensureRequest(t, scope), out)
					require.NoError(t, err)
					assert.Equal(t, plugin.StringMap(map[string]string{
						"release": "demo", "namespace": "default", "kubeconfig": "/kc", "context": "ctx",
					}), res.Outputs)
					assert.Empty(t, out.owned)
					assert.Empty(t, res.Ownership)
				})

				t.Run("wraps a helm failure", func(t *testing.T) {
					cli := newMockcli(t)
					cli.EXPECT().UpgradeInstall(mock.Anything, ensureUpgrade()).Return("", errors.New("boom"))

					_, err := call(step(cli), t.Context(), ensureRequest(t, scope), &capture{})
					require.ErrorContains(t, err, "helm: boom")
				})
			})
		}
	}

	t.Run("a bad wait fails before helm runs", func(t *testing.T) {
		req := ensureRequest(t, plugin.ScopeSetup)
		req.Config = withDefaults(t, `{"kubeconfig":"/kc","release":"demo","chart":"c","wait":"soon"}`)

		_, err := typed(Step{cli: newMockcli(t)}).Ensure(t.Context(), req, &capture{})
		require.ErrorContains(t, err, `helm: wait "soon"`)
	})
}

func TestExport(t *testing.T) {
	request := func(t *testing.T, scope plugin.Scope) *plugin.ExportRequest {
		t.Helper()
		up := ensureRequest(t, scope)
		return &plugin.ExportRequest{Step: up.Step, Env: up.Env, Config: up.Config}
	}

	for _, scope := range scopes {
		t.Run("reports the outputs of an installed release in the "+scope.String()+" scope", func(t *testing.T) {
			// The mock fails the test on any call but Status, so the labels
			// of the release do not matter.
			cli := newMockcli(t)
			cli.EXPECT().Status(mock.Anything, ensureStatus).Return(deployedRelease, nil)

			res, err := typed(Step{cli: cli}).Export(t.Context(), request(t, scope))
			require.NoError(t, err)
			assert.Equal(t, outputs(config{Release: "demo", Namespace: "default", Kubeconfig: "/kc", Context: "ctx"}), res.Out)
		})

		t.Run("fails without the release in the "+scope.String()+" scope", func(t *testing.T) {
			cli := newMockcli(t)
			cli.EXPECT().Status(mock.Anything, ensureStatus).Return(helmcmd.Release{}, helmcmd.ErrReleaseNotFound)

			_, err := typed(Step{cli: cli}).Export(t.Context(), request(t, scope))
			require.ErrorIs(t, err, ErrNotInstalled)
			require.ErrorContains(t, err, "`kevin setup` first")
		})

		t.Run("reports a failed status call in the "+scope.String()+" scope", func(t *testing.T) {
			cli := newMockcli(t)
			cli.EXPECT().Status(mock.Anything, ensureStatus).Return(helmcmd.Release{}, errors.New("unreachable"))

			_, err := typed(Step{cli: cli}).Export(t.Context(), request(t, scope))
			require.ErrorContains(t, err, "unreachable")
			assert.NotErrorIs(t, err, ErrNotInstalled)
		})
	}
}

func TestInfo(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	client, err := launcher.Launch(t.Context(), pluginName, launcher.Spec{
		Cmd: self, Env: map[string]string{serveEnv: "1"}, Dir: t.TempDir(),
	})
	require.NoError(t, err)
	t.Cleanup(client.Close)

	info, err := client.Info(t.Context())
	require.NoError(t, err)
	st, ok := info.Step("helm")
	require.True(t, ok)
	assert.True(t, st.Prepare)
	assert.True(t, st.Ensure)
	assert.True(t, st.Down)
	assert.True(t, st.Export)
}

// TestDownScopes proves that Down does the same in both scopes: it uninstalls
// the release under the name without asking whose it is.
func TestDownScopes(t *testing.T) {
	uninstall := helmcmd.UninstallSpec{Kubeconfig: "/kc", Context: "ctx", Release: "demo", Namespace: "default"}
	request := func(t *testing.T, scope plugin.Scope) *plugin.DownRequest {
		t.Helper()
		up := ensureRequest(t, scope)
		return &plugin.DownRequest{Step: up.Step, Env: up.Env, Config: up.Config}
	}

	for _, scope := range scopes {
		t.Run("uninstalls the release in the "+scope.String()+" scope", func(t *testing.T) {
			// The mock fails the test on any call but Uninstall.
			cli := newMockcli(t)
			cli.EXPECT().Uninstall(mock.Anything, uninstall).Return("", nil)

			require.NoError(t, typed(Step{cli: cli}).Down(t.Context(), request(t, scope), &capture{}))
		})

		t.Run("treats an absent release as done in the "+scope.String()+" scope", func(t *testing.T) {
			cli := newMockcli(t)
			cli.EXPECT().Uninstall(mock.Anything, uninstall).Return("", helmcmd.ErrReleaseNotFound)

			out := &capture{}
			require.NoError(t, typed(Step{cli: cli}).Down(t.Context(), request(t, scope), out))
			assert.Contains(t, out.logs, "release demo already gone")
		})

		t.Run("reports a failed uninstall in the "+scope.String()+" scope", func(t *testing.T) {
			cli := newMockcli(t)
			cli.EXPECT().Uninstall(mock.Anything, uninstall).Return("", errors.New("boom"))

			require.ErrorContains(t, typed(Step{cli: cli}).Down(t.Context(), request(t, scope), &capture{}), "helm: boom")
		})

		t.Run("a cluster of kevin's that does not answer has nothing to remove in the "+scope.String()+" scope", func(t *testing.T) {
			ws := t.TempDir()
			kc := filepath.Join(ws, "kubeconfig", "dead")
			require.NoError(t, os.MkdirAll(filepath.Dir(kc), 0o750))
			require.NoError(t, os.WriteFile(kc, nil, 0o600))
			dead := &plugin.DownRequest{
				Step:   "app",
				Env:    plugin.Env{Project: "proj", Scope: scope, Workspace: ws},
				Config: withDefaults(t, fmt.Sprintf(`{"kubeconfig":%q,"release":"demo","chart":"c"}`, kc)),
			}
			cli := newMockcli(t)
			cli.EXPECT().Uninstall(mock.Anything, mock.Anything).Return("", helmcmd.ErrClusterUnreachable)

			out := &capture{}
			require.NoError(t, typed(Step{cli: cli}).Down(t.Context(), dead, out))
			assert.Contains(t, out.logs, "release demo already gone: its cluster does not answer")
		})

		t.Run("keep leaves the release alone in the "+scope.String()+" scope", func(t *testing.T) {
			req := request(t, scope)
			req.Config = withDefaults(t, `{"kubeconfig":"/kc","release":"demo","chart":"c","keep":true}`)

			require.NoError(t, typed(Step{cli: newMockcli(t)}).Down(t.Context(), req, &capture{}))
		})
	}
}

// withDefaults feeds a with block to the plugin the way the engine does.
func withDefaults(t *testing.T, with string) []byte {
	t.Helper()
	return plugintest.Defaulted(t, schema, with)
}

// stepAll is every optional part the SDK's typed adapter offers, so a test
// can call it with a raw with block.
type stepAll interface {
	plugin.Step
	plugin.Ensurer
	plugin.Downer
	plugin.Exporter
}

// typed wraps s the way New does.
func typed(s Step) stepAll { return plugin.Typed(schema, s).(stepAll) } //nolint:errcheck,ireturn // the adapter implements every part

// decode parses a with block the way the SDK does for a typed step.
func decode(data []byte) (config, error) {
	var cfg config
	if len(data) == 0 {
		return cfg, nil
	}
	err := json.Unmarshal(data, &cfg)
	return cfg, err
}
