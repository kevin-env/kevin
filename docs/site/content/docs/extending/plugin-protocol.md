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
| `Info` | Once, at start. | Returns the provider name and version, the CUE schema of the provider `config` block, an optional PNG icon (48x48 or smaller), and for each step type: the CUE schema of its `with` block, its kind (resource, action, or probe), whether it implements `Prepare`, `Ensure`, `Down`, and `Export`, and its MCP tools. |
| `Configure` | Once, before the first step of the provider. | Receives the provider `config` block, or empty config if none is set. Its environment has scope `SCOPE_UNSPECIFIED`, because it applies to steps of both scopes. |
| `Prepare` | For each step, before `Up` or `Ensure`, if the step type implements it. | Receives the request that `Up` or `Ensure` receives next, and returns the external hosts that the step can reach and its ownership keys. Creates nothing. |
| `Up` | For each env step. | Creates the step and returns its outputs. The request names the step type. |
| `Ensure` | For each setup step. | Creates or reuses the step and returns its outputs. A setup step type must implement it. |
| `Down` | For each step, on teardown, if the step type implements it. | Removes the step. The request names the step type. |
| `Export` | For `kevin do`, the MCP `export_step` tool, and `kevin teardown`, if the step type implements it. | Returns values that describe how to reach what the step created, such as `kubeconfig` and `context`. Values can be marked sensitive. |
| `CallTool` | For an MCP tool call, if the step type declares tools. | Runs a tool against a running step. The request has a `step` property that kevin adds to the tool's schema. |

`Up`, `Ensure`, and `Down` stream their responses. One call carries log lines, progress, and ownership reports; `Up` and `Ensure` also carry the final result.

kevin adds the hosts that `Prepare` returns to the proxy allowlist before it calls `Up` or `Ensure`. A successful `Prepare` on a rerun replaces the step's contribution. Failed bring-up normally clears it. For cancellation, timeout, or a lost plugin connection, kevin initially keeps it because plugin work may still need it. A later attempt or removal can replace or clear it. Successful removal clears it; failed removal leaves it in place. Global policy or other steps can still allow the same hosts. `Prepare` must not create resources, make network requests, or start workers. It must be safe to repeat and to call concurrently across instances. When `Prepare` fails, the step fails and kevin does not call `Up` or `Ensure` or create a new `Down` obligation for that attempt. A previously created instance can still require teardown.

`Prepare` declares opaque ownership keys for the entries a step will hold. kevin rejects a key declared or reported by another step in the same session before calling `Up` or `Ensure`. An undeclared reported key is accepted unless it conflicts. A conflict during `Up` or `Ensure` fails the step after the call returns. During `Down`, kevin warns about the conflict and continues removal; the `Down` error determines whether removal fails.

Use `Emitter.Own` to report `Creating` before invoking the tool, `Created` once the identity is known or the tool returns, and `Absent` only after confirming nothing exists under the key. The report does not wait for storage. A successful `Up` or `Ensure` must return the complete set of entries the step holds in `Result.Ownership`. This replaces the previously held entries, including those reported through `Emitter.Own`. Ownership records are advisory: live observations take precedence.

A canceled or timed-out `Up` or `Ensure` can still be running remotely. Later retries and best-effort shutdown cleanup can overlap the remote handler. A step's `timeout` covers `Prepare` and `Up` or `Ensure` together. When the call outlives it, kevin cancels its context, which the handler must respect.

Every lifecycle request (`Prepare`, `Ensure`, `Up`, `Down`, `Export`, and `CallTool`) carries the scope of its step: `SCOPE_SETUP` or `SCOPE_ENV`. Step requests carry the environment information they need, including the network name, the host path to the CA certificate, and the workspace path. Live service addresses such as the proxy address are available when those services are running. `Prepare`, `Up`, `Ensure`, and `CallTool` also receive upstream outputs. kevin has no callback service.

## Start sequence

1. Read the environment file and check it against the core schema.
2. Start each plugin that a step uses.
3. Call `Info` on each plugin, and collect the schemas.
4. Check each step's `with` block against the schema of its step type.
5. Call `Configure` on each plugin, with empty config if it has no `config` block.
6. Walk one DAG of the setup and env steps. For each step, call `Prepare` if the step type implements it, allow the hosts it returns, then call `Ensure` for setup or `Up` for env. A `setup.<step>` need reads that step's `Ensure` result from the same walk.

kevin checks static configuration before any step creates resources. A field containing a single expression marker is checked again after the expression resolves, before that step's `Prepare` and `Up` or `Ensure`. Other steps may already have started.

The plugin processes run until the run ends.

## Related

- [Writing a plugin]({{< relref "writing-a-plugin" >}})
- [Cross-step values]({{< relref "/docs/concepts/cross-step-values" >}}): how outputs reach other steps.
