package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScope(t *testing.T) {
	t.Run("Valid is true only for the two scopes", func(t *testing.T) {
		assert.True(t, ScopeEnv.Valid())
		assert.True(t, ScopeSetup.Valid())
		assert.False(t, Scope(0).Valid())
		assert.False(t, Scope(3).Valid())
	})

	t.Run("String names each scope", func(t *testing.T) {
		assert.Equal(t, "env", ScopeEnv.String())
		assert.Equal(t, "setup", ScopeSetup.String())
	})

	t.Run("String formats an invalid scope by value", func(t *testing.T) {
		assert.Equal(t, "Scope(0)", Scope(0).String())
		assert.Equal(t, "Scope(9)", Scope(9).String())
	})
}

func TestScopeText(t *testing.T) {
	t.Run("round trips both scopes", func(t *testing.T) {
		for _, scope := range []Scope{ScopeSetup, ScopeEnv} {
			text, err := scope.MarshalText()
			require.NoError(t, err)
			var got Scope
			require.NoError(t, got.UnmarshalText(text))
			assert.Equal(t, scope, got)
		}
	})

	t.Run("rejects anything else", func(t *testing.T) {
		var got Scope
		require.ErrorIs(t, got.UnmarshalText([]byte("db")), ErrUnknownScope)
		_, err := Scope(0).MarshalText()
		require.ErrorIs(t, err, ErrUnknownScope)
	})
}
