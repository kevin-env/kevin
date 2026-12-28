package config

import (
	"fmt"
	"strings"
)

// ResolveSelector resolves a selector to a step or group identity. A selector
// may have a setup. or env. prefix; without one its name must be unique across
// scopes. Group members use their flattened group.member name. A leading setup.
// or env. always denotes a scope, so members of a group named setup or env
// require a scope prefix. It returns [ErrUnknownSelector] for a missing
// selector and [ErrAmbiguousSelector] for an ambiguous one.
func (c *Config) ResolveSelector(selector string) (StepID, error) {
	for _, scope := range []Scope{ScopeSetup, ScopeEnv} {
		if name, ok := strings.CutPrefix(selector, scope.String()+"."); ok {
			if c.hasSelectorName(scope, name) {
				return StepID{Scope: scope, Name: name}, nil
			}
			return StepID{}, fmt.Errorf("config: selector %q: %w", selector, ErrUnknownSelector)
		}
	}

	setup := c.hasSelectorName(ScopeSetup, selector)
	env := c.hasSelectorName(ScopeEnv, selector)
	if setup && env {
		return StepID{}, fmt.Errorf("config: selector %q %w: matches %s and %s", selector, ErrAmbiguousSelector,
			StepID{ScopeSetup, selector}, StepID{ScopeEnv, selector})
	}
	if setup {
		return StepID{ScopeSetup, selector}, nil
	}
	if env {
		return StepID{ScopeEnv, selector}, nil
	}
	return StepID{}, fmt.Errorf("config: selector %q: %w", selector, ErrUnknownSelector)
}

func (c *Config) hasSelectorName(scope Scope, name string) bool {
	if _, ok := c.Steps(scope)[name]; ok {
		return true
	}
	_, ok := c.Groups(scope)[name]
	return ok
}
