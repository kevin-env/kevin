package ca

// Error is a constant sentinel error.
type Error string

func (e Error) Error() string { return string(e) }

const (
	// ErrNotFound reports that the directory holds no authority.
	ErrNotFound = Error("ca: no certificate authority in the directory")

	// ErrInvalid reports that the files in the directory are not a usable
	// authority.
	ErrInvalid = Error("ca: the certificate authority is not usable")
)

// errKeyMismatch marks an [ErrInvalid] authority whose key is not the key of
// its certificate. An intermediate with it is replaced; a root is reported.
const errKeyMismatch = Error("ca: the key does not match the certificate")

// errStale marks an intermediate that the current root did not sign.
const errStale = Error("ca: the authority is not signed by the root")
