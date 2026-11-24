package minikube

// Error is a constant sentinel error.
type Error string

func (e Error) Error() string { return string(e) }

// ErrContainersConfOverride reports that the user's own environment sets
// CONTAINERS_CONF_OVERRIDE, which a rootless Podman start needs for itself.
const ErrContainersConfOverride = Error("minikube: CONTAINERS_CONF_OVERRIDE is already set")

// ErrUnavailable reports that the minikube command is absent.
const ErrUnavailable = Error("minikube: the minikube command is unavailable")
