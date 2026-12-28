# ADR-0009: Reality over recorded ownership

**Status:** Accepted

## Context

Persistent setup resources outlive the process that created them. A later run
must decide whether a resource that exists is its own before it reuses, updates,
or removes it. Each plugin answered alone, with marker files of its own layout:
container labels, cluster `.config` and `.creating` files, Helm `.release` and
`.installing` files. Two steps that name one target cannot see each other, and
forced teardown has nothing common to act on.

kevin's architecture rule is "no resource-state ledger": `Down` derives from live
state. Terraform shows the cost of the opposite: state that disagrees with the
world forces users to import identities and run migration steps.

## Decision

The engine keeps the ownership each step reports, as an advisory record.
Live observation always overrides it. A record whose resource is gone is
dropped, a record whose identity no longer matches grants nothing, and losing
every record leaves the environment usable. kevin has no import step and no
migration step. A plugin decides ownership in this order: a native mark on the
resource, a generated name, the engine's record, otherwise the resource is
foreign. The container, kubernetes and helm plugins act on a name the same
way in every scope: they adopt a resource that matches the declared settings,
and replace or take over any other, so the record only decides whether a
cluster matches.

The engine compares ownership keys without knowing what they name. Only the
current run causes a conflict. Two steps that both declare one key conflict
before the second mutates anything: it fails after `Prepare`, with both steps
named. A step also fails there when another step already reported the key
without declaring it. A recorded entry never
blocks a step by itself: an entry that a step did not declare in this run is
only evidence for that step. The record of a step that this run does not
declare, such as one of another set of tags, is kept as it is, and is dropped
when that step's `Down` succeeds.

A step that reports a key it did not declare is checked at that moment against
this run's declarations and reports. A conflict fails the step when its call
returns, with both steps named.

A step that hits a conflict, on a declaration or on a report, keeps no entry for
that key, whether the entry is from this run or an earlier one. Its `Down` then
decides from live evidence, and the record cannot authorize it to remove what
the other step is creating.

The identity of an entry is a set of immutable ids. Their order and duplicates
carry no meaning.

A step reports ownership in two parts, before the tool is called and after it
returns, so a crash keeps evidence. A step that confirms that nothing exists
reports the entry as absent, and the engine removes it.

## Why

A shared mechanism removes the per-plugin marker files, catches a collision in
one generic rule, and gives forced teardown one place to look. Bounding the
record by "reality wins" keeps the property that made the no-ledger rule worth
having: nothing on disk can make kevin act against what exists, and nothing on
disk is required to recover.

**DO** record an opaque key and an immutable identity, then re-observe:
```go
owned := Ownership{Key: "helm:" + target, Identity: []string{releaseUID}}
// Decide from the live resource first; use the record only to add evidence.
```

**DO NOT** treat the record as the source of truth:
```go
if !ledger.Has(key) {
	return ErrMustImport // the user now has to repair a record to proceed
}
```
