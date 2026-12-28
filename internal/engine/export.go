package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/step"
)

// Export asks the plugin of the step that selector names how to reach what it
// created, against this session's already-running plugin client. Its inputs
// are the current results of its dependencies in this session.
func (r *run) Export(ctx context.Context, selector string) (output.Map, error) {
	id, err := r.resolveStep(selector)
	if errors.Is(err, session.ErrUnknownStep) {
		return nil, fmt.Errorf("engine: no step named %q", selector)
	}
	if err != nil {
		return nil, err
	}
	cfgStep, _ := r.graph.step(id)
	ref := cfgStep.Uses
	client, ok := r.plugins[ref.Plugin]
	if !ok {
		return nil, fmt.Errorf("engine: plugin %q not loaded", ref.Plugin)
	}
	with, err := r.renderWith(id, cfgStep, r.inputsFor(id, r.currentDeps(id)))
	if err != nil {
		return nil, err
	}
	resp, err := client.Export(ctx, step.ExportRequest{
		Step: id.Name, Type: ref.Step, Env: r.envFor(id), Config: with,
		Ownership: r.ownership.Entries(id),
	})
	if err != nil {
		return nil, fmt.Errorf("engine: export %s: %w", id.Name, err)
	}
	return resp.Out, nil
}

// currentDeps returns the current results of the dependencies of id. A
// dependency with no valid result is absent.
func (r *run) currentDeps(id config.StepID) map[config.StepID]output.Map {
	current := r.state.Current()
	deps := make(map[config.StepID]output.Map, len(r.graph.needs[id]))
	for _, dep := range r.graph.needs[id] {
		if out, ok := current[dep]; ok {
			deps[dep] = out
		}
	}
	return deps
}

// stepExports reports whether info's step type name implements Export.
func stepExports(info launcher.Info, name string) bool {
	st, _ := info.Step(name)
	return st.Export
}

// exportedStep is what exportCrossScopeStep resolves for one setup-scope
// step: its Outputs (the "setup" CEL variable and cross-scope Deps use
// this) and its Containers (UpRequest.Containers uses this) - one Export
// call answers both.
type exportedStep struct {
	Outputs    output.Map
	Containers []step.Container
}

// exportCrossScopeStep asks a setup-scope step's plugin how to reach what
// it created - the same request Export makes against this session's
// already-running plugin, sent with the setup step's own unrendered with
// block, the same as Export. setupName is the name
// with the "setup." prefix already stripped.
func (r *run) exportCrossScopeStep(ctx context.Context, setupName string) (exportedStep, error) {
	v, err, _ := r.exportGroup.Do(setupName, func() (any, error) {
		if grp, ok := r.cfg.Groups(config.ScopeSetup)[setupName]; ok {
			return r.doExportCrossScopeGroup(ctx, setupName, grp)
		}
		return r.doExportStep(ctx, config.ScopeSetup, setupName)
	})
	if err != nil {
		return exportedStep{}, err //nolint:wrapcheck // doExportStep already wraps its own errors; singleflight only relays them
	}
	exported, _ := v.(exportedStep) // this Group's Do calls only ever return exportedStep
	return exported, nil
}

// doExportStep asks the plugin of the named step of scope how to reach what
// the step created. Its same-scope inputs are the current results of its
// dependencies; an env step's setup needs are exported first, so its with
// block renders.
func (r *run) doExportStep(ctx context.Context, scope config.Scope, name string) (exportedStep, error) {
	id := config.StepID{Scope: scope, Name: name}
	cfgStep, ok := r.cfg.Steps(scope)[name]
	if !ok {
		return exportedStep{}, fmt.Errorf("no such step in scope %q", scope)
	}
	ref := cfgStep.Uses
	client, ok := r.plugins[ref.Plugin]
	if !ok {
		return exportedStep{}, fmt.Errorf("plugin %q not loaded", ref.Plugin)
	}
	if !stepExports(r.caps[ref.Plugin], ref.Step) {
		return exportedStep{}, fmt.Errorf("%s step %q (%s) does not implement export", scope, name, ref)
	}
	deps := r.currentDeps(id)
	maps.DeleteFunc(deps, func(dep config.StepID, _ output.Map) bool { return dep.Scope != scope })
	in := r.inputsFor(id, deps)
	if scope == config.ScopeEnv {
		setupDeps, err := r.exportSetupDeps(ctx, id, cfgStep)
		if err != nil {
			return exportedStep{}, err
		}
		in.Setup = setupDeps
	}
	tpl, err := cfgStep.WithTemplate()
	if err != nil {
		return exportedStep{}, fmt.Errorf("%s step %q: %w", scope, name, err)
	}
	with, err := tpl.Render(name, r.scopesFor(id, in))
	if err != nil {
		return exportedStep{}, fmt.Errorf("%s step %q: %w", scope, name, err)
	}
	with, err = r.applySchema(name, cfgStep, with)
	if err != nil {
		return exportedStep{}, err
	}
	resp, err := client.Export(ctx, step.ExportRequest{
		Step: name, Type: ref.Step, Env: r.envFor(id), Config: with,
		Ownership: r.ownership.Entries(id),
	})
	if err != nil {
		return exportedStep{}, fmt.Errorf("export %s step %q: %w", scope, name, err)
	}
	return exportedStep{Outputs: resp.Out, Containers: resp.Containers}, nil
}

// exportSetupDeps exports the setup steps that the "setup." entries of the
// env step id need, keyed by the unprefixed setup-step name. Only read-only
// planning uses it: a live session reads its own setup results instead.
func (r *run) exportSetupDeps(ctx context.Context, id config.StepID, cfgStep config.Step) (map[string]output.Map, error) {
	var out map[string]output.Map
	for _, dep := range cfgStep.Needs {
		if !dep.Setup {
			continue
		}
		exported, err := r.exportCrossScopeStep(ctx, dep.Step)
		if err != nil {
			return nil, fmt.Errorf("%s: needs %q: %w", id.Name, dep, err)
		}
		if out == nil {
			out = make(map[string]output.Map)
		}
		out[dep.Step] = exported.Outputs
	}
	return out, nil
}

// setupKey is the key a setup step's value carries on the wire, where it
// shares a map with same-scope steps.
func setupKey(name string) string {
	return config.Need{Setup: true, Step: name}.String()
}

// depsWithSetup folds setupDeps into deps for the wire Deps field, each
// entry keyed "setup.<name>". This is the one channel that still carries
// a value's Sensitive flag once it crosses scopes.
func depsWithSetup(deps, setupDeps map[string]output.Map) map[string]output.Map {
	if len(setupDeps) == 0 {
		return deps
	}
	out := make(map[string]output.Map, len(deps)+len(setupDeps))
	maps.Copy(out, deps)
	for name, vals := range setupDeps {
		out[setupKey(name)] = vals
	}
	return out
}
