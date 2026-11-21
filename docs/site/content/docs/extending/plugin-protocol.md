---
title: "The plugin protocol"
weight: 2
---

# The plugin protocol

kevin and a plugin talk over gRPC. The Go `plugin` package implements this protocol. A plugin in another language implements the service directly. The builtin step types use the same protocol: kevin starts them as `kevin plugin run <name>`.

One plugin process serves every step type of its provider.

## Methods

| Method | Called | Does |
|:-------|:-------|:-----|
| `Info` | Once, at start. | Returns the provider name and version, the CUE schema of the provider `config` block, an optional PNG icon (48x48 or smaller), and for each step type: the CUE schema of its `with` block, its kind (resource, action, or probe), whether it implements `Prepare`, `Down`, and `Export`, and its MCP tools. |
| `Configure` | Once, before the first step of the provider. | Receives the provider `config` block, or empty config if none is set. |
| `Prepare` | For each step, before `Up`, if the step type implements it. | Receives the request that `Up` receives next, and returns the external hosts that the step can reach. Creates nothing. |
| `Up` | For each step. | Creates the step and returns its outputs. The request names the step type. |
| `Down` | For each step, on teardown, if the step type implements it. | Removes the step. The request names the step type. |
| `Export` | For a `setup.<step>` need, `kevin do`, and the MCP `export_step` tool, if the step type implements it. | Returns values that describe how to reach what the step created, such as `kubeconfig` and `context`. Values can be marked sensitive. |
| `CallTool` | For an MCP tool call, if the step type declares tools. | Runs a tool against a running step. The request has a `step` property that kevin adds to the tool's schema. |

`Up` and `Down` stream their responses. One call carries log lines, progress, and the final result.

kevin adds the hosts that `Prepare` returns to the proxy allowlist before it calls `Up`. A successful `Prepare` on a rerun replaces the step's contribution. Failed bring-up normally clears it, but cancellation, timeout, or a lost plugin connection can leave it in place because plugin work may still need it. Successful removal clears it; failed removal leaves it in place. Global policy or other steps can still allow the same hosts. `Prepare` must not create resources, make network requests, or start workers. It must be safe to repeat and to call concurrently across instances. When `Prepare` fails, the step fails and kevin does not call `Up` or create a new `Down` obligation for that attempt. A previously created instance can still require teardown.

`Down` also runs for a step whose `Up` was still running when the run was canceled. If there was no prior successful run, that request carries no outputs, and the step can be absent or only partly created. Otherwise it carries the previously recorded outputs.

A step can also set a `timeout`, which covers `Prepare` and `Up` together. When `Up` outlives it, kevin cancels the context passed to `Up`, so `Up` must respect its context. The step then gets the same `Down` request.

Step requests carry the environment information they need, including the network name, the host path to the CA certificate, and the workspace path. Live service addresses such as the proxy address are available when those services are running. `Prepare`, `Up`, and `CallTool` also receive upstream outputs. kevin has no callback service.

## Start sequence

1. Read the environment file and check it against the core schema.
2. Start each plugin that a step uses.
3. Call `Info` on each plugin, and collect the schemas.
4. Check each step's `with` block against the schema of its step type.
5. Call `Configure` on each plugin, with empty config if it has no `config` block.
6. Walk the DAG. For each step, call `Prepare` if the step type implements it, allow the hosts it returns, then call `Up`. For a `setup.<step>` need, call that step's `Export` instead.

kevin checks static configuration before any step creates resources. A field containing a single expression marker is checked again after the expression resolves, before that step's `Prepare` and `Up`. Other steps may already have started.

The plugin processes run until the run ends.

## Related

- [Writing a plugin]({{< relref "writing-a-plugin" >}})
- [Cross-step values]({{< relref "/docs/concepts/cross-step-values" >}}): how outputs reach other steps.
