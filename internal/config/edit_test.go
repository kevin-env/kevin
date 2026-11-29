package config_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
)

var demoSnippet = []byte("plugins: {\n\tdemo: {\n\t\toci: \"ghcr.io/example/demo:v1.0.0\"\n\t}\n}")

func TestInsertPluginKeepsMode(t *testing.T) {
	dir := write(t, `project: "demo"`)
	path := filepath.Join(dir, "kevin.cue")
	require.NoError(t, os.Chmod(path, 0o640))

	require.NoError(t, config.InsertPlugin(dir, "", demoSnippet))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "kevin.cue", entries[0].Name())
}

func TestInsertPlugin(t *testing.T) {
	t.Run("inserts a new plugins block", func(t *testing.T) {
		dir := write(t, `project: "demo"`)
		require.NoError(t, config.InsertPlugin(dir, "", demoSnippet))

		data, err := os.ReadFile(filepath.Join(dir, "kevin.cue"))
		require.NoError(t, err)
		assert.Contains(t, string(data), `oci: "ghcr.io/example/demo:v1.0.0"`)

		f, err := config.Load(dir, "", nil)
		require.NoError(t, err)
		plugins, err := f.Plugins()
		require.NoError(t, err)
		assert.Contains(t, plugins, "demo")
	})

	t.Run("merges alongside an existing plugins block", func(t *testing.T) {
		dir := write(t, "project: \"demo\"\nplugins: other: cmd: \"/bin/true\"\n")
		require.NoError(t, config.InsertPlugin(dir, "", demoSnippet))

		f, err := config.Load(dir, "", nil)
		require.NoError(t, err)
		plugins, err := f.Plugins()
		require.NoError(t, err)
		assert.Contains(t, plugins, "demo")
		assert.Contains(t, plugins, "other")
	})

	t.Run("refuses to overwrite an already-declared plugin", func(t *testing.T) {
		dir := write(t, "project: \"demo\"\nplugins: demo: cmd: \"/bin/true\"\n")
		err := config.InsertPlugin(dir, "", demoSnippet)
		require.ErrorIs(t, err, config.ErrPluginAlreadyDeclared)
	})

	t.Run("refuses a package-mode CUE environment", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "kevin.cue"), []byte("package kevin\nproject: \"demo\"\n"), 0o600))
		err := config.InsertPlugin(dir, "", demoSnippet)
		require.ErrorIs(t, err, config.ErrUnsupportedEdit)
	})

	t.Run("preserves comments elsewhere in the file", func(t *testing.T) {
		dir := write(t, "// a helpful comment\nproject: \"demo\" // trailing note\n")
		require.NoError(t, config.InsertPlugin(dir, "", demoSnippet))

		data, err := os.ReadFile(filepath.Join(dir, "kevin.cue"))
		require.NoError(t, err)
		assert.Contains(t, string(data), "// a helpful comment")
		assert.Contains(t, string(data), "// trailing note")
	})

	t.Run("reports a missing environment file", func(t *testing.T) {
		err := config.InsertPlugin(t.TempDir(), "", demoSnippet)
		require.ErrorIs(t, err, config.ErrNotFound)
	})

	t.Run("writes the exact merged text and keeps the rest of the file", func(t *testing.T) {
		dir := write(t, "project: \"demo\"\n\n// declared by hand\nplugins: other: cmd: \"/bin/true\"\n")
		require.NoError(t, config.InsertPlugin(dir, "", demoSnippet))

		data, err := os.ReadFile(filepath.Join(dir, "kevin.cue"))
		require.NoError(t, err)
		want := listenBlockDefault + "project: \"demo\"\n\n// declared by hand\nplugins: {\n\tother: cmd: \"/bin/true\"\n\tdemo: {\n\t\toci: \"ghcr.io/example/demo:v1.0.0\"\n\t}\n}\n"
		assert.Equal(t, want, string(data))
	})

	t.Run("appends a plugins block after the existing fields", func(t *testing.T) {
		dir := write(t, "project: \"demo\"\n")
		require.NoError(t, config.InsertPlugin(dir, "", demoSnippet))

		data, err := os.ReadFile(filepath.Join(dir, "kevin.cue"))
		require.NoError(t, err)
		text := string(data)
		assert.Less(t, strings.Index(text, `project: "demo"`), strings.Index(text, "plugins:"))
		assert.Contains(t, text, "demo:")
	})

	t.Run("edits the named environment's file", func(t *testing.T) {
		dir := write(t, "project: \"demo\"\n")
		staging := filepath.Join(dir, "staging.kevin.cue")
		require.NoError(t, os.WriteFile(staging, []byte(listenBlockDefault+"project: \"staging\"\n"), 0o600))
		require.NoError(t, config.InsertPlugin(dir, "staging", demoSnippet))

		got, err := os.ReadFile(staging)
		require.NoError(t, err)
		assert.Contains(t, string(got), "demo:")
		unnamed, err := os.ReadFile(filepath.Join(dir, "kevin.cue"))
		require.NoError(t, err)
		assert.NotContains(t, string(unnamed), "demo:")
	})

	t.Run("leaves no temp file behind", func(t *testing.T) {
		dir := write(t, "project: \"demo\"\n")
		require.NoError(t, config.InsertPlugin(dir, "", demoSnippet))

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "kevin.cue", entries[0].Name())
	})

	t.Run("refuses a plugins value that is not a struct literal", func(t *testing.T) {
		src := "project: \"demo\"\nplugins: _\n"
		dir := write(t, src)
		before, err := os.ReadFile(filepath.Join(dir, "kevin.cue"))
		require.NoError(t, err)

		err = config.InsertPlugin(dir, "", demoSnippet)
		require.ErrorIs(t, err, config.ErrUnsupportedEdit)
		after, err := os.ReadFile(filepath.Join(dir, "kevin.cue"))
		require.NoError(t, err)
		assert.Equal(t, string(before), string(after))
	})

	t.Run("rejects a file that does not parse", func(t *testing.T) {
		dir := write(t, "project: \"demo\"\n")
		path := filepath.Join(dir, "kevin.cue")
		require.NoError(t, os.WriteFile(path, []byte("project: {{{\n"), 0o600))
		err := config.InsertPlugin(dir, "", demoSnippet)
		require.ErrorContains(t, err, "parse")
		got, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		assert.Equal(t, "project: {{{\n", string(got))
	})

	t.Run("rejects a merge that breaks the schema and writes nothing", func(t *testing.T) {
		dir := write(t, "project: \"demo\"\n")
		path := filepath.Join(dir, "kevin.cue")
		before, err := os.ReadFile(path)
		require.NoError(t, err)

		err = config.InsertPlugin(dir, "", []byte("plugins: {\n\tdemo: {\n\t\tbogus: 1\n\t}\n}"))
		require.ErrorIs(t, err, config.ErrInvalid)
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, string(before), string(after))
	})

	t.Run("rejects a malformed snippet", func(t *testing.T) {
		tests := []struct {
			name    string
			snippet string
			want    string
		}{
			{name: "syntax error", snippet: "plugins: {{{", want: "parse plugin snippet"},
			{name: "no field", snippet: "", want: "expected one top-level field, got 0"},
			{name: "two fields", snippet: "plugins: demo: cmd: \"a\"\nother: 1", want: "expected one top-level field, got 2"},
			{name: "not a field", snippet: "import \"strings\"", want: "expected a field, got"},
			{name: "embedding", snippet: "{demo: cmd: \"a\"}", want: "expected a field, got"},
			{name: "plugins is not a struct", snippet: "plugins: \"demo\"", want: "expected plugins: { <name>: {...} }"},
			{name: "two plugins", snippet: "plugins: {a: cmd: \"a\", b: cmd: \"b\"}", want: "expected plugins: { <name>: {...} }"},
			{name: "plugin entry is not a field", snippet: "plugins: {\"a\"}", want: "expected a field, got"},
			{name: "dynamic plugin name", snippet: "plugins: {(\"a\"): cmd: \"a\"}", want: "label is an expression"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				dir := write(t, "project: \"demo\"\n")
				path := filepath.Join(dir, "kevin.cue")
				before, err := os.ReadFile(path)
				require.NoError(t, err)

				err = config.InsertPlugin(dir, "", []byte(tt.snippet))
				require.ErrorContains(t, err, tt.want)
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, string(before), string(after))
			})
		}
	})

	t.Run("fails when the directory cannot be written", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("directory permissions are not enforced here")
		}
		dir := write(t, "project: \"demo\"\n")
		path := filepath.Join(dir, "kevin.cue")
		before, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(dir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		err = config.InsertPlugin(dir, "", demoSnippet)
		require.ErrorIs(t, err, os.ErrPermission)
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, string(before), string(after))
	})

	t.Run("fails when the file cannot be read", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("file permissions are not enforced here")
		}
		dir := write(t, "project: \"demo\"\n")
		path := filepath.Join(dir, "kevin.cue")
		require.NoError(t, os.Chmod(path, 0))
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

		err := config.InsertPlugin(dir, "", demoSnippet)
		require.ErrorIs(t, err, os.ErrPermission)
	})

	t.Run("reports an ambiguous environment file", func(t *testing.T) {
		dir := write(t, "project: \"demo\"\n")
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".kevin.cue"), []byte("project: \"x\"\n"), 0o600))
		err := config.InsertPlugin(dir, "", demoSnippet)
		require.ErrorIs(t, err, config.ErrAmbiguous)
	})
}
