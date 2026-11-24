package container

// Error is a constant sentinel error.
type Error string

func (e Error) Error() string { return string(e) }

const (
	// ErrNotFound reports that a container, an image, or a network is absent.
	ErrNotFound = Error("container: no such object")

	// ErrUnavailable reports that the engine command is absent, or that the
	// daemon does not answer.
	ErrUnavailable = Error("container: the engine command or the daemon is unavailable")

	// ErrNetworkInUse reports that a network was not removed because a
	// container is still attached to it.
	ErrNetworkInUse = Error("container: the network still has an attached container")

	// ErrNoRouteMetric reports that the engine cannot set the metric of the
	// default route of a network.
	ErrNoRouteMetric = Error("container: the engine cannot set a route metric")

	// ErrNoGateway reports that a network carries no IPv4 gateway address.
	ErrNoGateway = Error("container: the network reports no ipv4 gateway")

	// ErrNoSubnet reports that a network carries no IPv4 subnet.
	ErrNoSubnet = Error("container: the network reports no ipv4 subnet")
)
