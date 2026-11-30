package relay

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/container/clirt"
)

// UDPPoolSizeEnvVar overrides the number of UDP relay ports the relay
// container publishes for SOCKS5 UDP ASSOCIATE sessions - a host/local-dev
// setting, not a kevin.cue field, read directly here and by
// internal/plugins/builtin/kubernetes so both sides agree on the pool size without
// either learning it from the other.
const UDPPoolSizeEnvVar = "KEVIN_RELAY_UDP_POOL_SIZE"

// UDPHostPortsEnvVar names the environment variable that confines the host
// ports of the UDP pool to a "low-high" range. Unset, the engine picks any
// free port.
const UDPHostPortsEnvVar = "KEVIN_RELAY_UDP_HOST_PORTS"

// defaultUDPPoolSize is the number of UDP relay ports published when
// UDPPoolSizeEnvVar is unset.
const defaultUDPPoolSize = 16

// udpRelayPortBase is the first container-side port in the relay's fixed
// UDP ASSOCIATE pool. The container publishes udpPoolSize() consecutive
// ports starting here, so a SOCKS5 ASSOCIATE session can bind one before
// whatever needs it (a container, a kind pod) exists.
const udpRelayPortBase = 40000

// UDPPoolSize reads UDPPoolSizeEnvVar, falling back to defaultUDPPoolSize
// when unset - shared by this package and internal/plugins/builtin/kubernetes so both
// sides of the pool (the relay container's published ports and the
// cluster relay forwarder's) agree on its size without either learning it
// from the other.
func UDPPoolSize() (int, error) {
	v := os.Getenv(UDPPoolSizeEnvVar)
	if v == "" {
		return defaultUDPPoolSize, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, ErrInvalidUDPPoolSize
	}
	return n, nil
}

// RunWithUDPPool appends UDP publishes for containerPorts to spec and runs it.
// Ports selected within UDPHostPortsEnvVar are reserved until Run returns.
// A host-port collision removes the failed container and retries with new
// selections, up to three attempts. Unrestricted ports use the runtime's retry.
// An invalid range returns ErrInvalidUDPHostPorts; too few available ports
// returns ErrUDPHostPortsExhausted. An empty pool ignores the range.
func RunWithUDPPool(ctx context.Context, rt container.Containers, spec container.RunSpec, containerPorts []int) (string, error) {
	for attempt := 1; ; attempt++ {
		pool, err := reserveUDPPublishSpecs(ctx, containerPorts)
		if err != nil {
			return "", err
		}
		runSpec := spec
		runSpec.Ports = append(append([]string(nil), spec.Ports...), pool.specs...)
		id, err := rt.Run(ctx, runSpec)
		pool.release()
		if err == nil || attempt == 3 || len(pool.hostPorts) == 0 || ctx.Err() != nil || !clirt.HostPortInUse(err) {
			return id, err
		}
		if rmErr := rt.Remove(ctx, spec.Name); rmErr != nil {
			return "", fmt.Errorf("relay: retry %s: %w; %w", spec.Name, err, rmErr)
		}
	}
}

var udpReservations = struct {
	mu    sync.Mutex
	ports map[int]bool
}{ports: make(map[int]bool)}

type udpPublishReservation struct {
	specs     []string
	hostPorts []int
}

func (r udpPublishReservation) release() {
	udpReservations.mu.Lock()
	defer udpReservations.mu.Unlock()
	for _, port := range r.hostPorts {
		delete(udpReservations.ports, port)
	}
}

func reserveUDPPublishSpecs(ctx context.Context, containerPorts []int) (udpPublishReservation, error) {
	if len(containerPorts) == 0 {
		return udpPublishReservation{}, nil
	}
	hostPorts := os.Getenv(UDPHostPortsEnvVar)
	specs := make([]string, len(containerPorts))
	if hostPorts == "" {
		for i, p := range containerPorts {
			specs[i] = fmt.Sprintf("127.0.0.1::%d/udp", p)
		}
		return udpPublishReservation{specs: specs}, nil
	}
	lo, hi, ok := strings.Cut(hostPorts, "-")
	l, errLo := strconv.Atoi(lo)
	h, errHi := strconv.Atoi(hi)
	if !ok || errLo != nil || errHi != nil || l < 1 || h > 65535 || l > h {
		return udpPublishReservation{}, ErrInvalidUDPHostPorts
	}
	// Podman rejects a host range published onto one container port, so the
	// range is never handed to the engine. Keep reservations after probing:
	// rootful engines can publish through iptables without binding a socket.
	udpReservations.mu.Lock()
	defer udpReservations.mu.Unlock()
	free, err := freeUDPPorts(ctx, l, h, len(containerPorts))
	if err != nil {
		return udpPublishReservation{}, err
	}
	for i, p := range containerPorts {
		specs[i] = fmt.Sprintf("127.0.0.1:%d:%d/udp", free[i], p)
		udpReservations.ports[free[i]] = true
	}
	return udpPublishReservation{specs: specs, hostPorts: free}, nil
}

// freeUDPPorts returns n distinct loopback UDP ports in [lo, hi] that
// nothing holds. The caller must hold udpReservations.mu.
func freeUDPPorts(ctx context.Context, lo, hi, n int) ([]int, error) {
	size := hi - lo + 1
	candidates := rand.Perm(size) //nolint:gosec // port selection, not a secret
	free := make([]int, 0, n)
	var lc net.ListenConfig
	for i := 0; i < size && len(free) < n; i++ {
		port := lo + candidates[i]
		if udpReservations.ports[port] {
			continue
		}
		conn, err := lc.ListenPacket(ctx, "udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			if errors.Is(err, syscall.EADDRINUSE) {
				continue
			}
			return nil, fmt.Errorf("relay: probe udp port %d: %w", port, err)
		}
		_ = conn.Close()
		free = append(free, port)
	}
	if len(free) < n {
		return nil, fmt.Errorf("%w: need %d, found %d in %d-%d", ErrUDPHostPortsExhausted, n, len(free), lo, hi)
	}
	return free, nil
}

// udpRelayPorts lists n container-side UDP ports, starting at
// udpRelayPortBase.
func udpRelayPorts(n int) []int {
	ports := make([]int, n)
	for i := range ports {
		ports[i] = udpRelayPortBase + i
	}
	return ports
}

// udpRelayPortsArg appends --udp-relay-ports naming the n-port range
// starting at udpRelayPortBase to args, or leaves args untouched when n is
// zero - kevin-relay's own flag then defaults to no UDP ASSOCIATE capacity.
func udpRelayPortsArg(n int, args []string) []string {
	if n == 0 {
		return args
	}
	return append(args, "--udp-relay-ports", fmt.Sprintf("%d-%d", udpRelayPortBase, udpRelayPortBase+n-1))
}

// UDPAddrsFromInfo builds a container-port -> host-address map from every
// UDP port info publishes - whatever the relay's UDP pool actually
// published when it was created, regardless of the caller's own current
// UDPPoolSizeEnvVar (a container reused across a pool-size change keeps
// its original pool; see docs/site/content/docs/concepts/relay.md).
func UDPAddrsFromInfo(info container.Container) map[int]string {
	var addrs map[int]string
	for port, addr := range info.Ports {
		name, ok := strings.CutSuffix(port, "/udp")
		if !ok {
			continue
		}
		containerPort, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		if addrs == nil {
			addrs = make(map[int]string, len(info.Ports))
		}
		addrs[containerPort] = addr
	}
	return addrs
}
