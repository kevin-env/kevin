package cmd

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/run/runstate"
)

func TestPrintStatus(t *testing.T) {
	t.Run("no pidfile", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, printStatus(t.Context(), &buf, runstate.At(t.TempDir())))
		assert.Equal(t, "not running\n", buf.String())
	})

	t.Run("stale pidfile is cleared", func(t *testing.T) {
		state := runstate.At(t.TempDir())
		require.NoError(t, state.WritePID(deadPID(t)))

		var buf bytes.Buffer
		require.NoError(t, printStatus(t.Context(), &buf, state))
		assert.Equal(t, "not running (removed stale pid file)\n", buf.String())
		assert.Zero(t, state.PID())
	})

	t.Run("a live run prints its steps from the console", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/status", r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"project":"demo","network":"kevin-demo",` +
				`"steps":[{"scope":"env","name":"web","state":"ready"},` +
				`{"scope":"setup","name":"db","state":"ready"},` +
				`{"scope":"env","name":"db","state":"failed","message":"connect: refused"}]}`))
		}))
		t.Cleanup(srv.Close)

		state := runstate.At(t.TempDir())
		require.NoError(t, state.WritePID(os.Getpid()))
		require.NoError(t, state.WriteAddrs(runstate.Addrs{ConsoleAddr: strings.TrimPrefix(srv.URL, "http://")}))

		var buf bytes.Buffer
		require.NoError(t, printStatus(t.Context(), &buf, state))
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		rows := make([][]string, len(lines))
		for i, line := range lines {
			rows[i] = strings.Fields(line)
		}
		assert.Equal(t, [][]string{
			{"STEP", "STATE", "MESSAGE"},
			{"env.web", "ready"},
			{"setup.db", "ready"},
			{"env.db", "failed", "connect:", "refused"},
		}, rows)
	})

	t.Run("a live run whose console cannot be reached fails", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		addr := strings.TrimPrefix(srv.URL, "http://")
		srv.Close()

		state := runstate.At(t.TempDir())
		require.NoError(t, state.WritePID(os.Getpid()))
		require.NoError(t, state.WriteAddrs(runstate.Addrs{ConsoleAddr: addr}))

		var buf bytes.Buffer
		err := printStatus(t.Context(), &buf, state)

		require.ErrorContains(t, err, "cmd: status")
		assert.Empty(t, buf.String(), "no table may print when the console did not answer")
	})
}
