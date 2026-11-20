package proxy

// Error is a sentinel error of this package. Declare one as a constant, and
// test for it with errors.Is.
type Error string

// Error implements the error interface.
func (e Error) Error() string { return string(e) }

// ErrUpstreamProxyScheme reports an upstream proxy URL that is not http.
const ErrUpstreamProxyScheme = Error("proxy: the upstream proxy must be an http URL")
