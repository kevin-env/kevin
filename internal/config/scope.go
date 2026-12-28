package config

import "fmt"

// Scope is the lifetime of a step.
type Scope uint8

// Scopes are the two lifetimes of the steps in an environment. One graph
// holds the steps of both.
const (
	// ScopeEnv holds the steps that kevin run brings up and removes on exit.
	ScopeEnv Scope = iota + 1

	// ScopeSetup holds the steps that persist across runs.
	ScopeSetup
)

// Valid reports whether s is one of the two scopes.
func (s Scope) Valid() bool {
	return s == ScopeEnv || s == ScopeSetup
}

// String returns "env" or "setup", the form used in kevin.cue, container
// labels, and messages.
func (s Scope) String() string {
	switch s {
	case ScopeEnv:
		return "env"
	case ScopeSetup:
		return "setup"
	default:
		return fmt.Sprintf("Scope(%d)", uint8(s))
	}
}

// MarshalText encodes s as "env" or "setup".
func (s Scope) MarshalText() ([]byte, error) {
	if !s.Valid() {
		return nil, fmt.Errorf("%w: %s", ErrUnknownScope, s)
	}
	return []byte(s.String()), nil
}

// UnmarshalText decodes "env" or "setup". Any other text is
// [ErrUnknownScope].
func (s *Scope) UnmarshalText(text []byte) error {
	for _, scope := range []Scope{ScopeSetup, ScopeEnv} {
		if string(text) == scope.String() {
			*s = scope
			return nil
		}
	}
	return fmt.Errorf("%w: %q", ErrUnknownScope, text)
}
