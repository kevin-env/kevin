package kubectl

// Error is a constant sentinel error.
type Error string

func (e Error) Error() string { return string(e) }

// ErrUnavailable reports that the kubectl command is absent.
const ErrUnavailable = Error("kubectl: the kubectl command is unavailable")

// ErrClusterUnreachable reports that the cluster of a call does not answer.
// Delete reports it besides kubectl's own exit error, so a caller can tell a
// cluster that is gone from a failure of the resources.
const ErrClusterUnreachable = Error("kubectl: cluster unreachable")
