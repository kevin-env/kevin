package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/run/api"
	"github.com/kevin-env/kevin/internal/run/runstate"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/ui/console"
)

func TestRerunStep(t *testing.T) {
	// consoleStub answers POST /api/rerun with code and body, and checks the
	// request it received against want.
	consoleStub := func(t *testing.T, want api.RerunRequest, code int, body string) runstate.State {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, api.RerunPath, r.URL.Path)
			var got api.RerunRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
			assert.Equal(t, want, got)
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)

		state := runstate.At(t.TempDir())
		require.NoError(t, state.WritePID(os.Getpid()))
		require.NoError(t, state.WriteAddrs(runstate.Addrs{ConsoleAddr: strings.TrimPrefix(srv.URL, "http://")}))
		return state
	}
	request := api.RerunRequest{Step: "web", Cascade: true}

	t.Run("prints each step that changed", func(t *testing.T) {
		state := consoleStub(t, request, http.StatusOK,
			`{"step":"web","changed":[{"scope":"env","name":"web","state":"ready"},`+
				`{"scope":"setup","name":"db","state":"ready","message":"back"}]}`)

		var buf bytes.Buffer
		require.NoError(t, rerunStep(t.Context(), &buf, state, "web", true))
		assert.Equal(t, "env.web ready\nsetup.db ready: back\n", buf.String())
	})

	t.Run("fails when the console is unavailable", func(t *testing.T) {
		state := consoleStub(t, request, http.StatusServiceUnavailable, "")

		err := rerunStep(t.Context(), &bytes.Buffer{}, state, "web", true)
		require.ErrorContains(t, err, "console returned 503")
	})

	t.Run("fails when the target ends failed", func(t *testing.T) {
		state := consoleStub(t, request, http.StatusOK,
			`{"step":"web","failed":true,"changed":[{"scope":"env","name":"web","state":"failed","message":"boom"}]}`)

		var buf bytes.Buffer
		err := rerunStep(t.Context(), &buf, state, "web", true)
		require.ErrorIs(t, err, ErrRerunFailed)
		assert.Equal(t, "env.web failed: boom\n", buf.String())
	})

	t.Run("names the step the console reports as busy", func(t *testing.T) {
		state := consoleStub(t, request, http.StatusConflict, "env.db: session: step is already running")

		err := rerunStep(t.Context(), &bytes.Buffer{}, state, "web", true)
		require.EqualError(t, err, "cmd: rerun: env.db: session: step is already running")
	})

	t.Run("fails at once on a busy step with no reason", func(t *testing.T) {
		state := consoleStub(t, request, http.StatusConflict, "")

		err := rerunStep(t.Context(), &bytes.Buffer{}, state, "web", true)
		require.ErrorContains(t, err, `step "web" is busy`)
	})

	t.Run("fails on an unknown step", func(t *testing.T) {
		state := consoleStub(t, request, http.StatusNotFound, "")

		err := rerunStep(t.Context(), &bytes.Buffer{}, state, "web", true)
		require.ErrorContains(t, err, `no step named "web"`)
	})

	t.Run("fails on a name both scopes use", func(t *testing.T) {
		cfg := &config.Config{Setup: map[string]config.Step{"web": {}}, Env: map[string]config.Step{"web": {}}}
		srv := httptest.NewServer(console.New(console.Config{
			Store: session.NewStore(),
			Rerun: func(_ context.Context, req api.RerunRequest) (api.RerunResult, error) {
				_, err := cfg.ResolveSelector(req.Step)
				return api.RerunResult{}, err
			},
		}).Handler())
		t.Cleanup(srv.Close)
		state := runstate.At(t.TempDir())
		require.NoError(t, state.WritePID(os.Getpid()))
		require.NoError(t, state.WriteAddrs(runstate.Addrs{ConsoleAddr: strings.TrimPrefix(srv.URL, "http://")}))

		err := rerunStep(t.Context(), &bytes.Buffer{}, state, "web", false)

		require.ErrorContains(t, err, `config: selector "web" is ambiguous: matches setup.web and env.web`)
	})

	t.Run("no pidfile", func(t *testing.T) {
		err := rerunStep(t.Context(), &bytes.Buffer{}, runstate.At(t.TempDir()), "web", false)
		require.ErrorIs(t, err, runstate.ErrNotRunning)
	})

	t.Run("stale pidfile", func(t *testing.T) {
		state := runstate.At(t.TempDir())
		require.NoError(t, state.WritePID(deadPID(t)))

		err := rerunStep(t.Context(), &bytes.Buffer{}, state, "web", false)
		require.ErrorIs(t, err, runstate.ErrStaleRun)
	})
}
