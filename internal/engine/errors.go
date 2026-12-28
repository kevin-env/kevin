package engine

// Error is a constant sentinel error.
type Error string

func (e Error) Error() string { return string(e) }

// ErrOwnershipConflict reports that two steps of one session declare or report
// the same ownership key.
const ErrOwnershipConflict = Error("engine: ownership conflict")
