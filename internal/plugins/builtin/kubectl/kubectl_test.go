package kubectl

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	kubectlcmd "github.com/kevin-env/kevin/internal/command/kubectl"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/plugin"
)

// serveEnv makes the test binary serve the kubectl step as a plugin, so a
// test can read what the SDK reports about it over the real protocol.
const (
	serveEnv   = "KEVIN_KUBECTL_TEST_SERVE"
	pluginName = "kubectltest"
)

func TestMain(m *testing.M) {
	if os.Getenv(serveEnv) != "" {
		plugin.Serve(plugin.Plugin{Name: pluginName, Steps: map[string]plugin.Step{"kubectl": New()}})
		return
	}
	os.Exit(m.Run())
}

type capture struct{ logs []string }

func (c *capture) Log(_, text string)            { c.logs = append(c.logs, text) }
func (c *capture) Progress(string, int64, int64) {}

func (*capture) Own(plugin.Ownership) {}

func TestSchemaCarriesTheEmbeddedSchema(t *testing.T) {
	assert.NotEmpty(t, schema, "Schema must return the embedded schema.cue")
}

func TestDecode(t *testing.T) {
	t.Run("empty config", func(t *testing.T) {
		cfg, err := decode(nil)
		require.NoError(t, err)
		assert.False(t, cfg.ServerSide, "server_side must default to false")
		assert.False(t, cfg.Keep, "keep must default to false")
	})

	t.Run("reports broken JSON", func(t *testing.T) {
		_, err := decode([]byte("{"))
		assert.Error(t, err, "expected an error for malformed JSON")
	})
}

func TestValidateSource(t *testing.T) {
	t.Run("rejects zero", func(t *testing.T) {
		require.ErrorIs(t, validateSource(config{}), ErrSource)
	})

	t.Run("rejects multiple", func(t *testing.T) {
		require.ErrorIs(t, validateSource(config{Manifest: "a", Path: "b"}), ErrSource)
	})

	t.Run("accepts exactly one", func(t *testing.T) {
		assert.NoError(t, validateSource(config{Manifest: "a"}))
	})
}

func TestUpRejectsZeroSources(t *testing.T) {
	_, err := typed(Step{}).Up(t.Context(), &plugin.UpRequest{
		Config: json.RawMessage(`{"kubeconfig":"/tmp/kubeconfig"}`),
	}, &capture{})
	assert.ErrorIs(t, err, ErrSource)
}

func TestResolvePath(t *testing.T) {
	cases := []struct {
		name, path, projectDir, want string
	}{
		{name: "empty path passes through", path: "", projectDir: "/proj", want: ""},
		{name: "absolute path is untouched", path: "/abs/path", projectDir: "/proj", want: "/abs/path"},
		{name: "no project dir passes through", path: "rel/path", projectDir: "", want: "rel/path"},
		{name: "relative path joins the project dir", path: "rel/path", projectDir: "/proj", want: filepath.Join("/proj", "rel/path")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, resolvePath(c.path, c.projectDir))
		})
	}
}

func TestKindIsAction(t *testing.T) {
	assert.Equal(t, plugin.StepKindAction, Step{}.Kind(), "a kubectl step is apply-only")
}

func TestStepImplementsDowner(t *testing.T) {
	_, ok := any(Step{}).(plugin.TypedDowner[config])
	assert.True(t, ok, "a kubectl step must delete what it applied on teardown")
}

func TestStepIsIdempotent(t *testing.T) {
	assert.True(t, Step{}.Idempotent(), "kubectl apply reconciles the cluster rather than erroring on a rerun")
}

func TestDownRejectsZeroSources(t *testing.T) {
	err := typed(Step{}).Down(t.Context(), &plugin.DownRequest{
		Config: json.RawMessage(`{"kubeconfig":"/tmp/kubeconfig"}`),
	}, &capture{})
	assert.ErrorIs(t, err, ErrSource)
}

func TestDownKeepSkipsDelete(t *testing.T) {
	out := &capture{}
	err := typed(Step{}).Down(t.Context(), &plugin.DownRequest{
		Config: json.RawMessage(`{"kubeconfig":"/tmp/kubeconfig","manifest":"apiVersion: v1\n","keep":true}`),
	}, out)
	require.NoError(t, err)
	assert.Contains(t, out.logs, "keeping inline manifest")
}

func TestUp(t *testing.T) {
	req := &plugin.UpRequest{
		Config: json.RawMessage(`{"kubeconfig":"/kc","path":"deploy.yaml"}`),
		Env:    plugin.Env{ProjectDir: "/proj"},
	}

	t.Run("applies the manifest and publishes outputs", func(t *testing.T) {
		cli := newMockcli(t)
		cli.EXPECT().Apply(mock.Anything, kubectlcmd.ApplySpec{
			Kubeconfig: "/kc", Path: "/proj/deploy.yaml",
		}).Return("", nil)

		res, err := typed(Step{cli: cli}).Up(t.Context(), req, &capture{})
		require.NoError(t, err)
		assert.Equal(t, plugin.StringMap(map[string]string{
			"kubeconfig": "/kc", "context": "", "namespace": "",
		}), res.Outputs)
	})

	t.Run("wraps a kubectl failure", func(t *testing.T) {
		cli := newMockcli(t)
		cli.EXPECT().Apply(mock.Anything, mock.Anything).Return("", errors.New("boom"))

		_, err := typed(Step{cli: cli}).Up(t.Context(), req, &capture{})
		require.ErrorContains(t, err, "kubectl: boom")
	})
}

func TestDown(t *testing.T) {
	req := &plugin.DownRequest{Config: json.RawMessage(`{"kubeconfig":"/kc","manifest":"kind: Pod"}`)}

	t.Run("deletes what Up applied", func(t *testing.T) {
		cli := newMockcli(t)
		cli.EXPECT().Delete(mock.Anything, kubectlcmd.DeleteSpec{
			Kubeconfig: "/kc", Manifest: "kind: Pod",
		}).Return("", nil)

		out := &capture{}
		require.NoError(t, typed(Step{cli: cli}).Down(t.Context(), req, out))
		assert.Contains(t, out.logs, "deleted")
	})

	t.Run("wraps a kubectl failure", func(t *testing.T) {
		cli := newMockcli(t)
		cli.EXPECT().Delete(mock.Anything, mock.Anything).Return("", errors.New("boom"))

		require.ErrorContains(t, typed(Step{cli: cli}).Down(t.Context(), req, &capture{}), "kubectl: boom")
	})

	t.Run("has nothing to delete when its cluster has no kubeconfig", func(t *testing.T) {
		ws := t.TempDir()
		kc := filepath.Join(ws, "kubeconfig", "gone")
		gone := &plugin.DownRequest{
			Config: json.RawMessage(fmt.Sprintf(`{"kubeconfig":%q,"manifest":"kind: Pod"}`, kc)),
			Env:    plugin.Env{Workspace: ws},
		}

		out := &capture{}
		require.NoError(t, typed(Step{cli: newMockcli(t)}).Down(t.Context(), gone, out))
		assert.Contains(t, out.logs, "inline manifest already gone: its cluster has no kubeconfig")
	})

	t.Run("has nothing to delete when its cluster does not answer", func(t *testing.T) {
		ws := t.TempDir()
		kc := filepath.Join(ws, "kubeconfig", "dead")
		require.NoError(t, os.MkdirAll(filepath.Dir(kc), 0o750))
		require.NoError(t, os.WriteFile(kc, nil, 0o600))
		dead := &plugin.DownRequest{
			Config: json.RawMessage(fmt.Sprintf(`{"kubeconfig":%q,"manifest":"kind: Pod"}`, kc)),
			Env:    plugin.Env{Workspace: ws},
		}

		cli := newMockcli(t)
		cli.EXPECT().Delete(mock.Anything, mock.Anything).Return("", kubectlcmd.ErrClusterUnreachable)

		out := &capture{}
		require.NoError(t, typed(Step{cli: cli}).Down(t.Context(), dead, out))
		assert.Contains(t, out.logs, "inline manifest already gone: its cluster does not answer")
	})

	t.Run("reports an unreachable cluster of the user's own kubeconfig", func(t *testing.T) {
		cli := newMockcli(t)
		cli.EXPECT().Delete(mock.Anything, mock.Anything).Return("", kubectlcmd.ErrClusterUnreachable)

		own := &plugin.DownRequest{Config: req.Config, Env: plugin.Env{Workspace: t.TempDir()}}
		require.ErrorIs(t, typed(Step{cli: cli}).Down(t.Context(), own, &capture{}), kubectlcmd.ErrClusterUnreachable)
	})
}

func TestEnsure(t *testing.T) {
	req := func() *plugin.UpRequest {
		return &plugin.UpRequest{
			Config: json.RawMessage(`{"kubeconfig":"/kc","context":"c","namespace":"ns","kustomize":"overlay","server_side":true,"keep":true}`),
			Env:    plugin.Env{ProjectDir: "/proj", Scope: plugin.ScopeSetup},
		}
	}
	spec := kubectlcmd.ApplySpec{
		Kubeconfig: "/kc", Context: "c", Namespace: "ns", Kustomize: "/proj/overlay", ServerSide: true,
	}

	t.Run("applies once and returns what Up returns", func(t *testing.T) {
		cli := newMockcli(t)
		cli.EXPECT().Apply(mock.Anything, spec).Return("", nil).Once()

		ensured, err := ensurer(t, Step{cli: cli}).Ensure(t.Context(), req(), &capture{})
		require.NoError(t, err)

		cli.EXPECT().Apply(mock.Anything, spec).Return("", nil).Once()
		up, err := typed(Step{cli: cli}).Up(t.Context(), req(), &capture{})
		require.NoError(t, err)
		assert.Equal(t, up, ensured)
	})

	t.Run("returns an apply failure and runs nothing else", func(t *testing.T) {
		cli := newMockcli(t)
		cli.EXPECT().Apply(mock.Anything, spec).Return("", errors.New("boom")).Once()

		res, err := ensurer(t, Step{cli: cli}).Ensure(t.Context(), req(), &capture{})
		require.ErrorContains(t, err, "kubectl: boom")
		assert.Nil(t, res)
	})

	t.Run("rejects an ambiguous source without calling kubectl", func(t *testing.T) {
		_, err := ensurer(t, Step{cli: newMockcli(t)}).Ensure(t.Context(), &plugin.UpRequest{
			Config: json.RawMessage(`{"kubeconfig":"/kc","manifest":"kind: Pod","path":"deploy.yaml"}`),
		}, &capture{})
		assert.ErrorIs(t, err, ErrSource)
	})
}

func TestExport(t *testing.T) {
	const with = `{"kubeconfig":"/kc","context":"c","namespace":"ns","kustomize":"overlay"}`

	t.Run("reports what Ensure reports without calling kubectl", func(t *testing.T) {
		applier := newMockcli(t)
		applier.EXPECT().Apply(mock.Anything, mock.Anything).Return("", nil).Once()
		ensured, err := ensurer(t, Step{cli: applier}).Ensure(t.Context(), &plugin.UpRequest{
			Config: json.RawMessage(with),
		}, &capture{})
		require.NoError(t, err)

		exported, err := typed(Step{cli: newMockcli(t)}).Export(t.Context(), &plugin.ExportRequest{
			Config: json.RawMessage(with),
		})
		require.NoError(t, err)
		assert.Equal(t, ensured.Outputs, exported.Out)
		assert.Equal(t, plugin.StringMap(map[string]string{
			"kubeconfig": "/kc", "context": "c", "namespace": "ns",
		}), exported.Out)
	})

	t.Run("rejects an ambiguous source without calling kubectl", func(t *testing.T) {
		_, err := typed(Step{cli: newMockcli(t)}).Export(t.Context(), &plugin.ExportRequest{
			Config: json.RawMessage(`{"kubeconfig":"/kc","manifest":"kind: Pod","path":"deploy.yaml"}`),
		})
		assert.ErrorIs(t, err, ErrSource)
	})
}

func TestInfo(t *testing.T) {
	t.Run("the SDK reports the optional parts the step has", func(t *testing.T) {
		self, err := os.Executable()
		require.NoError(t, err)
		client, err := launcher.Launch(t.Context(), pluginName, launcher.Spec{
			Cmd: self, Env: map[string]string{serveEnv: "1"}, Dir: t.TempDir(),
		})
		require.NoError(t, err)
		t.Cleanup(client.Close)

		info, err := client.Info(t.Context())
		require.NoError(t, err)
		st, ok := info.Step("kubectl")
		require.True(t, ok)
		assert.True(t, st.Ensure)
		assert.True(t, st.Down)
		assert.True(t, st.Export)
	})
}

// ensurer is the Ensure of s, as the SDK's typed adapter exposes it.
func ensurer(t *testing.T, s Step) plugin.Ensurer { //nolint:ireturn // the adapter is the SDK contract
	t.Helper()
	e, ok := plugin.Typed(schema, s).(plugin.Ensurer)
	require.True(t, ok)
	return e
}

// stepAll is every optional part the SDK's typed adapter offers, so a test
// can call it with a raw with block.
type stepAll interface {
	plugin.Step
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
