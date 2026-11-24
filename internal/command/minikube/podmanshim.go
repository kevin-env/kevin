package minikube

import (
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// nodeNames lists the container names that minikube gives the nodes of the
// cluster name: the control plane, then the workers m02 and up.
func nodeNames(name string, nodes int) []string {
	names := make([]string, 0, nodes)
	for i := range nodes {
		if i == 0 {
			names = append(names, name)
			continue
		}
		names = append(names, fmt.Sprintf("%s-m%02d", name, i+1))
	}
	return names
}

// nodeMAC returns the MAC address of the node container name. The address is
// a function of the name alone, so a node keeps it across restarts, and it is
// unicast and locally administered.
func nodeMAC(name string) string {
	sum := sha256.Sum256([]byte(name))
	return net.HardwareAddr{0x02, sum[0], sum[1], sum[2], sum[3], sum[4]}.String()
}

// writePodmanShim writes into dir a podman command that runs the podman at
// podmanPath, and gives each node container of nodes its own MAC address when it
// creates it.
//
// minikube starts every node from one image, which holds one machine id, and
// systemd in the node derives the MAC address of the network interface from
// the machine id. Every node of a cluster then ends up with the same address,
// and no node can reach another. systemd leaves an address that is set when
// the container is created, but minikube has no flag for it.
func writePodmanShim(dir, podmanPath string, nodes []string) error {
	var cases strings.Builder
	for _, node := range nodes {
		fmt.Fprintf(&cases, "\t%s) shift; exec %s run --mac-address %s \"$@\" ;;\n",
			shellQuote(node), shellQuote(podmanPath), shellQuote(nodeMAC(node)))
	}
	script := `#!/bin/sh
name=
prev=
for arg in "$@"; do
	if [ "$prev" = --name ]; then name=$arg; fi
	case $arg in --name=*) name=${arg#--name=} ;; esac
	prev=$arg
done
if [ "${1:-}" = run ]; then
	case $name in
` + cases.String() + `	esac
fi
exec ` + shellQuote(podmanPath) + ` "$@"
`
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	//nolint:gosec // the shim must be executable, and sits in a directory that kevin owns
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(script), 0o700); err != nil {
		return fmt.Errorf("write the podman shim: %w", err)
	}
	return nil
}

// installPodmanShim writes the shim into dir for the podman that the PATH of
// kevin names.
func installPodmanShim(dir string, nodes []string) error {
	found, err := exec.LookPath("podman")
	if err != nil {
		return fmt.Errorf("find podman: %w", err)
	}
	if found, err = filepath.Abs(found); err != nil {
		return fmt.Errorf("find podman: %w", err)
	}
	return writePodmanShim(dir, found, nodes)
}

// shellQuote quotes s as one word of a POSIX shell script.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// prependPath returns env with dir first in PATH, or with a PATH of dir when
// env has none.
func prependPath(env []string, dir string) []string {
	out := make([]string, 0, len(env)+1)
	found := false
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "PATH="); ok {
			entry = "PATH=" + dir + string(os.PathListSeparator) + value
			found = true
		}
		out = append(out, entry)
	}
	if !found {
		out = append(out, "PATH="+dir)
	}
	return out
}
