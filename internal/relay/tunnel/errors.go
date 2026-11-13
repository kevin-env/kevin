package tunnel

// Error is a constant sentinel error.
type Error string

func (e Error) Error() string { return string(e) }

// ErrNoTunnel reports that the engine has not attached a tunnel.
const ErrNoTunnel = Error("tunnel: the engine has not opened a tunnel to the relay")
