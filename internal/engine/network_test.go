package engine

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/container"
)

// networkRecorder is a networkPreparer double that records each create and
// fails one whose IPv6 field matches failIPv6.
type networkRecorder struct {
	localRuntime

	failIPv6 []bool
	created  []container.NetworkOptions
}

func (r *networkRecorder) NetworkCreate(_ context.Context, _ string, opts container.NetworkOptions) error {
	r.created = append(r.created, opts)
	if slices.Contains(r.failIPv6, opts.IPv6) {
		return assert.AnError
	}
	return nil
}

func TestCreateNetwork(t *testing.T) {
	labels := map[string]string{container.LabelProject: "demo"}

	t.Run("auto creates a dual-stack network", func(t *testing.T) {
		rt := &networkRecorder{}
		require.NoError(t, createNetwork(t.Context(), rt, "kevin-demo", labels, IPv6Auto))
		assert.Equal(t, []container.NetworkOptions{{Labels: labels, IPv6: true}}, rt.created)
	})

	t.Run("auto falls back to IPv4 only when the dual-stack create fails", func(t *testing.T) {
		rt := &networkRecorder{failIPv6: []bool{true}}
		require.NoError(t, createNetwork(t.Context(), rt, "kevin-demo", labels, IPv6Auto))
		assert.Equal(t, []container.NetworkOptions{{Labels: labels, IPv6: true}, {Labels: labels}}, rt.created)
	})

	t.Run("auto reports both errors when the IPv4-only create fails too", func(t *testing.T) {
		rt := &networkRecorder{failIPv6: []bool{true, false}}
		err := createNetwork(t.Context(), rt, "kevin-demo", labels, IPv6Auto)
		require.ErrorIs(t, err, assert.AnError)
		assert.Contains(t, err.Error(), "retry without IPv6")
		assert.Equal(t, []container.NetworkOptions{{Labels: labels, IPv6: true}, {Labels: labels}}, rt.created)
	})

	t.Run("off creates an IPv4-only network and never retries", func(t *testing.T) {
		rt := &networkRecorder{failIPv6: []bool{false}}
		require.ErrorIs(t, createNetwork(t.Context(), rt, "kevin-demo", labels, IPv6Off), assert.AnError)
		assert.Equal(t, []container.NetworkOptions{{Labels: labels}}, rt.created)
	})
}
