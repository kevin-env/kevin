---
title: "Cross-step values"
description: "How a step reads another step's outputs, across scopes, and what happens when a plugin crashes."
weight: 3
---

# Cross-step values

A step publishes outputs, such as the address of a registry or the path of a kubeconfig file. Every step with that step in its `needs` gets them.

## Two paths to the outputs

A plugin gets every upstream output in its `Up` request, next to the `with` block. It also gets the containers of each upstream step, in a separate field (`UpRequest.Containers`). [`builtin:fault`]({{< relref "/docs/reference/steps/fault" >}}) uses this field to find the containers to change, with no `${...}` expression.

A `with` value can also read outputs with a `${...}` expression. kevin evaluates each expression as [CEL](https://github.com/google/cel-go) and replaces it with the result before the plugin gets the `with` block. The `needs` variable is a map from step name, to `out` or `system`, to key. `out` holds the plugin's outputs. `system` holds values kevin computes, such as relay addresses. They are separate so that a key kevin adds never conflicts with a key a plugin chose.

kevin evaluates the expressions for a step when its upstream steps are done, during the walk of the DAG. Schema validation happens once before the walk, and sees each `${...}` as a plain string. This works for any step type, builtin or third-party. See [CEL expressions]({{< relref "/docs/reference/cel-expressions" >}}).

A [step group]({{< relref "/docs/reference/environment-file#step-groups" >}}) computes its `outputs` the same way, over its members.

## Crossing scopes

An `env` step can need a `setup` step, with a `setup.` prefix: `needs: ["setup.cluster"]`. A bare name always means the same scope, so a name in both scopes is never ambiguous. The reverse is not allowed: `setup` steps exist independently of any `env` run.

`kevin run` brings up both scopes in one graph. The `env` step reads the setup step's `Ensure` result from the same run, just as it reads an `Up` result. If the setup step fails, the `env` step is skipped.

`Export` reports what a step created to a caller outside the walk. `kevin do` calls it for a command's `needs`, and the MCP `export_step` tool calls it for the step it names. `kevin teardown` calls it to recover each setup step's inputs, dependencies first, because no run holds them. `Export` has no side effects and reports current state.

An expression reads the value as `${setup.<name>.out.<key>}`, not `${needs.setup.<name>...}`. The `needs` variable has three levels, and a setup reference needs a fourth. A separate `setup` variable with the same type as `needs` keeps both typed. It also keeps a same-scope step named `setup` readable at `needs.setup.out.<key>`.

## Sensitive values

A plugin can mark an output sensitive, such as a generated password. kevin then does not write it in full to logs or the console. The mark stays with the value through `Export` and `needs`. A `${...}` expression still reads the real value, because the result goes into a `with` block, not into a display. A step that shows such a value must mark it sensitive again.

## Plugin crashes

If an `Up` or `Ensure` call fails, the step fails. Steps that need it are skipped, while independent steps keep running. On exit, kevin attempts to remove every `env` step that started, including one whose `Up` failed or timed out. A failed removal keeps its prerequisites in place, but independent branches still receive cleanup. If removal fails, kevin skips orphan cleanup and relay shutdown. It keeps the `setup` steps. A crashed plugin shows as a gRPC `Unavailable` error.

kevin does not restart a crashed plugin or resume the walk. A new run encounters the resources the failed run left behind. Builtin resource steps may reuse or replace an existing resource, depending on its scope and state. A cluster is reused only when its record shows the same settings, it has the declared number of nodes, and all its nodes are running; otherwise it is replaced. A container is reused only when it carries the hash of the declared settings and was created from the image the reference names now; otherwise it is replaced. A helm release is upgraded in place. `builtin:exec` cannot know whether a command is safe to run twice.
