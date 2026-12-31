# Changelog

All notable changes to kevin are listed here, newest first. kevin is
pre-1.0, so any release may contain breaking changes; they are marked
under Breaking.

## v0.3.0 (2026-12-31)

### Added

- You can resize the console's step list. Drag its edge or focus the edge and use the arrow keys. Double-click or press Home to reset it.
- A kubernetes step in `setup` keeps its kind, k3d or minikube cluster between runs and reuses it when its settings match, and a helm release in `setup` installs a missing release or upgrades one kevin can identify as its own. kevin records what each step owns and refuses a pinned cluster name or a release it cannot show to be its own, and a changed setting that cannot apply to an existing cluster. `kevin teardown` removes them, and a cluster or release that is already gone counts as removed, so teardown can be repeated or run after an interrupted run.

### Changed

- kevin run brings up the setup steps and the env steps in one graph, and keeps the setup steps when it exits. An env step that needs no setup step starts without waiting for setup. Setup steps need a step type that supports preserving resources, and kevin checks that, and the dependency graph, before it creates the network or any resource. `kevin teardown` removes the setup steps in reverse dependency order, then the relay and the project network. Before, kevin run only started env steps and read setup outputs from an earlier kevin setup.
- The console, `kevin status`, `kevin rerun` and `kevin logs` name a step as `setup.<name>` or `env.<name>`, and the console tags each step `setup` or `env` in the step list, the Services cards, the detail dialog and the graph. A name that only one scope uses still works on its own. Before, a setup step and an env step with the same name shared one console row and one rerun target.
- A container step is named after its project, scope and step, such as kevin-demo-env-web-1a2b3c4d, and a kubernetes step creates its cluster with a name made of the project, scope and step, such as demo-env-cluster. A setup step and an env step with the same name get separate containers, images and clusters. Before, they shared one name.
- Plugin authors: the plugin protocol is version 3. It adds an Ensure call, which brings a step up while keeping what already exists, and a read-only flag on tools. Implement plugin.Ensurer, or plugin.TypedEnsurer with plugin.Typed, and set ToolDef.ReadOnly on a tool that changes nothing. Configure receives an unspecified scope, since it applies to setup and env steps alike. kevin refuses a plugin built for protocol version 2.
- A failed step no longer stops steps that do not depend on it. Only the steps that need the failed step are skipped, and every failure is reported. After a rerun fails, a rerun of a step that depends on it is refused until the failed step succeeds. Before, the first failure canceled the steps still running, and the dependent step reran with outputs from before the failure.
- Teardown keeps the steps that a step it could not remove depends on, and still removes steps on other branches. When a step fails or is skipped, it leaves the relay in place and skips orphan cleanup. It removes a step with the inputs that step last ran with, removes a step group whose outputs do not use an unreadable member, and reports an error when it is canceled before it reaches a step. Before, it removed those steps anyway, could remove the wrong resource after a rerun, and could report success with steps left in place.
- A kubernetes cluster, helm release or container under a step's name is treated the same in setup and env: kevin reuses it when it matches the step, and replaces or takes it over when it does not. A container also needs the same image ID, so a moved tag or a rebuilt image replaces it. Before, setup refused with an error when a cluster had changed, was unfinished, had stopped nodes, or kevin had no record of it, when a container had other settings or was not kevin's, and when a helm release was not kevin's.

### Fixed

- The console shows full step names. The step list and the log step list wrap long names, and Graph tab boxes wrap names onto two lines. Before, long names ended in an ellipsis.
- `kevin rerun` names the step that is busy, as `setup.<name>` or `env.<name>`, and says when another rerun is running, instead of blaming the step you asked for.
- The console step dialog no longer scrolls sideways for a long step name or shows a scrollbar of its own. The name wraps, the close button stays in view, and only the body scrolls in a short window.
- The echo plugin example and the third-party plugins guide use plugin-echo 0.3.0, which works with this version of kevin. Before, following them failed because kevin refused the plugin as built for another protocol version.
- When every node of a cluster was removed outside kevin, `run` and `setup` remove the leftovers and create the cluster again, and teardown removes them. Before, both failed for a k3d cluster, because its leftover load balancer kept the cluster network in use.
## v0.2.0 (2026-11-30)

### Added

- The console has a Graph tab. It draws each step as a box below the steps it needs, with an arrow from each step to the steps that need it. A step group is one box until you click it. Click a step to open its details.
- kevin supports container engines without IPv6. If creating a dual-stack project network fails, kevin logs a warning and creates an IPv4-only one. `--ipv6 off` or `KEVIN_IPV6=off` skips the IPv6 attempt.
- Plugin authors can publish one tag for Linux and macOS on amd64 and arm64. Platforms can be built and pushed separately, then combined with `kevin plugin manifest create`. kevin downloads the matching package and rejects a package built for another platform with an error naming both platforms. Before, `kevin plugin push` published only one platform at a time.

### Changed

- The relay container runs with `apparmor=unconfined` so it can capture traffic from privileged cluster nodes. Before, Docker's default AppArmor profile blocked access to the nodes' network namespaces.
- The console sidebar shows each step as one row with a state dot, a kind icon, its name, and its state. A progress bar, a message, or a failed step's rerun button goes on a second line. A ready step's rerun controls show when you hover over or focus its row. Dependency arrows are on the Graph tab instead of the sidebar.

### Fixed

- On Linux with Docker Engine, containers and cluster nodes reach the kevin proxy through the relay. Before, intercepted routes failed with an unexpected EOF and cluster nodes could not pull images because the relay could not reach the proxy.
- The `cpus` setting of a `builtin:kubernetes` step with the minikube driver limits every node. Before, minikube skipped the limit on some hosts, such as Debian 13, and only printed a warning.
- A kubernetes step waits up to three minutes for CoreDNS to roll out, so a cluster on a busy host no longer fails while CoreDNS is still starting.
- The k3d driver starts a cluster on rootless Docker or Podman. Before, the nodes failed with `open /dev/kmsg: operation not permitted`, so the cluster never became ready. A cluster on a rootful engine is unchanged.
- On a host whose only way out is an HTTP proxy, the kevin proxy sends its outbound connections through the proxy that `HTTP_PROXY`, `HTTPS_PROXY`, and `NO_PROXY` name in the environment of the `kevin` command. Before, it dialed the internet directly. The nodes of a `builtin:kubernetes` cluster could not pull images through it.
- A k3d cluster starts on rootless Podman. Before, the k3d tools container failed to start with `mkdir /var/run/docker.sock: permission denied`.
- On a host whose only way out is an HTTP proxy, a `builtin:kubernetes` cluster with the minikube driver starts. Before, the nodes could not reach the kevin proxy while minikube waited for the pod network image, and the start timed out. The kevin relay now joins the network of the cluster, at the last usable address of its subnet, before minikube starts.
- `kubectl` inside a minikube node ignores the `HTTP_PROXY` and `HTTPS_PROXY` variables that a container engine sets in the node. Before, `kubectl` sent its request to the API server through that proxy, which refused it.
- A `builtin:kubernetes` cluster can pull its startup images through the proxy from the hosts in its own `with.egress` list. Before, kevin allowed those hosts only after the step came up, so the pulls were denied. Plugin authors: the plugin protocol is version 2. A step reports its egress hosts through `Prepare` instead of its `Up` result, so update your plugin to match.
- When kevin shuts down, it refuses new reruns and waits for running ones to finish before it removes anything. If the shutdown time runs out first, kevin says that cleanup is incomplete and leaves the resources in place. Before, a rerun could still be creating resources while kevin removed them.
- When a `kind` command fails, the error shows the end of its stderr. Before, a `kind` command that streamed its output showed only the exit status, so a cluster that did not start gave no reason.
- Deleting a minikube cluster removes all its nodes on rootless Podman, and loading an image into a cluster reaches its nodes. If a node is left behind, the delete fails and lists the nodes that remain. A minikube or k3d delete also fails when the cluster's network is still in use. Before, minikube skipped the rootless Podman containers and kevin said the delete had worked, so a failed start left a node, its volume and its network behind.
- A minikube cluster without workers starts on rootless Podman and pulls images through the kevin proxy. Before, startup failed with `PROVIDER_PODMAN_NOT_RUNNING` or the nodes could not reach the proxy.
- A minikube cluster retries creation when a worker is labelled before it registers, and startup checks that every requested node exists. Before, startup could fail or report success with workers missing.
- A minikube cluster downloads the Kubernetes files it needs on the host, through the proxy that the kevin process uses. A Kubernetes version that is not cached used to fail on a host that reaches the internet only through a proxy. Clusters that start at the same time used to corrupt the shared minikube cache.
- Two minikube mistakes now fail early with a clear error. A persistent cluster with a different number of nodes than the environment file asks for is not reused as it is, and kevin tells you to tear it down and run again. A cluster with workers on rootless Podman fails before kevin creates anything, and not after a long start in which a worker cannot join.
- A container whose ports the engine picks can fail to start when another process takes one of those ports at that moment. kevin now removes the failed container and starts it again, up to three attempts in all. A host port that you set yourself is still an error.
- Two kevin processes that start at the same time on a new machine use the same root CA. Before, both could write a root and leave its files incomplete, or a certificate and a key that do not match. If the key of the root does not match its certificate, kevin stops with an error that shows the paths of both files. It does not replace the root, because you may have trusted it. A project CA whose key does not match is replaced.
- `kevin teardown` reports skipped steps and still removes other resources when it cannot read a dependency output. It exits with a nonzero status if any steps are skipped. Before, a missing dependency output stopped teardown with a template error.
- A variable with an open type, such as `[...string]` or a struct that ends in `...`, accepts its default and its `--var` values. Before, kevin rejected a value that added a list element or a field.
- The relay starts on Podman when `KEVIN_RELAY_UDP_HOST_PORTS` is set. Before, Podman refused the relay's ports with `host and container port ranges have different lengths`.
- `kevin plugin index install` keeps the file mode of `kevin.cue`. Before, it set the mode to 0600.
- A struct or list element in a step's `with` block or a plugin's `config` block is checked against the plugin schema when the environment loads, even if every field in it is a `${...}` marker. Before, kevin reported a missing required field or an unknown field in it later, at run time, or not at all.
- Reusing a stopped Kubernetes cluster reports the stopped nodes and how to recover. Before, reuse failed later with an unclear error.
## v0.1.1 (2026-10-29)

### Added

- `KEVIN_RELAY_UDP_HOST_PORTS` confines the host ports the relay publishes its UDP pool on to a range, for hosts that only allow known loopback ports.
- Added some web console style changes, including the kevin logo, a version footer, and better accessibility.

### Changed

- `kevin --version` shows the commit the binary was built from, such as `v0.1.0 (2171a43)`, when the build records one.

### Fixed

- The proxy logs a failed upstream request at debug level instead of writing it to stderr, where it corrupted the TUI.
## v0.1.0 (2026-10-15)

### Changed

- An unknown step in a needs list, or a setup. entry in a setup step fails with the step's file position and a config: prefix.
- The rerun_step MCP tool reports a step that ran and failed as a result with its status and logs, not as a tool error. It also reports the steps whose message changed, as well as those whose state did.
- Plugin loading and port forwarding errors are prefixed load: and portforward: instead of supervisor:.
- Plugin authors: plugin.Env.EngineConfig is removed. It was always empty, so read plugin.Env.Engine alone to learn which container engine is in use.
- Plugin authors: Route and ExposedPort take a plugin.Upstream (an address or a relay target) instead of a socks5:// string, ExposedPort.Protocol is a plugin.Protocol, and Env.Engine, Env.Scope and StepContainers.Scope are typed, and StepContainers.Step no longer carries a setup. prefix. The plugin wire protocol changes with them, so rebuild plugins against this release.
- Plugin authors: kevin sends a plugin its with block with the defaults of its CUE schema filled in, for every field the schema declares without a ?. The block is also checked against the schema on every call, and a field declared without ? that has no default and no value is an error. Wrap a step in plugin.Typed to receive the block as a Go struct. plugin.Handshake, plugin.GRPCPlugin, plugin.Name and plugin.ProtocolVersion are removed from the SDK.
- A plugin config: block receives the defaults its schema declares, as a step with block does.

### Fixed

- A group that re-exports a sensitive member output keeps it marked sensitive, so it is redacted like any other sensitive output.
- The proxy renews a host's certificate halfway through its 7-day lifetime, so a run longer than a week no longer serves expired certificates.
- kevin do resolves a setup group that a command's step needs. kevin do gives plugins the same environment fields (CA path, domain, project directory, scope) as kevin run. kevin teardown gets them too.
- kevin do rejects an unknown --engine, as run and teardown do.
- KEVIN_PROJECT_STATE_DIR moves the environment's workspace, logs, run files, and extracted plugins, not just the CA files. The package cache, plugin index, and trust stores follow KEVIN_USER_STATE_DIR.
- A plugin receives the scope of the step it acts on, including when kevin run or kevin do exports a step of the other scope.
- A rerun replaces the proxy routes and egress hosts of its step, and a step that fails to come up or is removed leaves none behind.
- A rerun, a failure or a removal releases the relay DNS names and extra listeners of an intercept route that the step no longer names.
## v0.0.14 (2026-10-09)

### Added

- `kevin rerun` command.
- `watch` step field: rerun a step when its files change, debounced per step.
- `timeout` step field: fail a step whose `Up` runs too long.
- `container`: build the image from a local Dockerfile.
- `container`: `user`, `workdir`, `cpus`, and `memory` fields.
- `KEVIN_PLUGIN_CA_FILE` trusts extra roots when fetching plugin packages.

### Fixed

- A container that exits with code 0 now fails its step.
- A step fails when its UDP relay forward cannot be set up.
- Project and container names stay unique and Docker-valid.
- The `run` pidfile is claimed under a lock.
- Port forwards and proxy listeners are closed on rerun and on error.
- Started child processes are reaped.
- A second interrupt forces quit, and shutdown is capped at 5 minutes.
- A rerun of an unknown step is rejected.
- Console: dependency arrows are drawn between group members.
## v0.0.13 (2026-10-02)

### Added

- `builtin:kubernetes` step with `kind`, `k3d`, and `minikube` drivers.
- `k3d` driver on podman; `disable`, `env`, `memory`, `labels`, and node `mounts` for k3d.
- Relay ports are published into Kubernetes clusters through a forwarder container.
- Typed `variables:` with CUE-native constraints, substituted into plugin `config:` blocks.
- A denied-host list in the error when a step fails to start.

### Changed

- Plugins exit when the supervising kevin process disappears.
- Container network egress routes through the joined network.

### Fixed

- A step still in `Up` at cancellation now gets `Down` called.
- k3d node addresses are kept out of the proxy.
- The relay's DNS servers stop when the context ends before they start.

## v0.0.12 (2026-09-27)

### Breaking

- Environment files are CUE only; YAML and JSON are removed.

### Added

- `variables:` block, read as `${vars.<name>}`, with `--var` and `--var-file` flags.
- `@sensitive()` attribute redacts a `with` field in inputs and outputs.
- Console: per-step detail dialog for inputs and outputs, and a banner when the SSE connection drops.
- MCP `get_step` reports a step's inputs and outputs.
- Federated plugin discovery, index, and install.
- Terminal UI collapses pending, ready, skipped, and removed steps into a summary line.
- Docs rewritten by page type (tutorial, guides, reference, concepts).

### Fixed

- Console: dependency lines no longer double back on close steps.

## v0.0.11 (2026-09-21)

### Added

- UDP support for relay-routed exposed ports.
- Sigstore keyless signing for plugin packages.
- `kevin status` and `kevin logs`, and a cheaper MCP `get_step`.
- `fault`: `rate_kbit` bandwidth cap.
- `examples/n8n-aws`.

### Fixed

- The Docker network and relay are cleaned up when startup fails.

## v0.0.10 (2026-09-15)

### Added

- `builtin:fault` step for fault injection.
- `kevin doctor` preflight check.
- `kevin run --detach` and `kevin stop`.
- Podman as a second container engine, selected with `--engine` or `KEVIN_ENGINE`; kind nodes run on the selected engine.
- `kind`: per-node config passthrough via `control_plane` and `workers`, and named worker nodes.
- MCP `rerun_step` returns full step detail and proxy denials.
- `kevin ca` reports trust status read-only.

### Fixed

- `kind` nodes are no longer dual-homed on kind's default network.

## v0.0.9 (2026-09-07)

### Added

- `proxy.egress.passthrough` skips MITM for unrouted egress.
- A `maxParallel` cap on concurrent steps in the DAG.
- Console redesign: step cards, rerun controls, dependency lines, tabs, header, group styling, cross-scope need badges, and an empty Services tab placeholder.

### Fixed

- Console: a running step's progress bar updates in place.
- Intercept and wildcard routes are not linked on their card.

## v0.0.8 (2026-09-05)

### Breaking

- The route field `external` is renamed `intercept`.
- Route `tls`, `skip_mitm`, and `raw` booleans are replaced by one route mode.

### Added

- Transparent capture of container egress via nftables in the relay.
- Fake-IP dispatch for registered intercepts, with configurable address pools (ULA default for IPv6).
- Dual-stack (IPv4/IPv6) relay networking.
- The relay control channel is gRPC over mutual TLS.
- `kind` nodes register for transparent egress capture.

### Fixed

- A route claiming passthrough without TLS falls back to MITM.

## v0.0.7 (2026-09-04)

### Breaking

- `proxy.egress.deny` has no schema default and must be set.

### Added

- Step groups.
- `route`: `skip_mitm` opts a TLS route out of MITM.
- Intercept routes reach a pod's own DNS, and `kind` node DNS points at the relay.
- `project.relay` exposes the relay's address.
- `kevin setup --open`.
- `examples/showcase`.

### Fixed

- Two relay routes no longer share one keep-alive connection.
- A step's output is recorded when it completes, not after the whole walk.

## v0.0.6 (2026-09-04)

### Breaking

- `proxy.listen`, `gateway_port`, and `console.listen` must be set explicitly.

### Added

- CUE package-mode loading and `@tag` mode switches.

### Fixed

- `kind` cluster reuse accounts for the proxy address.

## v0.0.5 (2026-09-04)

### Breaking

- `expose` on `kind` and `container` is a name-keyed map, not a list.

### Added

- `ExposedPort.host_port` pins a step's local forward.
- `kind`: `host_port` and resolved `extra_mounts.host_path`.
- `exec` implements `Export`, so it can move to setup scope.
- `project.dir` in the project CEL scope.

## v0.0.4 (2026-09-03)

### Breaking

- `Export` reports structured `Out` only; `Env` is removed.
- `kevin connect` is replaced by `kevin do`.

### Added

- `commands:` block and `kevin do`, replacing `kevin connect`.
- Static validation of `needs.<step>` and `setup.<name>` references.
- `container` implements `Export` (id, name, ip).
- `kind`: `extra_mounts`.
- Architecture decision records.
- Hyphenated step and plugin names.

### Fixed

- A `tls: true` upstream is verified by its real name against the kevin CA.
- `kind` reuses a persistent cluster instead of recreating it on `Up`.

## v0.0.3 (2026-09-03)

### Added

- `builtin:exec` step.
- `CallTool`, a sixth plugin RPC for plugin-exposed MCP tools.
- `project.*` CEL scope for project-level constants.
- Optional `kevin.local.cue` override file.
- `container` expose entries can route through the relay's SOCKS5 gateway.

### Fixed

- The `with` block is rendered before `Export`.

## v0.0.2 (2026-09-01)

### Breaking

- The relay always runs; the `enabled` toggle is removed.

### Added

- Release checksums are signed with minisign.
- `kevin ca install` and `kevin ca uninstall`, replacing `builtin:trust`.
- A command reference page per top-level command.
- `examples/s3-app`.

### Changed

- Setup and env scopes coexist safely across process boundaries; `setup.<name>` needs resolve through `Export`.

## v0.0.1 (2026-08-29)

Initial release.

