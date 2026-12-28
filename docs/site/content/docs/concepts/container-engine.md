---
title: "Container engine"
description: "Why kevin runs the engine's command instead of using an SDK, docker and podman, and how labels help identify resources."
weight: 9
---

# Container engine

kevin controls containers by running the `docker` or `podman` command and parsing its JSON output. It does not import an SDK.

## Why a command, not an SDK

The Docker Go module brings a large dependency tree for the few calls kevin makes, and Podman has no comparable Go client. The cost is that kevin parses command output, and needs the command installed.

## Selecting an engine

The engine is a setting of your machine, not of the project, so the environment file has no field for it. Use `--engine` or `KEVIN_ENGINE`, with `docker` or `podman`. With neither, kevin uses the first engine whose daemon answers, and prefers docker.

Both engines drive their command line through one shared client behind the internal interface `container.Runtime`. Podman's command is compatible with Docker's, so only the command name, output templates and error hints differ. With `--engine podman`, a [`builtin:kubernetes`]({{< relref "/docs/reference/steps/kubernetes" >}}) cluster runs on Podman. The `kind` driver does this through kind's experimental `KIND_EXPERIMENTAL_PROVIDER` setting, which kevin sets. The `k3d` driver talks the Docker API, so kevin sets `DOCKER_HOST` and `DOCKER_SOCK` to the socket of the podman service for each `k3d` command. `DOCKER_SOCK` is the socket that `k3d` mounts into its tools container. The `minikube` driver has a Docker mode and a Podman mode. kevin selects the one that matches the engine.

minikube downloads the Kubernetes files for a cluster on the host. The start of minikube has no proxy, because minikube would push the proxy into the nodes. So kevin runs the download first, with the proxy variables of the kevin process.

The download uses a profile and a home of its own, which share only the cache. A profile left by the download would make the start resume an existing cluster, and minikube ignores the node count for an existing cluster. minikube also writes the shared cache without regard for another writer, so kevin takes a lock on the cache and runs one download at a time, across clusters and projects.

With the `minikube` driver, kevin creates the cluster network itself and joins the relay to it before it starts minikube, so the nodes reach the kevin proxy while the cluster starts. Under Podman, the cluster network has a lower route priority than the project network, so the relay keeps its route to kevin.

On a rootless Podman, kevin also turns off the proxy that a Podman service adds to every container it creates, so the nodes carry no proxy of their own. It keeps the setting under the directory of the cluster in the project workspace, and changes nothing else on the host. The setting uses `CONTAINERS_CONF_OVERRIDE`, so a start fails when your environment already sets that variable.

The nodes of a minikube cluster start from one image, which holds one machine id. systemd in the node derives the MAC address of its network interface from that id, so on a rootless Podman every node gets the same address and a worker cannot join the control plane. This is a defect of the minikube node image that kubernetes/minikube#22823 fixes, and kevin does not work around it. Until a minikube release ships the fix, a cluster on a rootless Podman has no workers.

A kevin-created minikube cluster cannot restart with `minikube start` after `minikube stop`. Every node keeps its cluster network and also joins the project network. An upstream minikube bug prevents a stopped node with this second network from starting again. On rootless Docker, minikube fails while reading the node's addresses. On rootless Podman, it selects the loopback address for the control plane and kubeadm fails. kubernetes/minikube#10079 tracks the Docker case.

Each minikube cluster keeps its state in the project workspace, under `minikube/<name>/.minikube`. The `cache` directory in it links to `~/.minikube/cache`, so clusters share downloaded images with each other and with your own minikube.

## Resource labels

Each container has three labels. Each value includes the value of the label before it:

| Label | Value |
|:------|:------|
| `kevin.project` | `<project>` |
| `kevin.scope` | `<project>:<scope>` |
| `kevin.urn` | `<project>:<scope>:<step>` |

Label filters match exact values only, so each level needs its own label. `kevin.project` finds every resource of a project in one query. `kevin.scope` finds every resource of one scope, so a `setup` step and an `env` step with the same name stay separate.

After step cleanup succeeds, kevin lists the project's containers and attempts to remove those left behind, except the relay and containers of the other scope. It keeps other-scope containers whether running or stopped, and retains the shared network when they exist. If step cleanup fails, kevin skips this orphan sweep.

A label stays on the container after a crash. kevin also keeps advisory ownership records, but live observation takes precedence over them.

## The project network

kevin creates one network for the project before the first step, and removes it after the last. Each container joins it with the step name as a network alias, so steps reach each other by name. The network has IPv4, and IPv6 when the engine can create it. The relay answers DNS and handles traffic for each address family it has an address in. A Kubernetes node keeps the network its cluster tool creates and also joins this one. The project network carries the node's default route, so the node's egress leaves through it. See [Relay]({{< relref "/docs/concepts/relay" >}}).

If creating a dual-stack network fails, kevin logs a warning and creates an IPv4-only network instead. This happens, for example, when the engine's kernel has IPv6 turned off. kevin asks the engine rather than checking its own host, because the daemon can run in a VM or on another machine. `--ipv6 off` or `KEVIN_IPV6=off` skips the IPv6 attempt; see [Commands]({{< relref "/docs/reference/commands" >}}). The setting applies when kevin creates the network. A project network that already exists, such as one `kevin setup` left in place, is reused as it is.
