package engine

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/pki/ca"
	"github.com/kevin-env/kevin/internal/proxy"
	"github.com/kevin-env/kevin/internal/run/api"
	"github.com/kevin-env/kevin/internal/statedir"
)

func TestEgressView(t *testing.T) {
	t.Setenv(statedir.UserStateDirEnv, t.TempDir())
	t.Setenv(statedir.ProjectStateDirEnv, t.TempDir())
	authority, err := ca.NewManager("cwd", "", "egress-view", ca.Options{}).LoadOrGenerateIntermediate()
	require.NoError(t, err)
	p, err := proxy.New(authority, proxy.Options{Domain: "kevin.home", Allow: []string{"api.github.com"}, Deny: true})
	require.NoError(t, err)
	p.SetRoutes("env.web", []proxy.Route{{Host: "web.kevin.home", Upstream: "127.0.0.1:8080", Relay: "127.0.0.1:1080", TLS: true}})

	view := egressView{proxy: p}

	assert.Equal(t, []api.Route{{Host: "web.kevin.home", Upstream: "127.0.0.1:8080", Relay: "127.0.0.1:1080", TLS: true}}, view.Routes())
	policy := view.EgressPolicy()
	assert.Equal(t, []string{"api.github.com"}, policy.Allow)
	assert.Empty(t, policy.Wildcards)
	assert.True(t, policy.Deny)
}
