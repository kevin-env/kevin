// Package dag implements a Directed Acyclic [Graph] (DAG).
// This package implements the pure DAG algorithm.
// It also exposes methods to Walk and Sort the graph.
package dag

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
)

// NodeFunc is run on each node in a graph Walk.
// The key of the node as well as the results of its dependencies are passed to the function.
// The T returned will thus be made available to this node's dependents.
// Returning an error from a NodeFunc will prevent dependent nodes from being visited.
type NodeFunc[K comparable, T any] func(ctx context.Context, key K, deps map[K]T) (T, error)

// Graph is a Directed Acyclic [Graph] (DAG) whose nodes are identified by K.
type Graph[K comparable] struct {
	needs map[K][]K
	cmp   func(a, b K) int
}

// New builds a graph from a map. The key is a node, and the value is the
// nodes that it depends on. New copies the map, so the caller can reuse it.
// cmp orders nodes, which makes traversal and diagnostics deterministic.
func New[K comparable](needs map[K][]K, cmp func(a, b K) int) *Graph[K] {
	g := &Graph[K]{needs: make(map[K][]K, len(needs)), cmp: cmp}
	for key, deps := range needs {
		g.needs[key] = append([]K(nil), deps...)
	}
	return g
}

// Steps returns every node, in the order of the graph's comparison function.
func (g *Graph[K]) Steps() []K {
	keys := make([]K, 0, len(g.needs))
	for key := range g.needs {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, g.cmp)
	return keys
}

// TopoSort returns every node in a dependency order: a node never
// precedes one it needs. Ties break by the comparison function, so the result
// is deterministic. A cycle leaves the nodes involved in it off the end of
// the result; Validate is what reports a cycle as an error.
func (g *Graph[K]) TopoSort() []K {
	remaining := make(map[K]int, len(g.needs))
	for key, deps := range g.needs {
		remaining[key] = len(deps)
	}
	dependents := make(map[K][]K, len(g.needs))
	for key, deps := range g.needs {
		for _, dep := range deps {
			dependents[dep] = append(dependents[dep], key)
		}
	}

	keys := g.Steps() // fixed scan order
	done := make(map[K]bool, len(keys))
	order := make([]K, 0, len(keys))
	for len(order) < len(keys) {
		progressed := false
		for _, key := range keys {
			if done[key] || remaining[key] > 0 {
				continue
			}
			done[key] = true
			order = append(order, key)
			for _, dependent := range dependents[key] {
				remaining[dependent]--
			}
			progressed = true
		}
		if !progressed {
			break
		}
	}
	return order
}

// Validate reports an unknown dependency and reports a cycle.
func (g *Graph[K]) Validate() error {
	for _, key := range g.Steps() {
		for _, dep := range g.needs[key] {
			if _, ok := g.needs[dep]; !ok {
				return fmt.Errorf("dag: step %q needs %q: %w", fmt.Sprint(key), fmt.Sprint(dep), ErrUnknownStep)
			}
		}
	}
	return g.checkCycles()
}

// checkCycles runs the Kahn algorithm.
// It reports the nodes that have no valid order.
func (g *Graph[K]) checkCycles() error {
	remaining := make(map[K]int, len(g.needs))
	for key, deps := range g.needs {
		remaining[key] = len(deps)
	}
	// The dependents map lists, for each node, the nodes that wait on it.
	dependents := make(map[K][]K, len(g.needs))
	for key, deps := range g.needs {
		for _, dep := range deps {
			dependents[dep] = append(dependents[dep], key)
		}
	}
	queue := make([]K, 0, len(remaining))
	for key, n := range remaining {
		if n == 0 {
			queue = append(queue, key)
		}
	}
	settled := 0
	for len(queue) > 0 {
		key := queue[0]
		queue = queue[1:]
		settled++
		for _, dependent := range dependents[key] {
			remaining[dependent]--
			if remaining[dependent] == 0 {
				queue = append(queue, dependent)
			}
		}
	}
	if settled != len(g.needs) {
		stuck := make([]K, 0, len(g.needs)-settled)
		for key, n := range remaining {
			if n > 0 {
				stuck = append(stuck, key)
			}
		}
		slices.SortFunc(stuck, g.cmp)
		names := make([]string, len(stuck))
		for i, key := range stuck {
			names[i] = fmt.Sprint(key)
		}
		return &CycleError{Steps: names}
	}
	return nil
}

// Reverse returns a graph with every edge inverted. A node in the new graph
// runs only after every node that depends on it is complete.
func (g *Graph[K]) Reverse() *Graph[K] {
	needs := make(map[K][]K, len(g.needs))
	for key := range g.needs {
		needs[key] = nil
	}
	for key, deps := range g.needs {
		for _, dep := range deps {
			needs[dep] = append(needs[dep], key)
		}
	}
	return &Graph[K]{needs: needs, cmp: g.cmp}
}

// Dependents returns every node that transitively needs key - the nodes
// that would be skipped if key failed. The result excludes key itself.
func (g *Graph[K]) Dependents(key K) []K {
	direct := g.Reverse().needs
	seen := map[K]bool{key: true}
	queue := slices.Clone(direct[key])
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		if seen[next] {
			continue
		}
		seen[next] = true
		queue = append(queue, direct[next]...)
	}
	delete(seen, key)
	out := make([]K, 0, len(seen))
	for node := range seen {
		out = append(out, node)
	}
	slices.SortFunc(out, g.cmp)
	return out
}

// result records what happened to one node. A node that never ran keeps ran
// false and err nil.
type result[T any] struct {
	ran bool
	out T
	err error
}

// Walk runs every node in dependency order. Nodes that do not depend on each
// other run at the same time, up to maxParallel of them at once - 0 means no
// limit.
//
// A node that fails does not cancel the others. Walk skips every node that
// transitively depends on it, lets unrelated nodes finish, and reports the
// errors of all failed nodes joined in node order. Only canceling ctx stops
// the walk as a whole; nodes not yet started are then skipped without an
// error.
//
// The returned map holds the outputs of every node that is complete, even when
// Walk returns an error.
func Walk[K comparable, T any](ctx context.Context, g *Graph[K], fn NodeFunc[K, T], maxParallel int) (map[K]T, error) {
	return walk(ctx, g, fn, nil, nil, maxParallel)
}

// WalkFrom re-runs the nodes named in run, calling fn for each. A node not
// named in run is treated as already complete: its recorded output, from
// prior, is published immediately for any dependent that IS in run. A node
// that is neither in run nor has an entry in prior is skipped, the same way
// Walk skips a dependent of a failed node. maxParallel is as in Walk.
func WalkFrom[K comparable, T any](ctx context.Context, g *Graph[K], run map[K]bool, prior map[K]T, fn NodeFunc[K, T], maxParallel int) (map[K]T, error) {
	return walk(ctx, g, fn, run, prior, maxParallel)
}

// waitForDeps blocks until every dependency of key is done, and collects
// their outputs. ok is false when ctx is canceled or a dependency did not
// run - the caller must then skip key without an error, the same way Walk
// skips a dependent of a failed node.
func waitForDeps[K comparable, T any](ctx context.Context, g *Graph[K], key K, done map[K]chan struct{}, mu *sync.Mutex, resultsMap map[K]result[T]) (map[K]T, bool) {
	deps := make(map[K]T, len(g.needs[key]))
	for _, dep := range g.needs[key] {
		select {
		case <-done[dep]:
		case <-ctx.Done():
			return nil, false
		}
		mu.Lock()
		up := resultsMap[dep]
		mu.Unlock()
		if !up.ran {
			return nil, false
		}
		deps[dep] = up.out
	}
	if err := ctx.Err(); err != nil {
		return nil, false
	}
	return deps, true
}

// walk implements both Walk and WalkFrom. only == nil means every node is in
// scope, the behavior Walk needs; otherwise a node not in only short-circuits
// to its prior output (or a skip, if it has none) instead of calling fn.
// maxParallel caps how many nodes run at once - 0 means no limit.
func walk[K comparable, T any](ctx context.Context, g *Graph[K], fn NodeFunc[K, T], only map[K]bool, prior map[K]T, maxParallel int) (map[K]T, error) {
	if err := g.Validate(); err != nil {
		return nil, err
	}

	done := make(map[K]chan struct{}, len(g.needs))
	for key := range g.needs {
		done[key] = make(chan struct{})
	}

	var mu sync.Mutex
	resultsMap := make(map[K]result[T], len(g.needs))

	finish := func(key K, o result[T]) {
		mu.Lock()
		resultsMap[key] = o
		mu.Unlock()
		close(done[key])
	}

	// sem gates only fn, not waitForDeps - a node blocked on a dependency
	// holds no slot, so it can't starve that dependency of the slot it
	// needs to run and start (launch order isn't topological order).
	var sem chan struct{}
	if maxParallel > 0 {
		sem = make(chan struct{}, maxParallel)
	}

	keys := g.Steps()
	var wg sync.WaitGroup
	for _, key := range keys {
		wg.Go(func() {
			if only != nil && !only[key] {
				out, ok := prior[key]
				finish(key, result[T]{ran: ok, out: out})
				return
			}

			deps, ok := waitForDeps(ctx, g, key, done, &mu, resultsMap)
			if !ok {
				// Report no error here. The node that failed reports it,
				// and a cascade would hide the root cause.
				finish(key, result[T]{})
				return
			}

			if sem != nil {
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					finish(key, result[T]{})
					return
				}
			}

			out, err := fn(ctx, key, deps)
			if err != nil {
				finish(key, result[T]{err: fmt.Errorf("dag: step %q: %w", fmt.Sprint(key), err)})
				return
			}
			finish(key, result[T]{ran: true, out: out})
		})
	}
	wg.Wait()

	outputs := make(map[K]T, len(resultsMap))
	var errs []error
	for _, key := range keys {
		o := resultsMap[key]
		if o.ran {
			outputs[key] = o.out
		}
		if o.err != nil {
			errs = append(errs, o.err)
		}
	}
	return outputs, errors.Join(errs...)
}
