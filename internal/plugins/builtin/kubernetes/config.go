package kubernetes

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/plugin"
)

// nodeLabelKey is the Kubernetes node label that names each node: the
// control-plane node gets controlPlaneNodeName, a worker its with.workers key.
const nodeLabelKey = container.LabelPrefix + "node"

// controlPlaneNodeName is the nodeLabelKey value of the control-plane node.
const controlPlaneNodeName = "control-plane"

// config is the decoded with block of one step.
type config struct {
	Driver   string                    `json:"driver"`
	Name     string                    `json:"name"`
	Workers  map[string]map[string]any `json:"workers"`
	Wait     string                    `json:"wait"`
	Retain   bool                      `json:"retain"`
	Proxy    bool                      `json:"proxy"`
	Egress   []string                  `json:"egress"`
	CoreDNS  bool                      `json:"coredns"`
	TrustCA  bool                      `json:"trust_ca"`
	Expose   map[string]expose         `json:"expose"`
	Relay    bool                      `json:"relay"`
	Kind     kindConfig                `json:"kind"`
	K3d      k3dConfig                 `json:"k3d"`
	Minikube minikubeConfig            `json:"minikube"`
	Mounts   []mount                   `json:"mounts"`
}

// mount is one entry of the with block's mounts list: a host path that
// every node of the cluster sees.
type mount struct {
	Host      string `json:"host"`
	Container string `json:"container"`
	ReadOnly  bool   `json:"readonly"`
}

// resolveMounts returns mounts with each relative host path resolved against
// projectDir.
func resolveMounts(mounts []mount, projectDir string) []mount {
	resolved := make([]mount, len(mounts))
	for i, m := range mounts {
		m.Host = resolvePath(m.Host, projectDir)
		resolved[i] = m
	}
	return resolved
}

// kindConfig is the with block's kind field: the settings that only the
// kind driver has.
type kindConfig struct {
	Image        string         `json:"image"`
	ControlPlane map[string]any `json:"control_plane"`
	Config       string         `json:"config"`
}

// k3dConfig is the with block's k3d field: the settings that only the k3d
// driver has.
type k3dConfig struct {
	Image   string            `json:"image"`
	Disable []string          `json:"disable"`
	Env     map[string]string `json:"env"`
	Memory  string            `json:"memory"`
	Labels  map[string]string `json:"labels"`
}

// minikubeConfig is the with block's minikube field: the settings that only
// the minikube driver has.
type minikubeConfig struct {
	KubernetesVersion string `json:"kubernetes_version"`
	BaseImage         string `json:"base_image"`
	Memory            string `json:"memory"`
	CPUs              int    `json:"cpus"`
}

// expose is one entry of the with block's expose map: an in-cluster
// address to reach through the SOCKS5 relay. The map key is its name.
type expose struct {
	Address  string          `json:"address"`
	Protocol plugin.Protocol `json:"protocol"`
	HostPort int             `json:"host_port"`
}

// The longest cluster name that each driver can use.
const (
	// maxLabelLen is the longest Kubernetes label value. A node's name is one.
	maxLabelLen = 63

	// kind names the control-plane node "<cluster>-control-plane". kind itself
	// only warns about a long name.
	maxKindNameLen = maxLabelLen - len("-"+controlPlaneNodeName)

	// k3d refuses a longer name.
	maxK3dNameLen = 32

	// minikube names a worker node "<cluster>-m02", and sets no limit itself.
	maxMinikubeNameLen = maxLabelLen - len("-m02")
)

// nameHashLen is the number of hex characters that end a shortened name.
const nameHashLen = 8

// clusterName builds the name of the cluster. A generated name carries the
// scope, so a setup step and an env step with one name get separate clusters.
// A generated name that is too long for the driver is shortened. A name that
// the with block pins is used exactly.
func clusterName(cfg config, project string, scope plugin.Scope, step string) string {
	if cfg.Name != "" {
		return cfg.Name
	}
	name := project + "-" + scope.String() + "-" + step
	limit := maxNameLen(cfg.Driver)
	if limit == 0 || len(name) <= limit {
		return name
	}
	return shortName(name, limit, project, scope.String(), step)
}

// maxNameLen is the longest cluster name for driver, or 0 for a driver that
// [newDriver] refuses.
func maxNameLen(driver string) int {
	switch driver {
	case driverKind:
		return maxKindNameLen
	case driverK3d:
		return maxK3dNameLen
	case driverMinikube:
		return maxMinikubeNameLen
	default:
		return 0
	}
}

// shortName cuts name to at most limit characters and ends it with a hash of
// parts, so that names with a long common start stay distinct. The result is a
// DNS label even when name is not.
func shortName(name string, limit int, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	hash := hex.EncodeToString(sum[:])[:nameHashLen]

	label := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, strings.ToLower(name))
	label = strings.TrimLeft(label, "-")
	prefix := strings.TrimRight(label[:min(len(label), limit-nameHashLen-1)], "-")
	if prefix == "" {
		return hash
	}
	return prefix + "-" + hash
}

// proxyEnv reports the proxy variables to set in the nodes, or nil when
// the step's with block turns the proxy off, or the environment has none
// configured.
func proxyEnv(cfg config, procEnv map[string]string) map[string]string {
	if !cfg.Proxy || len(procEnv) == 0 {
		return nil
	}
	return procEnv
}
