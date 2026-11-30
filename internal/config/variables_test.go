package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
)

func TestResolveVariables(t *testing.T) {
	t.Run("a default is used when nothing external supplies a value", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{
			"region": {Default: []byte(`"us-east-1"`)},
		}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{}))
		assert.Equal(t, map[string]any{"region": "us-east-1"}, cfg.VariableValues)
	})

	t.Run("a file value overrides the default", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "vars.env")
		require.NoError(t, os.WriteFile(path, []byte("region=us-west-2\n"), 0o600))

		cfg := &config.Config{Variables: map[string]config.Variable{
			"region": {Default: []byte(`"us-east-1"`)},
		}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{File: path}))
		assert.Equal(t, "us-west-2", cfg.VariableValues["region"])
	})

	t.Run("an env var overrides the file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "vars.env")
		require.NoError(t, os.WriteFile(path, []byte("region=us-west-2\n"), 0o600))
		t.Setenv("KEVIN_VAR_REGION", "eu-west-1")

		cfg := &config.Config{Variables: map[string]config.Variable{"region": {}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{File: path}))
		assert.Equal(t, "eu-west-1", cfg.VariableValues["region"])
	})

	t.Run("a --var entry overrides the env var", func(t *testing.T) {
		t.Setenv("KEVIN_VAR_REGION", "eu-west-1")

		cfg := &config.Config{Variables: map[string]config.Variable{"region": {}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{Set: []string{"region=ap-south-1"}}))
		assert.Equal(t, "ap-south-1", cfg.VariableValues["region"])
	})

	t.Run("a required variable with no source anywhere errors", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"region": {}}}
		err := cfg.ResolveVariables(config.VariableInputs{})
		require.ErrorIs(t, err, config.ErrRequiredVariable)
		assert.Contains(t, err.Error(), "region")
	})

	t.Run("a malformed --var entry errors", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"region": {Default: []byte(`"x"`)}}}
		err := cfg.ResolveVariables(config.VariableInputs{Set: []string{"region"}})
		require.ErrorIs(t, err, config.ErrMalformedVariable)
	})

	t.Run("an unknown file or --var key is ignored, not an error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "vars.env")
		require.NoError(t, os.WriteFile(path, []byte("unrelated=1\n"), 0o600))

		cfg := &config.Config{Variables: map[string]config.Variable{"region": {Default: []byte(`"us-east-1"`)}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{File: path, Set: []string{"also_unrelated=2"}}))
		assert.Equal(t, map[string]any{"region": "us-east-1"}, cfg.VariableValues)
	})

	t.Run("no declared variables reports an empty, non-nil result", func(t *testing.T) {
		cfg := &config.Config{}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{}))
		assert.Empty(t, cfg.VariableValues)
	})

	t.Run("a --var value is parsed as the declared int type", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"replicas": {Type: []byte("int")}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{Set: []string{"replicas=3"}}))
		assert.Equal(t, int64(3), cfg.VariableValues["replicas"])
	})

	t.Run("a --var value is parsed as the declared bool type", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"strict": {Type: []byte("bool")}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{Set: []string{"strict=true"}}))
		assert.Equal(t, true, cfg.VariableValues["strict"])
	})

	t.Run("a --var value is parsed as the declared list type", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"tags": {Type: []byte("[...string]")}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{Set: []string{`tags=["a","b"]`}}))
		assert.Equal(t, []any{"a", "b"}, cfg.VariableValues["tags"])
	})

	t.Run("an int default is used verbatim, not through JSON's float64", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"replicas": {Type: []byte("int"), Default: []byte("3")}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{}))
		assert.Equal(t, int64(3), cfg.VariableValues["replicas"])
	})

	t.Run("a value outside a declared range errors", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"replicas": {Type: []byte("int & >=1 & <=10")}}}
		err := cfg.ResolveVariables(config.VariableInputs{Set: []string{"replicas=20"}})
		require.ErrorIs(t, err, config.ErrVariableValue)
		assert.Contains(t, err.Error(), "replicas")
	})

	t.Run("a value outside a declared enum errors", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"env": {Type: []byte(`"prod" | "staging" | "dev"`)}}}
		err := cfg.ResolveVariables(config.VariableInputs{Set: []string{"env=qa"}})
		require.ErrorIs(t, err, config.ErrVariableValue)
	})

	t.Run("a value inside a declared enum succeeds", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"env": {Type: []byte(`"prod" | "staging" | "dev"`)}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{Set: []string{"env=staging"}}))
		assert.Equal(t, "staging", cfg.VariableValues["env"])
	})
}

func TestVariableTypes(t *testing.T) {
	t.Run("a --var value is parsed as the declared float type", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"ratio": {Type: []byte("float")}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{Set: []string{"ratio=0.5"}}))
		assert.InDelta(t, 0.5, cfg.VariableValues["ratio"], 0)
	})

	t.Run("a number type keeps a whole value as an int and a fraction as a float", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"n": {Type: []byte("number")}, "m": {Type: []byte("number")}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{Set: []string{"n=2", "m=2.5"}}))
		assert.Equal(t, int64(2), cfg.VariableValues["n"])
		assert.InDelta(t, 2.5, cfg.VariableValues["m"], 0)
	})

	t.Run("a --var value is parsed as the declared object type", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"limits": {Type: []byte("{cpu: int, mem: string}")}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{Set: []string{`limits={cpu: 2, mem: "1g"}`}}))
		assert.Equal(t, map[string]any{"cpu": int64(2), "mem": "1g"}, cfg.VariableValues["limits"])
	})

	t.Run("an object value missing a required field errors", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"limits": {Type: []byte("{cpu: int, mem: string}")}}}
		err := cfg.ResolveVariables(config.VariableInputs{Set: []string{"limits={cpu: 2}"}})
		require.ErrorIs(t, err, config.ErrVariableValue)
	})

	t.Run("a null value is decoded to nil", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"opt": {Type: []byte("null")}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{Set: []string{"opt=null"}}))
		assert.Contains(t, cfg.VariableValues, "opt")
		assert.Nil(t, cfg.VariableValues["opt"])
	})

	t.Run("a non-string type reads its value from an env var", func(t *testing.T) {
		t.Setenv("KEVIN_VAR_REPLICAS", "4")
		cfg := &config.Config{Variables: map[string]config.Variable{"replicas": {Type: []byte("int")}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{}))
		assert.Equal(t, int64(4), cfg.VariableValues["replicas"])
	})

	t.Run("a non-string type reads its value from a var file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "vars.env")
		require.NoError(t, os.WriteFile(path, []byte("strict=true\ntags=[\"a\"]\n"), 0o600))
		cfg := &config.Config{Variables: map[string]config.Variable{
			"strict": {Type: []byte("bool")},
			"tags":   {Type: []byte("[...string]")},
		}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{File: path}))
		assert.Equal(t, true, cfg.VariableValues["strict"])
		assert.Equal(t, []any{"a"}, cfg.VariableValues["tags"])
	})

	t.Run("a value of the wrong kind errors", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"replicas": {Type: []byte("int")}}}
		err := cfg.ResolveVariables(config.VariableInputs{Set: []string{"replicas=true"}})
		require.ErrorIs(t, err, config.ErrVariableValue)
		assert.Contains(t, err.Error(), "replicas")
	})

	t.Run("a non-string value that is not valid CUE errors with the variable name", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"replicas": {Type: []byte("int")}}}
		err := cfg.ResolveVariables(config.VariableInputs{Set: []string{"replicas=[1,"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "variables.replicas")
	})

	t.Run("a non-concrete value errors", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"replicas": {Type: []byte("int")}}}
		err := cfg.ResolveVariables(config.VariableInputs{Set: []string{"replicas=int"}})
		require.ErrorIs(t, err, config.ErrVariableValue)
	})

	t.Run("an int too large for int64 errors", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"big": {Type: []byte("int")}}}
		err := cfg.ResolveVariables(config.VariableInputs{Set: []string{"big=99999999999999999999"}})
		require.ErrorIs(t, err, config.ErrVariableValue)
		assert.Contains(t, err.Error(), "variables.big")
	})

	t.Run("a type that is not valid CUE errors with the variable's type path", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"x": {Type: []byte("int &"), Default: []byte("1")}}}
		err := cfg.ResolveVariables(config.VariableInputs{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "variables.x.type")
	})

	t.Run("a default that is not valid CUE errors", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"x": {Default: []byte(`"unterminated`)}}}
		err := cfg.ResolveVariables(config.VariableInputs{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "variables.x")
	})

	t.Run("a missing var file errors", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"region": {Default: []byte(`"x"`)}}}
		err := cfg.ResolveVariables(config.VariableInputs{File: filepath.Join(t.TempDir(), "absent.env")})
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("a malformed var file line errors", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "vars.env")
		require.NoError(t, os.WriteFile(path, []byte("noequals\n"), 0o600))
		cfg := &config.Config{Variables: map[string]config.Variable{"region": {Default: []byte(`"x"`)}}}
		err := cfg.ResolveVariables(config.VariableInputs{File: path})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "line 1")
	})

	t.Run("a plain string type still takes a --var value literally, unquoted", func(t *testing.T) {
		cfg := &config.Config{Variables: map[string]config.Variable{"region": {}}}
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{Set: []string{"region=us-east-1"}}))
		assert.Equal(t, "us-east-1", cfg.VariableValues["region"])
	})
}

func TestVariableMarshaling(t *testing.T) {
	const typed = `
project: "demo"
plugins: echo: cmd: "echo"
variables: {
	replicas: {type: int & >=1 & <=10, default: 3}
	token: {type: =~"^t-", default: "t-1", sensitive: true}
	region: {default: "us-east-1"}
}
env: a: uses: "echo:echo"
commands: hello: run: ["echo", "hi"]
`

	t.Run("Config keeps each variable's type source and its other fields", func(t *testing.T) {
		f := load(t, typed)
		require.NoError(t, f.Validate(offers("echo", "echo")))

		cfg, err := f.Config()
		require.NoError(t, err)
		assert.Contains(t, string(cfg.Variables["replicas"].Type), ">=1 & <=10")
		assert.Contains(t, string(cfg.Variables["token"].Type), "t-")
		assert.JSONEq(t, `"t-1"`, string(cfg.Variables["token"].Default))
		assert.True(t, cfg.Variables["token"].Sensitive)
		assert.Empty(t, cfg.Variables["region"].Type)
		assert.Contains(t, cfg.Commands, "hello")

		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{Set: []string{"replicas=7"}}))
		assert.Equal(t, int64(7), cfg.VariableValues["replicas"])
		assert.Equal(t, "t-1", cfg.VariableValues["token"])

		err = cfg.ResolveVariables(config.VariableInputs{Set: []string{"replicas=20"}})
		require.ErrorIs(t, err, config.ErrVariableValue)
	})

	t.Run("an object type survives as the source of its constraint", func(t *testing.T) {
		f := load(t, `
plugins: echo: cmd: "echo"
variables: limits: {type: {cpu: int, mem: string}, default: {cpu: 1, mem: "1g"}}
env: a: uses: "echo:echo"
`)
		require.NoError(t, f.Validate(offers("echo", "echo")))
		cfg, err := f.Config()
		require.NoError(t, err)
		assert.Contains(t, string(cfg.Variables["limits"].Type), "cpu: int")
		require.NoError(t, cfg.ResolveVariables(config.VariableInputs{}))
		assert.Equal(t, map[string]any{"cpu": int64(1), "mem": "1g"}, cfg.VariableValues["limits"])
	})

	t.Run("declared types survive Config", func(t *testing.T) {
		tests := []struct {
			name   string
			defs   string
			typ    string
			def    string
			set    string
			want   any
			badSet string
		}{
			{name: "string list", typ: "[...string]", def: `["a"]`, set: `["x","y"]`, want: []any{"x", "y"}, badSet: `[1]`},
			{name: "int list", typ: "[...int]", def: `[1]`, set: `[2,3]`, want: []any{int64(2), int64(3)}, badSet: `["a"]`},
			{name: "open struct", typ: "{\n\tcpu: int\n\t...\n}", def: `{cpu: 1}`, set: `{cpu: 2, extra: "x"}`, want: map[string]any{"cpu": int64(2), "extra": "x"}, badSet: `{cpu: "a"}`},
			{name: "list or string", typ: "[...string] | string", def: `"a"`, set: `["x"]`, want: []any{"x"}, badSet: `[1]`},
			{name: "closed list", typ: "[string]", def: `["a"]`, set: `["x"]`, want: []any{"x"}, badSet: `["x","y"]`},
			{name: "closed struct", typ: "close({\n\tcpu: int\n})", def: `{cpu: 1}`, set: `{cpu: 2}`, want: map[string]any{"cpu": int64(2)}, badSet: `{cpu: 2, extra: 1}`},
			{name: "bounded int", typ: "int & >=1 & <=10", def: `3`, set: `7`, want: int64(7), badSet: `20`},
			{name: "definition", defs: "#Def: int & >=1 & <=10\n", typ: "#Def", def: `3`, set: `7`, want: int64(7), badSet: `20`},
			{name: "definition list", defs: "#Def: int & >=1 & <=10\n", typ: "[...#Def]", def: `[3]`, set: `[7]`, want: []any{int64(7)}, badSet: `[20]`},
			{name: "closed definition", defs: "#Def: {cpu: int}\n", typ: "#Def", def: `{cpu: 1}`, set: `{cpu: 2}`, want: map[string]any{"cpu": int64(2)}, badSet: `{cpu: 2, extra: 1}`},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				f := load(t, tt.defs+"plugins: echo: cmd: \"echo\"\nvariables: v: {type: "+tt.typ+", default: "+tt.def+"}\nenv: a: uses: \"echo:echo\"\n")
				require.NoError(t, f.Validate(offers("echo", "echo")))
				cfg, err := f.Config()
				require.NoError(t, err)

				require.NoError(t, cfg.ResolveVariables(config.VariableInputs{}))
				assert.NotNil(t, cfg.VariableValues["v"])
				require.NoError(t, cfg.ResolveVariables(config.VariableInputs{Set: []string{"v=" + tt.set}}))
				assert.Equal(t, tt.want, cfg.VariableValues["v"])

				err = cfg.ResolveVariables(config.VariableInputs{Set: []string{"v=" + tt.badSet}})
				require.ErrorIs(t, err, config.ErrVariableValue)
			})
		}
	})

	t.Run("a typed variable with a non-concrete default fails Config as invalid", func(t *testing.T) {
		f := load(t, `
plugins: echo: cmd: "echo"
variables: replicas: {type: int, default: int}
env: a: uses: "echo:echo"
`)
		_, err := f.Config()
		require.ErrorIs(t, err, config.ErrInvalid)
		assert.Contains(t, err.Error(), "variables.replicas.default")
	})

	t.Run("a non-concrete field outside variables fails Config as invalid", func(t *testing.T) {
		f := load(t, `
plugins: echo: cmd: "echo"
variables: replicas: {type: int, default: 3}
env: a: {uses: "echo:echo", with: x: string}
`)
		_, err := f.Config()
		require.ErrorIs(t, err, config.ErrInvalid)
		assert.Contains(t, err.Error(), "env.a.with.x")
	})

	t.Run("a non-concrete field fails Config when no variable declares a type", func(t *testing.T) {
		f := load(t, `
plugins: echo: cmd: "echo"
variables: region: default: "x"
env: a: {uses: "echo:echo", with: x: string}
`)
		_, err := f.Config()
		require.ErrorIs(t, err, config.ErrInvalid)
		assert.Contains(t, err.Error(), "env.a.with.x")
	})

	t.Run("a non-concrete field fails Config with no variables block", func(t *testing.T) {
		f := load(t, `
plugins: echo: cmd: "echo"
env: a: {uses: "echo:echo", with: x: string}
`)
		_, err := f.Config()
		require.ErrorIs(t, err, config.ErrInvalid)
		assert.Contains(t, err.Error(), "env.a.with.x")
	})

	t.Run("sensitive survives alongside typed variables", func(t *testing.T) {
		f := load(t, typed)
		cfg, err := f.Config()
		require.NoError(t, err)
		assert.Equal(t, map[string]bool{"token": true}, cfg.SensitiveVariables())
	})
}

func TestDeferredMarkers(t *testing.T) {
	tests := []struct {
		name    string
		schema  string
		with    string
		wantErr error
	}{
		{
			name:   "a bare marker inside a nested struct defers its type",
			schema: `#Config: {limits: {cpu: int}}`,
			with:   `limits: cpu: "${vars.cpu}"`,
		},
		{
			name:   "a bare marker inside a list defers its type",
			schema: `#Config: {ports: [...int]}`,
			with:   `ports: ["${vars.p}", 8080]`,
		},
		{
			name:   "a list of structs with a bare marker defers its type",
			schema: `#Config: {mounts: [...{size: int, name: string}]}`,
			with:   `mounts: [{size: "${vars.size}", name: "data"}]`,
		},
		{
			name:   "a literal string beside a marker is still checked",
			schema: `#Config: {name: string, replicas: int}`,
			with:   `{name: "web", replicas: "${vars.n}"}`,
		},
		{
			name:   "non-string literals beside a marker are checked",
			schema: `#Config: {replicas: int, debug: bool, ratio: float, off: null}`,
			with:   `{replicas: "${vars.n}", debug: true, ratio: 1.5, off: null}`,
		},
		{
			name:    "a wrong literal in a list beside a marker is a conflict",
			schema:  `#Config: {ports: [...int]}`,
			with:    `ports: ["${vars.p}", "http"]`,
			wantErr: config.ErrInvalid,
		},
		{
			name:    "a missing required field in a nested struct is not concrete",
			schema:  `#Config: {limits: {cpu: int, mem: string}, n: int}`,
			with:    `{limits: cpu: "${vars.cpu}", n: "${vars.n}"}`,
			wantErr: config.ErrInvalid,
		},
		{
			name:    "a list element made only of markers still requires its other fields",
			schema:  `#Config: {mounts: [...{size: int, name: string}]}`,
			with:    `mounts: [{size: "${vars.size}"}]`,
			wantErr: config.ErrInvalid,
		},
		{
			name:   "a list element made only of markers passes when nothing else is required",
			schema: `#Config: {mounts: [...{size: int}]}`,
			with:   `mounts: [{size: "${vars.size}"}]`,
		},
		{
			name:    "a later marker-only list element is validated after a literal one",
			schema:  `#Config: {mounts: [...{size: int, name: string}]}`,
			with:    `mounts: [{size: 1, name: "a"}, {size: "${vars.size}"}]`,
			wantErr: config.ErrInvalid,
		},
		{
			name:    "a marker-only element of a list of lists requires its other fields",
			schema:  `#Config: {grid: [...[...{size: int, name: string}]]}`,
			with:    `grid: [[{size: "${vars.size}"}]]`,
			wantErr: config.ErrInvalid,
		},
		{
			name:    "a marker-only element with a nested struct requires its other fields",
			schema:  `#Config: {mounts: [...{limits: {cpu: int, mem: string}}]}`,
			with:    `mounts: [{limits: cpu: "${vars.cpu}"}]`,
			wantErr: config.ErrInvalid,
		},
		{
			name:   "a marker-only element with a nested struct passes when complete",
			schema: `#Config: {mounts: [...{limits: {cpu: int, mem: string}}]}`,
			with:   `mounts: [{limits: {cpu: "${vars.cpu}", mem: "1g"}}]`,
		},
		{
			name:    "a wrong literal beside a marker in a marker-only element is a conflict",
			schema:  `#Config: {mounts: [...{size: int, name: string}]}`,
			with:    `mounts: [{size: "${vars.size}", name: 3}]`,
			wantErr: config.ErrInvalid,
		},
		{
			name:    "a marker in a field the schema does not define is rejected",
			schema:  `#Config: {size: int}`,
			with:    `{size: 1, extra: "${vars.n}"}`,
			wantErr: config.ErrInvalid,
		},
		{
			name:    "an optional struct holding only markers requires its other fields",
			schema:  `#Config: {d?: {a: int, b: string}}`,
			with:    `d: a: "${vars.n}"`,
			wantErr: config.ErrInvalid,
		},
		{
			name:   "a whole list element that is a marker defers its type",
			schema: `#Config: {mounts: [...{size: int}]}`,
			with:   `mounts: ["${vars.n}"]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := load(t, `
plugins: echo: cmd: "echo"
variables: {
	cpu: {type: int, default: 1}
	p: {type: int, default: 1}
	size: {type: int, default: 1}
	n: {type: int, default: 1}
}
env: a: {uses: "echo:echo", with: {`+tt.with+`}}
`)
			err := f.Validate(map[string]config.PluginSchemas{
				"echo": {Steps: map[string][]byte{"echo": []byte(tt.schema)}},
			})
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Contains(t, err.Error(), "env.a.with")
				return
			}
			require.NoError(t, err)
		})
	}

	t.Run("a bare marker in a plugin config block defers its type", func(t *testing.T) {
		f := load(t, `
plugins: echo: {cmd: "echo", config: {limits: cpu: "${vars.cpu}", ports: ["${vars.cpu}"]}}
variables: cpu: {type: int, default: 1}
env: a: uses: "echo:echo"
`)
		require.NoError(t, f.Validate(map[string]config.PluginSchemas{"echo": {
			Steps:  map[string][]byte{"echo": nil},
			Config: []byte(`#Config: {limits: {cpu: int}, ports: [...int]}`),
		}}))
	})

	t.Run("a marker-only list element in a plugin config block requires its other fields", func(t *testing.T) {
		f := load(t, `
plugins: echo: {cmd: "echo", config: mounts: [{size: "${vars.cpu}"}]}
variables: cpu: {type: int, default: 1}
env: a: uses: "echo:echo"
`)
		err := f.Validate(map[string]config.PluginSchemas{"echo": {
			Steps:  map[string][]byte{"echo": nil},
			Config: []byte(`#Config: {mounts: [...{size: int, name: string}]}`),
		}})
		require.ErrorIs(t, err, config.ErrInvalid)
	})
}

func TestSensitiveVariables(t *testing.T) {
	cfg := &config.Config{Variables: map[string]config.Variable{
		"region":  {Default: []byte(`"us-east-1"`)},
		"api_key": {Sensitive: true},
	}}
	assert.Equal(t, map[string]bool{"api_key": true}, cfg.SensitiveVariables())
}
