package launcher

// Error is a constant sentinel error.
type Error string

func (e Error) Error() string { return string(e) }

const (
	// ErrNoResult reports that the Up or Ensure stream of a plugin ended and
	// published no result.
	ErrNoResult = Error("launcher: plugin ended the stream without a result")

	// ErrDuplicateResult reports that the Up or Ensure stream of a plugin
	// published more than one result.
	ErrDuplicateResult = Error("launcher: plugin sent more than one result")

	// ErrNameMismatch reports that the name of a plugin differs from the key
	// that the configuration uses for it.
	ErrNameMismatch = Error("launcher: plugin name does not match its configuration key")

	// ErrCrashed reports that a plugin process is no longer responding -
	// typically because it crashed. An RPC error wraps this when the gRPC
	// transport itself failed, as opposed to the plugin returning an
	// ordinary application-level error.
	ErrCrashed = Error("launcher: the plugin process crashed or is unresponsive")
)
