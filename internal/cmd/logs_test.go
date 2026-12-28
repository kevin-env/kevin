package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/run/runstate"
)

// syncBuffer is a bytes.Buffer safe for one writer goroutine and one
// reader goroutine polling String(), as a follow test needs.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func writeNDJSONLine(t *testing.T, path, step, text string) {
	t.Helper()
	line := `{"time":"2026-01-01T00:00:00Z","level":"INFO","msg":"` + text + `","step":"` + step + `","stream":"stdout"}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(line)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func TestPrintLogs(t *testing.T) {
	t.Run("prints every step's entries interleaved with no step name", func(t *testing.T) {
		logsPath := filepath.Join(t.TempDir(), "logs.ndjson")
		writeNDJSONLine(t, logsPath, "web", "starting")
		writeNDJSONLine(t, logsPath, "db", "ready")

		var buf bytes.Buffer
		require.NoError(t, printLogs(t.Context(), &buf, logsPath, runstate.At(t.TempDir()), config.StepID{}, false))
		out := buf.String()
		assert.Contains(t, out, "[stdout] starting")
		assert.Contains(t, out, "[stdout] ready")
	})

	t.Run("filters to one step", func(t *testing.T) {
		logsPath := filepath.Join(t.TempDir(), "logs.ndjson")
		writeNDJSONLine(t, logsPath, "web", "starting")
		writeNDJSONLine(t, logsPath, "db", "ready")

		var buf bytes.Buffer
		require.NoError(t, printLogs(t.Context(), &buf, logsPath, runstate.At(t.TempDir()), config.StepID{Name: "db"}, false))
		assert.NotContains(t, buf.String(), "starting")
		assert.Contains(t, buf.String(), "ready")
	})

	t.Run("a step name that never logged anything prints nothing, not an error", func(t *testing.T) {
		logsPath := filepath.Join(t.TempDir(), "logs.ndjson")
		writeNDJSONLine(t, logsPath, "web", "starting")

		var buf bytes.Buffer
		require.NoError(t, printLogs(t.Context(), &buf, logsPath, runstate.At(t.TempDir()), config.StepID{Name: "ghost"}, false))
		assert.Empty(t, buf.String())
	})

	t.Run("errors clearly when no run has ever logged here", func(t *testing.T) {
		var buf bytes.Buffer
		err := printLogs(t.Context(), &buf, filepath.Join(t.TempDir(), "logs.ndjson"), runstate.At(t.TempDir()), config.StepID{}, false)
		require.Error(t, err)
	})

	t.Run("without --follow, returns immediately after one read", func(t *testing.T) {
		dir := t.TempDir()
		logsPath := filepath.Join(dir, "logs.ndjson")
		writeNDJSONLine(t, logsPath, "web", "starting")

		start := time.Now()
		var buf bytes.Buffer
		require.NoError(t, printLogs(t.Context(), &buf, logsPath, runstate.At(t.TempDir()), config.StepID{}, false))
		assert.Less(t, time.Since(start), logsPollInterval, "a non-follow read must not wait for a poll interval")
		assert.Contains(t, buf.String(), "starting")
	})

	t.Run("--follow picks up a line appended after it started, then stops once the run is gone", func(t *testing.T) {
		old := logsPollInterval
		logsPollInterval = 10 * time.Millisecond
		t.Cleanup(func() { logsPollInterval = old })

		dir := t.TempDir()
		logsPath := filepath.Join(dir, "logs.ndjson")
		writeNDJSONLine(t, logsPath, "web", "first")

		state := runstate.At(t.TempDir())
		require.NoError(t, state.WritePID(os.Getpid()))

		var buf syncBuffer
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- printLogs(ctx, &buf, logsPath, state, config.StepID{}, true) }()

		require.Eventually(t, func() bool { return strings.Contains(buf.String(), "first") }, time.Second, 10*time.Millisecond)

		writeNDJSONLine(t, logsPath, "web", "second")
		require.Eventually(t, func() bool { return strings.Contains(buf.String(), "second") }, time.Second, 10*time.Millisecond)

		// Simulate the run stopping: no more pidfile, so the next poll exits
		// the loop on its own rather than needing ctx canceled.
		state.Remove()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("printLogs did not stop after the run went away")
		}
	})
}

func writeScopedLine(t *testing.T, path string, id config.StepID, text string) {
	t.Helper()
	line := `{"time":"2026-01-01T00:00:00Z","level":"INFO","msg":"` + text + `","scope":"` + id.Scope.String() +
		`","step":"` + id.Name + `","stream":"stdout"}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(line)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func TestLogStep(t *testing.T) {
	setup := config.StepID{Scope: config.ScopeSetup, Name: "web"}
	env := config.StepID{Scope: config.ScopeEnv, Name: "web"}
	both := &config.Config{Setup: map[string]config.Step{"web": {}}, Env: map[string]config.Step{"web": {}, "api": {}}}
	const ambiguous = `config: selector "web" is ambiguous: matches setup.web and env.web`

	tests := []struct {
		name     string
		declared *config.Config
		logged   []config.StepID
		selector string
		want     config.StepID
		wantErr  string
	}{
		{name: "bare declared name", declared: both, selector: "api", want: config.StepID{Scope: config.ScopeEnv, Name: "api"}},
		{name: "scoped selector", declared: both, selector: "setup.web", want: setup},
		{name: "bare name both scopes declare", declared: both, selector: "web", wantErr: ambiguous},
		{name: "bare name both scopes logged, no file", logged: []config.StepID{setup, env}, selector: "web", wantErr: ambiguous},
		{name: "bare name one scope logged, no file", logged: []config.StepID{env}, selector: "web", want: env},
		{name: "step gone from the file", declared: &config.Config{}, logged: []config.StepID{env}, selector: "web", want: env},
		{name: "unknown bare name", declared: both, selector: "ghost", want: config.StepID{Name: "ghost"}},
		{name: "unknown scoped selector", selector: "setup.ghost", want: config.StepID{Scope: config.ScopeSetup, Name: "ghost"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "logs.ndjson")
			for _, id := range tt.logged {
				writeScopedLine(t, path, id, "line")
			}
			got, err := logStep(tt.declared, path, tt.selector)
			if tt.wantErr != "" {
				require.ErrorIs(t, err, config.ErrAmbiguousSelector)
				assert.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestLogsCommand(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kevin.cue"), []byte(`project: "demo"
proxy: {listen: "127.0.0.1:18080", gateway_port: 18081, egress: deny: true}
console: listen: "127.0.0.1:18082"
setup: web: uses: "builtin:exec"
env: web: uses: "builtin:exec"
`), 0o600))

	err := Run(t.Context(), []string{"-C", dir, "logs", "web"})

	require.ErrorIs(t, err, config.ErrAmbiguousSelector)
	assert.EqualError(t, err, `cmd: logs: config: selector "web" is ambiguous: matches setup.web and env.web`)
}
