package load

// Error is a constant sentinel error.
type Error string

func (e Error) Error() string { return string(e) }

// ErrPlatformMismatch reports a plugin package whose manifest declares a
// platform other than the host's.
const ErrPlatformMismatch = Error("load: plugin package is built for a different platform")
