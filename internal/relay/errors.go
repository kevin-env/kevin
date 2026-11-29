package relay

// Error is a constant sentinel error.
type Error string

func (e Error) Error() string { return string(e) }

// ErrNoAddress reports that the relay container carries no address on the
// shared network.
const ErrNoAddress = Error("relay: the relay container has no address on the network")

// ErrNoSOCKS5Addr reports that the relay container publishes no address
// for its SOCKS5 gateway.
const ErrNoSOCKS5Addr = Error("relay: the relay container publishes no socks5 address")

// ErrNoControlAddr reports that the relay container publishes no address
// for its intercept control endpoint.
const ErrNoControlAddr = Error("relay: the relay container publishes no control address")

// ErrUnsupportedControlKey reports that a minted control-channel
// certificate's private key is not ECDSA - every leaf [ca.CA.NewLeaf]
// mints is, so this should not happen.
const ErrUnsupportedControlKey = Error("relay: the control certificate's key is not ecdsa")

// ErrInvalidUDPPoolSize reports that UDPPoolSizeEnvVar holds a value that
// is not a non-negative integer.
const ErrInvalidUDPPoolSize = Error("relay: " + UDPPoolSizeEnvVar + " must be a non-negative integer")

// ErrInvalidUDPHostPorts reports that UDPHostPortsEnvVar holds a value
// that is not a "low-high" port range.
const ErrInvalidUDPHostPorts = Error("relay: " + UDPHostPortsEnvVar + ` must be a port range such as "40000-40099"`)

// ErrUDPHostPortsExhausted reports that UDPHostPortsEnvVar names a range
// with fewer free ports than the UDP pool needs.
const ErrUDPHostPortsExhausted = Error("relay: " + UDPHostPortsEnvVar + " holds too few free ports for " + UDPPoolSizeEnvVar)
