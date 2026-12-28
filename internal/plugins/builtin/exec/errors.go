package exec

// Error is a constant sentinel error.
type Error string

func (e Error) Error() string { return string(e) }

const (
	// ErrNoCheck reports a persistent step that sets no check, so kevin
	// cannot tell whether running its up command again is safe.
	ErrNoCheck = Error("exec: a persistent step needs a check")

	// ErrCheckFailed reports a check that neither found the effect (exit 0)
	// nor reported it absent (exit 1), so kevin does not know whether up has
	// run.
	ErrCheckFailed = Error("exec: the check could not tell whether the effect exists")

	// ErrNoCapture reports a satisfied check with no stdout captured by an
	// earlier up.
	ErrNoCapture = Error("exec: the check passed, but no stdout was captured for this step")
)
