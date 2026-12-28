package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/dag"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/step"
	"github.com/kevin-env/kevin/internal/uerr"
)

// down removes the nodes of scope that started, or that Teardown recovered,
// in reverse dependency order. A node whose Down failed or whose inputs are
// missing keeps everything it needs in place too; independent branches are
// still removed.
func (r *run) down(ctx context.Context, scope config.Scope) error {
	evidence := r.state.Evidence()
	targets := make(map[config.StepID]output.Map, len(evidence))
	for id, out := range evidence {
		if id.Scope == scope {
			targets[id] = out
		}
	}
	if len(targets) == 0 {
		return nil
	}

	// Walk only the nodes in targets, in reverse dependency order: a node absent
	// from it never ran, or failed on its own.
	needs := r.downNeeds(targets)
	results, err := dag.Walk(ctx, dag.New(needs, config.CompareStepID).Reverse(), func(ctx context.Context, id config.StepID, _ map[config.StepID]output.Map) (output.Map, error) {
		return r.downStep(ctx, id, needs[id], targets)
	}, r.cfg.Engine.MaxParallel)
	if len(results) < len(needs) && ctx.Err() != nil {
		err = errors.Join(err, fmt.Errorf("engine: teardown incomplete: %w", ctx.Err()))
	}
	return err
}

// downNeeds builds down's reduced needs map: only the nodes in targets, each
// with only the needs edges among those.
func (r *run) downNeeds(targets map[config.StepID]output.Map) map[config.StepID][]config.StepID {
	needs := make(map[config.StepID][]config.StepID, len(targets))
	for id := range targets {
		var deps []config.StepID
		for _, dep := range r.graph.needs[id] {
			if _, ok := targets[dep]; ok {
				deps = append(deps, dep)
			}
		}
		needs[id] = deps
	}
	return needs
}

// downStep removes one step or group, the dag.NodeFunc down's reversed walk
// runs per node. deps is the node's own downNeeds entry, and results holds
// the outputs each node published.
func (r *run) downStep(ctx context.Context, id config.StepID, deps []config.StepID, results map[config.StepID]output.Map) (output.Map, error) {
	name := r.label(id)
	if _, ok := r.graph.group(id); ok {
		r.store.SetStep(id, session.Removed, "")
		return nil, nil //nolint:nilnil // a nil output.Map is a valid empty result, not the caller ever mistaking it for "not found"
	}

	r.clearFaults(ctx, id)

	cfgStep, _ := r.graph.step(id)
	ref := cfgStep.Uses
	client := r.plugins[ref.Plugin]

	if !stepImplementsDown(r.caps[ref.Plugin], ref.Step) {
		r.clearRoutes(ctx, id)
		r.store.SetStep(id, session.Removed, "")
		return nil, nil //nolint:nilnil // a nil output.Map is a valid empty result, not the caller ever mistaking it for "not found"
	}

	with, retained := r.state.CleanupConfig(id)
	var renderErr error
	if !retained {
		depOutputs := make(map[config.StepID]output.Map, len(deps))
		for _, dep := range deps {
			depOutputs[dep] = results[dep]
		}
		// Setup dependencies are not removed with env steps.
		evidence := r.state.Evidence()
		for _, dep := range r.graph.needs[id] {
			if out, ok := evidence[dep]; ok && dep.Scope != id.Scope {
				depOutputs[dep] = out
			}
		}
		with, renderErr = r.renderWith(id, cfgStep, r.inputsFor(id, depOutputs))
	}
	if renderErr != nil {
		err := r.withoutOutputs(id, renderErr)
		r.emit(name, "teardown failed: "+uerr.Display(err))
		r.store.SetStep(id, session.Failed, uerr.Display(err))
		return nil, err
	}

	estimate, _ := r.timings.EstimateDown(id, ref.String())
	start := time.Now()
	stop := r.trackProgress(ctx, id, estimate)
	defer stop()

	r.emit(name, "down")
	r.store.SetStep(id, session.Removing, "")

	events := r.onEvent(id)
	downErr := client.Down(ctx, step.DownRequest{
		Step:      id.Name,
		Type:      ref.Step,
		Env:       r.envFor(id),
		Config:    with,
		Outputs:   results[id],
		Ownership: r.ownership.Entries(id),
	}, events)
	// Removal goes on: failing it here would keep what the step was asked to
	// remove.
	if conflict := events.ownershipConflict(); conflict != nil {
		r.emit(name, "warning: "+conflict.Error())
	}
	if downErr != nil {
		downMsg := uerr.Display(downErr)
		r.emit(name, "teardown failed: "+downMsg)
		r.store.SetStep(id, session.Failed, downMsg)
		return nil, downErr
	}
	r.ownership.Forget(id)
	r.clearRoutes(ctx, id)
	r.emit(name, "removed")
	r.store.SetStep(id, session.Removed, "")
	r.timings.RecordDown(ctx, id, ref.String(), time.Since(start))
	return nil, nil //nolint:nilnil // a nil output.Map is a valid empty result, not the caller ever mistaking it for "not found"
}

// withoutOutputs names the failed Exports behind err, the failure of id's
// with block or Export, when id has dependencies Teardown could not export.
func (r *run) withoutOutputs(id config.StepID, err error) error {
	var causes []string
	for _, dep := range r.graph.needs[id] {
		if exportErr, ok := r.unexported[dep]; ok {
			causes = append(causes, r.label(dep)+": "+uerr.Display(exportErr))
		}
	}
	if len(causes) == 0 {
		return err
	}
	slices.Sort(causes)
	return fmt.Errorf("engine: %s: no outputs from %s: %w", r.label(id), strings.Join(causes, "; "), err)
}
