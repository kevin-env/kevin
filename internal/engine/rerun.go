package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/dag"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/run/session"
)

// rerunGate admits reruns until shutdown, which cancels the ones in flight and
// waits for them.
type rerunGate struct {
	mu     sync.Mutex
	closed bool
	next   int
	active map[int]context.CancelFunc
	wg     sync.WaitGroup
}

// admit returns a context that ends with ctx or when the gate stops, and the
// func a rerun calls when it returns.
func (g *rerunGate) admit(ctx context.Context) (context.Context, func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil, nil, session.ErrShuttingDown
	}
	if g.active == nil {
		g.active = make(map[int]context.CancelFunc)
	}
	ctx, cancel := context.WithCancel(ctx)
	id := g.next
	g.next++
	g.active[id] = cancel
	g.wg.Add(1)
	return ctx, func() {
		g.mu.Lock()
		delete(g.active, id)
		g.mu.Unlock()
		cancel()
		g.wg.Done()
	}, nil
}

// stop rejects further reruns, cancels those in flight, and waits for them. It
// can be called more than once.
func (g *rerunGate) stop() {
	g.mu.Lock()
	g.closed = true
	for _, cancel := range g.active {
		cancel()
	}
	g.mu.Unlock()
	g.wg.Wait()
}

// Resolve returns the identity of the step or group that selector names, in
// either scope. A selector that names nothing is [session.ErrUnknownStep], and
// a bare name that both scopes use is [config.ErrAmbiguousSelector].
func (r *run) Resolve(selector string) (config.StepID, error) {
	id, err := r.cfg.ResolveSelector(selector)
	if errors.Is(err, config.ErrUnknownSelector) {
		return config.StepID{}, fmt.Errorf("%s: %w", selector, session.ErrUnknownStep)
	}
	return id, err
}

// resolveStep resolves selector to a step, not a group, of either scope that
// this command acts on. Any other selector that resolves is
// [session.ErrUnknownStep].
func (r *run) resolveStep(selector string) (config.StepID, error) {
	id, err := r.Resolve(selector)
	if err != nil {
		return config.StepID{}, err
	}
	if r.graph == nil {
		return config.StepID{}, fmt.Errorf("%s: %w", selector, session.ErrUnknownStep)
	}
	if _, ok := r.graph.step(id); !ok {
		return config.StepID{}, fmt.Errorf("%s: %w", selector, session.ErrUnknownStep)
	}
	return id, nil
}

// RerunStep re-executes the step that selector names, through the same
// dispatch as the initial walk: Ensure for a setup step, Up for an env step.
// With cascade false, only that step runs. With cascade true, its transitive
// dependents, in either scope, are re-run too: a dependent that has no
// current result always joins; one that has joins only when its step type is
// idempotent. The named step itself always runs, regardless of its own
// idempotent flag - it was targeted directly.
//
// Every dependent of a rerun step loses its current result when the rerun
// starts. A selected step whose dependency has no current result does not
// run, and RerunStep reports session.ErrMissingDependency; for the named step itself
// that is decided before anything runs.
//
// One rerun runs at a time. A second is refused with [session.ErrStepBusy], so
// two walks never build a step from inputs the other has since replaced.
func (r *run) RerunStep(ctx context.Context, selector string, cascade bool) error {
	_, err := r.rerunStep(ctx, selector, cascade)
	return err
}

// rerunStep is RerunStep, and also reports whether the walk started, so a
// caller can tell a refused rerun from one that ran and then skipped a
// dependent.
func (r *run) rerunStep(ctx context.Context, selector string, cascade bool) (bool, error) {
	ctx, release, err := r.reruns.admit(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	if !r.rerunMu.TryLock() {
		name := selector
		if id, resolveErr := r.resolveStep(selector); resolveErr == nil {
			name = id.String()
		}
		return false, fmt.Errorf("%s: %w: another rerun is running", name, session.ErrStepBusy)
	}
	defer r.rerunMu.Unlock()
	id, err := r.resolveStep(selector)
	if err != nil {
		return false, err
	}

	before := make(map[config.StepID]session.State)
	for _, s := range r.store.Snapshot().Steps {
		before[s.ID()] = s.State
	}
	g := r.graph.dag()
	plan, err := r.planRerun(g, id, cascade)
	if err != nil {
		return false, err
	}
	toRun, prior := plan.run, plan.prior

	ids := make([]config.StepID, 0, len(toRun))
	for node := range toRun {
		ids = append(ids, node)
	}

	results, err := dag.WalkFrom(ctx, g, toRun, prior, r.upNode, r.cfg.Engine.MaxParallel)
	r.markSkipped(ids, results, before)
	if err == nil && ctx.Err() == nil {
		slices.SortFunc(ids, config.CompareStepID)
		for _, selected := range ids {
			if _, ok := results[selected]; !ok {
				return true, fmt.Errorf("engine: rerun %q: %w", r.label(selected), session.ErrMissingDependency)
			}
		}
	}
	return true, errors.Join(err, ctx.Err())
}

// rerunPlan is what one rerun walks: the nodes it runs, and the current
// results the rest of the graph feeds them.
type rerunPlan struct {
	run   map[config.StepID]bool
	prior map[config.StepID]output.Map
}

// planRerun selects the nodes a rerun of id runs. A node outside the rerun
// that consumes one inside it is invalidated as soon as the rerun starts, so
// it feeds nothing: prior leaves it out. A rerun of id whose own dependency
// has no current result is session.ErrMissingDependency.
func (r *run) planRerun(g *dag.Graph[config.StepID], id config.StepID, cascade bool) (rerunPlan, error) {
	current := r.state.Current()
	toRun := map[config.StepID]bool{id: true}
	if cascade {
		for _, dep := range g.Dependents(id) {
			if _, ok := current[dep]; !ok || r.idempotent(dep) {
				toRun[dep] = true
			}
		}
	}
	prior := maps.Clone(current)
	for node := range toRun {
		for _, dep := range g.Dependents(node) {
			if !toRun[dep] {
				delete(prior, dep)
			}
		}
	}
	for _, dep := range r.graph.needs[id] {
		if _, ok := prior[dep]; !ok {
			return rerunPlan{}, fmt.Errorf("engine: rerun %q: %w", r.label(id), session.ErrMissingDependency)
		}
	}
	return rerunPlan{run: toRun, prior: prior}, nil
}

// idempotent reports whether the node id names is safe to bring up again: a
// group always is, a step when its step type declares it.
func (r *run) idempotent(id config.StepID) bool {
	if _, ok := r.graph.group(id); ok {
		return true
	}
	cfgStep, _ := r.graph.step(id)
	ref := cfgStep.Uses
	return stepIdempotent(r.caps[ref.Plugin], ref.Step)
}

// markSkipped marks Skipped each considered node the walk did not reach, unless
// it was Failed or Running before the walk or has changed state since.
func (r *run) markSkipped(considered []config.StepID, results map[config.StepID]output.Map, before map[config.StepID]session.State) {
	for _, id := range considered {
		if _, ok := results[id]; ok {
			continue
		}
		state, ok := before[id]
		if !ok || state == session.Failed || state == session.Running {
			continue
		}
		r.store.SetStepIfState(id, state, session.Skipped, "")
	}
}
