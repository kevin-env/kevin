package kubernetes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/plugin"
)

// ownershipKeyPrefix starts the ownership key of every cluster.
const ownershipKeyPrefix = "kubernetes/cluster/"

// fingerprintPrefix marks the value of an ownership identity that is the
// digest of the settings a cluster was created from. Every other value is the
// ID of a node container.
const fingerprintPrefix = "fingerprint:"

// clusterRef is the cluster of one step, and what the supervisor holds about
// it.
type clusterRef struct {
	Name string

	// Key is the ownership key of the cluster.
	Key string

	// Held is the advisory record of the step.
	Held []plugin.Ownership
}

// newClusterRef describes the cluster of one step.
func newClusterRef(cfg config, env plugin.Env, step string, held []plugin.Ownership) clusterRef {
	name := clusterName(cfg, env.Project, env.Scope, step)
	return clusterRef{
		Name: name,
		Key:  ownershipKeyPrefix + cfg.Driver + "/" + name,
		Held: held,
	}
}

// recorded reports whether the record holds anything about the cluster.
func (c clusterRef) recorded() bool {
	return slices.ContainsFunc(c.Held, func(e plugin.Ownership) bool { return e.Key == c.Key })
}

// unfinished reports whether the record says that a creation of the cluster
// began and did not finish.
func (c clusterRef) unfinished() bool {
	return slices.ContainsFunc(c.Held, func(e plugin.Ownership) bool {
		return e.Key == c.Key && e.State == plugin.OwnershipStateCreating
	})
}

// recollection is what the record says about the live nodes of a cluster. The
// zero value says nothing.
type recollection struct {
	// Creating is true when the entry that matches the nodes says that the
	// creation did not finish.
	Creating bool

	// Fingerprint is the settings digest of the entry that matches the nodes,
	// with its prefix, or empty when no entry matches or the entry has none.
	Fingerprint string
}

// recall reads the record against the IDs of the live node containers, of
// which there is at least one. An entry that names node IDs counts only when it
// names every live one: with a container that it does not name, the cluster
// under the name is not, or not only, the recorded one. A recorded node that is
// gone leaves the entry good, so that what is left of a cluster can still be
// torn down. A creating entry with no node IDs counts for whatever is there,
// since it is written before anything has an ID.
func (c clusterRef) recall(liveIDs []string) recollection {
	for _, entry := range c.Held {
		if entry.Key != c.Key || entry.State == plugin.OwnershipStateUnspecified {
			continue
		}
		var ids []string
		var fingerprint string
		for _, value := range entry.Identity {
			if strings.HasPrefix(value, fingerprintPrefix) {
				fingerprint = value
				continue
			}
			ids = append(ids, value)
		}
		creating := entry.State == plugin.OwnershipStateCreating
		named := len(ids) > 0 && !slices.ContainsFunc(liveIDs, func(id string) bool { return !slices.Contains(ids, id) })
		if (creating && len(ids) == 0) || named {
			return recollection{Creating: creating, Fingerprint: fingerprint}
		}
	}
	return recollection{}
}

// creating is the entry to report before the cluster tool is called.
func (c clusterRef) creating() plugin.Ownership {
	return plugin.Ownership{Key: c.Key, State: plugin.OwnershipStateCreating}
}

// created is the entry of a cluster with the node containers ids, made from the
// settings that fingerprint digests.
func (c clusterRef) created(ids []string, fingerprint string) plugin.Ownership {
	identity := append(slices.Clone(ids), fingerprint)
	return plugin.Ownership{Key: c.Key, Identity: identity, State: plugin.OwnershipStateCreated}
}

// absent is the report that there is no cluster, which withdraws the entry.
func (c clusterRef) absent() plugin.Ownership {
	return plugin.Ownership{Key: c.Key, State: plugin.OwnershipStateAbsent}
}

// fingerprintValue is the identity value that digests fingerprint.
func fingerprintValue(fingerprint string) string {
	sum := sha256.Sum256([]byte(fingerprint))
	return fingerprintPrefix + hex.EncodeToString(sum[:])
}

// inspectNodes inspects the node containers of the cluster name, in order.
func inspectNodes(ctx context.Context, rt container.Containers, name string, nodes []string) ([]container.Container, error) {
	infos := make([]container.Container, 0, len(nodes))
	for _, node := range nodes {
		info, err := rt.Inspect(ctx, node)
		if err != nil {
			return nil, fmt.Errorf("kubernetes: inspect node %q of cluster %q: %w", node, name, err)
		}
		infos = append(infos, info)
	}
	return infos, nil
}

// containerIDs lists the IDs of infos.
func containerIDs(infos []container.Container) []string {
	ids := make([]string, len(infos))
	for i, info := range infos {
		ids[i] = info.ID
	}
	return ids
}
