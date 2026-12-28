# Persistent setup and session lifecycle

kevin runs one dependency graph that holds persistent `setup` steps and
disposable `env` steps. A repeated run reuses a setup resource that matches
its declaration. Normal exit removes the `env` steps and keeps the `setup`
resources. Only `kevin teardown` removes setup. Lifecycle retries and cleanup
are best effort, because kevin is a local development tool and the declared
state matters more than old data.

## Scopes and the graph

- `setup {}` and `env {}` are separate blocks. Every setup step is persistent
  and every env step is session-scoped.
- A step is identified by its scope and name, `setup.<name>` or `env.<name>`.
  An `env` step may name a `setup` step in `needs` as `setup.<name>`, never the
  other way round. The same step name can exist in both scopes. Generated
  resource names include the scope, so the two never collide.
- `kevin run` builds one graph of both scopes. Dependencies, not scope, order
  the work. It brings each setup step up with `Prepare` then `Ensure`, and each
  env step with `Prepare` then `Up`, with one proxy, relay, console, and set of
  plugin processes.
- A failed step skips the steps that need it. Independent branches continue.
  On exit `run` attempts to remove the env steps in reverse dependency order and
  keeps setup, also after a failure.
- `kevin setup` walks only the setup steps and removes nothing. `kevin
  teardown` removes the declared setup steps in reverse dependency order,
  recovering each step's inputs from the `Export` of its dependencies. A step
  whose inputs cannot be recovered is not removed, and neither is anything it
  needs. Independent branches are still removed. Removing a setup step that
  does not exist is not an error.

## One rule for resources

`Ensure` and `Up` do the same thing to a resource, and so does `Down`. A
resource under the step's name is adopted when it matches what the step
declares. Any other resource there, whoever made it and whether the name is
generated or pinned by the user, is replaced or taken over. `Down` removes
whatever is under the name. The scopes differ only in how long the resource
lives.

| Step | Matches when | Otherwise |
|:-----|:-------------|:----------|
| `container` | it carries the hash of the declared settings and was created from the image that the reference names now, by image ID | removed and created again |
| `kubernetes` | the record shows the same settings and proxy address, and its nodes are the declared number and all running | deleted and created again |
| `helm` | not asked | `helm upgrade --install`, which upgrades a release that has the name |
| `exec` | its `check` exits 0 in setup | its `check` exits 1: the command runs. Any other exit fails |
| `kubectl` | not asked | the manifests are applied |

A stopped matching container is started. A cluster that is stopped, partial, or
has the wrong number of nodes is replaced. The ownership record has a small
part in this. See [ownership.md](ownership.md).

## Protocol and engine

The plugin protocol has eight RPCs: `Info`, `Configure`, `Prepare`, `Ensure`,
`Up`, `Down`, `Export`, and `CallTool`. A step type that supports setup must
implement `Ensure`. There is no fallback to `Up` for setup. `Up`, `Ensure`, and
`Down` stream logs, progress, and ownership reports.

The SDK gates overlapping `Ensure` handlers only. The engine coordinates
lifecycle operations itself: after a remote result that is ambiguous, such as a
canceled or timed-out call, it blocks reruns, setup mutations, and orphan
cleanup. Shutdown still attempts `Down` for env steps, which can overlap a
remote handler that has not finished. That is best effort.

`Down` is derived from live state, with no ledger, so it survives a crash in the
middle of a run. Container engine resources carry `kevin.project`,
`kevin.scope`, and `kevin.urn` labels.

## Non-goals

- Importing or migrating existing resources.
- Fencing two kevin processes that use one environment.
- Services as a configuration block.
- Removing a persistent resource by anything but its exact name.
