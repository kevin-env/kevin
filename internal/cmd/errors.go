package cmd

// Error is a constant sentinel error.
type Error string

func (e Error) Error() string { return string(e) }

// ErrUnknownPlugin reports a "plugin run" request for a name that names no
// provider that ships inside kevin.
const ErrUnknownPlugin = Error("cmd: unknown plugin")

// ErrUnknownIPv6Mode reports an --ipv6/KEVIN_IPV6 value other than auto or
// off.
const ErrUnknownIPv6Mode = Error("cmd: unknown IPv6 mode")

// ErrIndexUpdateFailed reports that "plugin index update" failed to clone
// or load at least one configured source - every source was still
// attempted, and its own failure is printed on its own line.
const ErrIndexUpdateFailed = Error("cmd: index update: at least one source failed")
