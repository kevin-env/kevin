package kubernetes

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/plugin"
)

func TestNewClusterRef(t *testing.T) {
	env := plugin.Env{Project: "demo", Scope: plugin.ScopeSetup}
	held := []plugin.Ownership{{Key: "kubernetes/cluster/k3d/mine", State: plugin.OwnershipStateCreating}}

	t.Run("a generated name", func(t *testing.T) {
		got := newClusterRef(config{Driver: driverKind}, env, "c", nil)

		assert.Equal(t, clusterRef{Name: "demo-setup-c", Key: "kubernetes/cluster/kind/demo-setup-c"}, got)
		assert.False(t, got.recorded())
	})

	t.Run("a name from the with block", func(t *testing.T) {
		got := newClusterRef(config{Driver: driverK3d, Name: "mine"}, env, "c", held)

		assert.Equal(t, clusterRef{Name: "mine", Key: "kubernetes/cluster/k3d/mine", Held: held}, got)
		assert.True(t, got.recorded())
	})
}

func TestRecall(t *testing.T) {
	const key = "kubernetes/cluster/kind/demo"
	fp := fingerprintValue("settings")
	entry := func(state plugin.OwnershipState, identity ...string) plugin.Ownership {
		return plugin.Ownership{Key: key, Identity: identity, State: state}
	}
	live := []string{"b", "a"}
	tests := []struct {
		name  string
		entry plugin.Ownership
		want  recollection
	}{
		{name: "the live IDs in any order", entry: entry(plugin.OwnershipStateCreated, fp, "a", "b"), want: recollection{Fingerprint: fp}},
		{name: "no settings digest", entry: entry(plugin.OwnershipStateCreated, "a", "b"), want: recollection{}},
		{name: "a recorded node that is gone", entry: entry(plugin.OwnershipStateCreated, "a", "b", "c", fp), want: recollection{Fingerprint: fp}},
		{name: "a node that was not recorded", entry: entry(plugin.OwnershipStateCreated, "a", fp)},
		{name: "other containers", entry: entry(plugin.OwnershipStateCreated, "c", "d", fp)},
		{name: "one node replaced", entry: entry(plugin.OwnershipStateCreated, "a", "c", fp)},
		{name: "a digest alone names no node", entry: entry(plugin.OwnershipStateCreated, fp)},
		{name: "a created entry with no identity", entry: entry(plugin.OwnershipStateCreated)},
		{name: "a creating entry with no identity", entry: entry(plugin.OwnershipStateCreating), want: recollection{Creating: true}},
		{name: "a creating entry of other containers", entry: entry(plugin.OwnershipStateCreating, "c")},
		{name: "a creating entry of these containers", entry: entry(plugin.OwnershipStateCreating, "a", "b"), want: recollection{Creating: true}},
		{name: "an entry with no state", entry: entry(plugin.OwnershipStateUnspecified, "a", "b")},
		{name: "another key", entry: plugin.Ownership{Key: "other", Identity: []string{"a", "b"}, State: plugin.OwnershipStateCreated}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref := clusterRef{Key: key, Held: []plugin.Ownership{tt.entry}}

			assert.Equal(t, tt.want, ref.recall(live))
		})
	}
}

func TestFingerprintValue(t *testing.T) {
	assert.Equal(t, "fingerprint:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", fingerprintValue("abc"))
}

func TestInspectNodes(t *testing.T) {
	t.Run("inspects every node in order", func(t *testing.T) {
		infos, err := inspectNodes(t.Context(), nodeRuntime(nil), "demo", []string{"one", "two"})

		require.NoError(t, err)
		assert.Equal(t, []string{"id-one", "id-two"}, containerIDs(infos))
	})

	t.Run("names the node and the cluster of a failure", func(t *testing.T) {
		errInspect := errors.New("inspect failed")
		rt := fakeRuntime{inspect: func(context.Context, string) (container.Container, error) {
			return container.Container{}, errInspect
		}}

		_, err := inspectNodes(t.Context(), rt, "demo", []string{"one"})

		require.ErrorIs(t, err, errInspect)
		assert.ErrorContains(t, err, `node "one" of cluster "demo"`)
	})
}
