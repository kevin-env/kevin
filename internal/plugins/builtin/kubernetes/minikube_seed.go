package kubernetes

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/plugin"
)

// seedPollInterval is how often the seeding of the containerd proxy looks for
// new nodes.
const seedPollInterval = 250 * time.Millisecond

// maxRelaySubnetBits is the longest prefix of a cluster network that still
// has room for the relay beside the gateway and the nodes.
const maxRelaySubnetBits = 28

// proxyViaClusterNetwork connects the relay to the network of the cluster at
// the last usable address of its subnet, and returns proxy with the relay
// named by that address. minikube gives the nodes the first addresses of the
// subnet, so the last one never clashes with a node. It returns nil when
// there is nothing to seed: the runtime cannot connect a container at an
// address, the engine is Podman, or the project has no relay. Podman makes the
// network of the cluster itself, while it starts.
//
// A node reaches the proxy of kevin only through the relay, which is on the
// project network. A node joins that network after the start, and joining it
// earlier makes minikube see a second address of the node. So the relay joins
// the network of the cluster instead.
func (d *minikubeDriver) proxyViaClusterNetwork(ctx context.Context, proxy map[string]string) (map[string]string, error) {
	networks, ok := d.rt.(container.NetworkAddressing)
	if !ok || d.env.Engine == plugin.EnginePodman {
		return nil, nil //nolint:nilnil // no seeding is a valid result, and the caller tests len(seed)
	}
	name, found, err := d.findRelay(ctx)
	if err != nil || !found {
		return nil, err
	}
	subnet, err := networks.NetworkSubnet(ctx, d.network())
	if err != nil {
		return nil, fmt.Errorf("kubernetes: minikube: read the subnet of %s: %w", d.network(), err)
	}
	addr, err := lastUsable(subnet)
	if err != nil {
		return nil, fmt.Errorf("kubernetes: minikube: place the relay on %s: %w", d.network(), err)
	}
	if err = networks.NetworkConnectAt(ctx, d.network(), name, addr); err != nil {
		return nil, fmt.Errorf("kubernetes: minikube: connect the relay to %s: %w", d.network(), err)
	}
	return retargetProxy(proxy, addr.String()), nil
}

// lastUsable returns the last host address of an IPv4 subnet, which is the
// address before the broadcast address. It returns [ErrRelaySubnet] for a
// subnet that is not IPv4 or has too few addresses.
func lastUsable(subnet netip.Prefix) (netip.Addr, error) {
	if !subnet.Addr().Is4() || subnet.Bits() > maxRelaySubnetBits {
		return netip.Addr{}, fmt.Errorf("%w: %s", ErrRelaySubnet, subnet)
	}
	base := subnet.Masked().Addr().As4()
	broadcast := binary.BigEndian.Uint32(base[:]) | (^uint32(0) >> subnet.Bits())

	var last [4]byte
	binary.BigEndian.PutUint32(last[:], broadcast-1)
	return netip.AddrFrom4(last), nil
}

// findRelay names the relay container of the project.
func (d *minikubeDriver) findRelay(ctx context.Context) (string, bool, error) {
	names, err := d.rt.ListByLabel(ctx, container.LabelRole, relay.Role)
	if err != nil {
		return "", false, fmt.Errorf("kubernetes: minikube: list the relay: %w", err)
	}
	for _, name := range names {
		info, inspectErr := d.rt.Inspect(ctx, name)
		if inspectErr != nil {
			return "", false, fmt.Errorf("kubernetes: minikube: inspect the relay %s: %w", name, inspectErr)
		}
		if info.Labels[container.LabelProject] == d.env.Project {
			return name, true, nil
		}
	}
	return "", false, nil
}

// disconnectRelay takes the relay off the network of the cluster, so that the
// network can go. It does nothing when the runtime cannot do it, or there is
// no relay.
func (d *minikubeDriver) disconnectRelay(ctx context.Context) error {
	networks, ok := d.rt.(container.NetworkAddressing)
	if !ok || d.env.Engine == plugin.EnginePodman {
		return nil
	}
	name, found, err := d.findRelay(ctx)
	if err != nil || !found {
		return err
	}
	if err = networks.NetworkDisconnect(ctx, d.network(), name); err != nil {
		return fmt.Errorf("kubernetes: minikube: disconnect the relay from %s: %w", d.network(), err)
	}
	return nil
}

// startSeedingContainerdProxy gives containerd on every node the proxy
// variables as soon as its container exists. minikube restarts containerd
// while it provisions a node, and reads the drop-in then. Without it,
// containerd pulls the images that the start waits for, such as the pod
// network, without the proxy, and the start times out on a host that has no
// other way out.
//
// The returned function stops the seeding, waits for it to end, then makes a
// last pass over the nodes with ctx. It reports a node that has no drop-in.
func (d *minikubeDriver) startSeedingContainerdProxy(ctx context.Context, proxy map[string]string) func(context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	seeded := map[string]bool{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(seedPollInterval)
		defer ticker.Stop()
		for {
			// A node whose container is not ready yet fails here, and the
			// next pass retries it. The last pass reports what is left.
			_ = d.seedNodes(ctx, proxy, seeded)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func(final context.Context) error {
		cancel()
		<-done
		return d.seedNodes(final, proxy, seeded)
	}
}

// seedNodes writes the drop-in into every node of seeded that has none yet,
// and records the nodes it reached.
func (d *minikubeDriver) seedNodes(ctx context.Context, proxy map[string]string, seeded map[string]bool) error {
	nodes, err := d.Nodes(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, node := range nodes {
		if seeded[node] {
			continue
		}
		if err = d.writeContainerdProxy(ctx, node, proxy); err != nil {
			errs = append(errs, err)
			continue
		}
		seeded[node] = true
	}
	return errors.Join(errs...)
}

// retargetProxy returns a copy of proxy whose proxy URLs name host, with the
// port kept. NO_PROXY entries stay as they are.
func retargetProxy(proxy map[string]string, host string) map[string]string {
	out := maps.Clone(proxy)
	for key, value := range proxy {
		if strings.HasSuffix(strings.ToUpper(key), "NO_PROXY") {
			continue
		}
		u, err := url.Parse(value)
		if err != nil || u.Host == "" {
			continue
		}
		u.Host = net.JoinHostPort(host, u.Port())
		out[key] = u.String()
	}
	return out
}
