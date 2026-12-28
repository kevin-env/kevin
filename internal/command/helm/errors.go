package helm

// Error is a constant sentinel error.
type Error string

func (e Error) Error() string { return string(e) }

// ErrUnavailable reports that the helm command is absent.
const ErrUnavailable = Error("helm: the helm command is unavailable")

// ErrClusterUnreachable reports that the cluster of a call does not answer.
// Status and Uninstall report it besides helm's own exit error, so a caller
// can tell a cluster that is gone from a failure of the release.
const ErrClusterUnreachable = Error("helm: cluster unreachable")

// ErrReleaseNotFound reports that there is no release with the name in a
// call. Status, Metadata, and Uninstall report it instead of helm's own exit
// error, so a caller can tell a missing release from a failure.
const ErrReleaseNotFound = Error("helm: release not found")
