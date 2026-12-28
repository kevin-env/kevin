package helm

// Error is a constant sentinel error.
type Error string

func (e Error) Error() string { return string(e) }

// ErrNotInstalled reports that a step has no installed release to export.
const ErrNotInstalled = Error("helm: the release is not installed")
