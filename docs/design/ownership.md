# Ownership of persistent resources

A persistent resource outlives the process that made it, so a later run decides
from what exists whether to reuse, replace, or remove it. The decision is in
[ADR-0009](../adr/0009-reality-over-records.md). This page describes the
mechanism.

## Rule

Reality wins. What exists on the machine is the only authority on whether a
resource exists, what state it is in, and what identity it has. A record of
what a step created is a hint. Losing every record never blocks a run, and
there is no import step and no migration step.

## What each step does with it

| Step | Declares a key | Reports entries | Reads the record |
|:-----|:---------------|:----------------|:-----------------|
| `container` | `container/<name>` | no | no |
| `helm` | `helm/release/<cluster digest>/<namespace>/<release>` | no | no |
| `kubernetes` | `kubernetes/cluster/<driver>/<name>` | yes | yes |

Only the kubernetes step needs the record. A cluster created from one set of
settings must not be reused for another, and nothing on the cluster says which
settings it came from. The entry holds the node container IDs and
`fingerprint:<sha256>` of the settings. A live cluster is kept only when an
entry names every live node and carries the fingerprint of the settings now. No
entry, a stale one, a `creating` entry, or another fingerprint means the
cluster is deleted and created again.

The container step reads the `kevin.spec` label and the image ID of the live
container. The helm step runs `helm upgrade --install` whatever exists. Neither
needs the record, so they declare a key and nothing else. The declaration is
what lets the engine reject two steps that name one resource.

## Protocol

An entry is an opaque key, an identity (a set of immutable ids, stored sorted
and without duplicates, possibly empty), and a state: `creating`, `created`, or
`absent`. `absent` means the step confirmed that the resource does not exist.
It removes the entry the step holds under the key, and is never recorded.

- `Prepare` names the keys the step will hold. It runs before `Up` and `Ensure`
  and creates nothing, so the engine rejects a conflicting key before the second
  step mutates anything.
- While `Up` or `Ensure` runs, a step sends an entry before it calls its tool
  (`creating`) and again once it knows the identity (`created`). The report is
  one-way. The result carries the final set, which replaces the step's entries.
- A request carries the entries the engine holds for that step and no other
  step's. After a successful `Down` the engine forgets them.
- The record is `ownership.json` in the environment's state directory, replaced
  atomically. Its version is 2. A file that is missing, unreadable, corrupt, or
  of another version is empty.

## Conflicts

Only the current run causes a conflict. The engine compares the declarations
and reports of the steps of both scopes, in memory.

- Two steps that declare one key conflict. The second fails after its `Prepare`
  and the error names both steps and the key.
- A step fails after its `Prepare` when it declares a key that another step
  already reported without declaring it.
- A step that reports a key it did not declare is checked at that moment. A
  conflict fails the reporting step when its call returns, and the entry is not
  recorded.
- A step that hits a conflict keeps no entry for that key, including one from
  an earlier run, so its `Down` cannot use the record to remove what the other
  step is creating. During `Down` a conflict is a warning and removal
  continues.
- An entry never blocks a step by itself. The record of a step that this run
  does not declare, such as one of another set of tags or another named
  environment, is kept unchanged. It is dropped when that step's `Down`
  succeeds.

## Down

`Down` is derived from live state and is idempotent. The container, kubernetes,
and helm steps remove whatever is under the step's name, in either scope. A
name is generated from project, scope, and step, or pinned by the user with
`name:` or a release name. Either way the step replaces or takes over a
resource there, so it removes one there.

## Non-goals

- Recording anything a tool reports live: node lists, release revisions,
  container state.
- Recording kubectl objects. kubectl stays the user's explicit authority over
  the objects its manifests declare.
- Fencing against another kevin process or another client creating the same
  name.
