package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveSelector(t *testing.T) {
	cfg := &Config{
		Setup: map[string]Step{"db": {}, "shared": {}, "stack.api": {}},
		Env:   map[string]Step{"app": {}, "shared": {}, "stack.api": {}, "other.worker": {}, "setup.db": {}},
		groups: map[Scope]map[string]Group{
			ScopeSetup: {"stack": {Members: []string{"api"}}},
			ScopeEnv:   {"stack": {Members: []string{"api"}}, "other": {Members: []string{"worker"}}},
		},
	}
	tests := []struct {
		name     string
		selector string
		want     StepID
		wantErr  string
	}{
		{name: "qualified setup", selector: "setup.shared", want: StepID{ScopeSetup, "shared"}},
		{name: "qualified env", selector: "env.shared", want: StepID{ScopeEnv, "shared"}},
		{name: "bare setup", selector: "db", want: StepID{ScopeSetup, "db"}},
		{name: "bare env", selector: "app", want: StepID{ScopeEnv, "app"}},
		{name: "ambiguous", selector: "shared", wantErr: `matches setup.shared and env.shared`},
		{name: "missing", selector: "missing", wantErr: `no such step or group`},
		{name: "missing in specified scope", selector: "setup.app", wantErr: `no such step or group`},
		{name: "empty", selector: "", wantErr: `no such step or group`},
		{name: "empty qualified", selector: "env.", wantErr: `no such step or group`},
		{name: "qualified group", selector: "setup.stack", want: StepID{ScopeSetup, "stack"}},
		{name: "unique group", selector: "other", want: StepID{ScopeEnv, "other"}},
		{name: "ambiguous group", selector: "stack", wantErr: `matches setup.stack and env.stack`},
		{name: "qualified member", selector: "env.stack.api", want: StepID{ScopeEnv, "stack.api"}},
		{name: "scope prefix wins over member name", selector: "setup.db", want: StepID{ScopeSetup, "db"}},
		{name: "qualified member in scope-named group", selector: "env.setup.db", want: StepID{ScopeEnv, "setup.db"}},
		{name: "unique member", selector: "other.worker", want: StepID{ScopeEnv, "other.worker"}},
		{name: "ambiguous member", selector: "stack.api", wantErr: `matches setup.stack.api and env.stack.api`},
		{name: "bare member is not a step", selector: "worker", wantErr: `no such step or group`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cfg.ResolveSelector(tt.selector)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
