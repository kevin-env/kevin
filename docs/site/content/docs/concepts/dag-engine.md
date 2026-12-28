---
title: "DAG engine"
description: "How kevin orders, runs, and removes a graph of steps."
weight: 4
---

# DAG engine

The DAG engine holds a map from each step name to the names it needs. It checks the map before anything runs: an unknown name or a cycle is an error.

## Starting

`kevin run` puts the steps of both scopes in one graph. The engine runs each step in its own goroutine. A goroutine waits for the steps it needs, then runs its step: `Ensure` for a `setup` step, `Up` for an `env` step. `engine.max_parallel` limits how many steps of either scope run at once. Only `needs` edges order steps, so an `env` step that needs no `setup` step does not wait for setup.

When a step fails, the steps that depend on it, in either scope, are skipped, not failed, so the error kevin reports is the cause, not a list of failures that follow from it. Steps that do not depend on it keep running. Canceling the run, with Ctrl-C, stops new steps from starting.

A step can set `timeout` to bound `Prepare` and `Up` or `Ensure` together. If `Up` fails or is cut off by the timeout, shutdown still removes the step with the other `env` steps. A step that fails in `Prepare` never started, so shutdown does not remove it.

The engine records the outputs of every step that finished and uses them to remove the `env` steps that started.

## Removing

Teardown reverses every edge and uses the same scheduler. Steps are removed in parallel wherever the graph allows. When `kevin run` exits, it removes only the `env` steps. The `setup` steps stay until `kevin teardown`. A step that is not removed, because its `Down` failed or its inputs could not be recovered, keeps the steps it needs in place too. Independent branches are still removed.

At shutdown, the engine stops admitting reruns, cancels the ones in flight, and waits for them to return before teardown.

The wait tracks engine calls, not remote handlers. A canceled or timed-out plugin call can return while its handler continues. Later retries and best-effort cleanup can overlap that work; cleanup may leave resources behind or remove resources the handler is still using.

## Rerunning a step

A rerun starts at the named step in either scope. Each direct dependency must have a current result. When a step starts again, its result and those of its transitive dependents become unavailable as inputs. A successful rerun restores only results produced by that rerun. Intermediate steps may need to run again before their dependents can run. The console, the `rerun_step` MCP tool, and [`kevin rerun`]({{< relref "/docs/reference/commands/rerun" >}}) all start one.

The named step runs regardless of idempotence. With `cascade`, transitive dependents join if they have no current result or their type is idempotent. A selected step still needs current results from each direct dependency. An unavailable intermediate result can therefore prevent a downstream step from running.

One rerun runs at a time. A second rerun is rejected with an error instead of queuing it. A name the environment does not declare is also an error.

A step with a `watch` list starts a rerun of its own: when a watched file changes, kevin reruns the step with `cascade` on. kevin waits 300ms after the last change, so a burst of writes causes one rerun. If the step is still rerunning when another change arrives, kevin remembers that one change and reruns the step once more when the current rerun ends. If a rerun from the console, MCP, or `kevin rerun` is running, the watch tries again after one second. A failed rerun does not stop the watch.

## Step groups

A [step group]({{< relref "/docs/reference/environment-file#step-groups" >}}) adds one node to the map. The group's node needs every member. Its work is to compute the group's `outputs` from its members' outputs, with no plugin call. A member's name is not visible outside its group.
