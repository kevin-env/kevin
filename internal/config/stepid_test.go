package config

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStepIDOrderAndDisplay(t *testing.T) {
	ids := []StepID{{ScopeEnv, "a"}, {ScopeSetup, "z"}, {ScopeEnv, "A"}, {ScopeSetup, "a"}}
	slices.SortFunc(ids, CompareStepID)
	assert.Equal(t, []StepID{{ScopeSetup, "a"}, {ScopeSetup, "z"}, {ScopeEnv, "A"}, {ScopeEnv, "a"}}, ids)
	assert.Equal(t, "setup.db", StepID{ScopeSetup, "db"}.String())
}

func TestResolveNeedID(t *testing.T) {
	cfg := &Config{
		Setup: map[string]Step{"db": {}},
		Env:   map[string]Step{"db": {}, "app": {}},
	}
	tests := []struct {
		name string
		from StepID
		need string
		want StepID
		ok   bool
	}{
		{"same scope", StepID{ScopeEnv, "app"}, "db", StepID{ScopeEnv, "db"}, true},
		{"env to setup", StepID{ScopeEnv, "app"}, "setup.db", StepID{ScopeSetup, "db"}, true},
		{"setup to env", StepID{ScopeSetup, "db"}, "setup.db", StepID{}, false},
		{"missing setup", StepID{ScopeEnv, "app"}, "setup.app", StepID{}, false},
		{"missing", StepID{ScopeEnv, "app"}, "nope", StepID{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := cfg.ResolveNeedID(tt.from, ParseNeed(tt.need))
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}
