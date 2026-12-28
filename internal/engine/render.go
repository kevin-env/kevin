package engine

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/config/cueschema"
	"github.com/kevin-env/kevin/internal/config/expr"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/step"
)

// nodeInputs is what a node's dependency results become for rendering and
// for the wire: graph results are keyed by scoped identity, while a with
// block and UpRequest.Deps name a same-scope dependency by its bare name and
// a setup dependency of an env node as "setup.<name>".
type nodeInputs struct {
	// Needs holds the same-scope dependencies' outputs, by name.
	Needs map[string]output.Map

	// Setup holds an env node's setup dependencies' outputs, by name.
	Setup map[string]output.Map

	// System holds the recorded system values of the same-scope
	// dependencies, by name.
	System map[string]output.Map

	// Containers holds every dependency's reported containers.
	Containers []step.StepContainers
}

// inputsFor converts the dependency results deps of the node id into its
// inputs. deps decides which results are valid: a dependency absent from it
// contributes nothing, not even its recorded system values or containers.
func (r *run) inputsFor(id config.StepID, deps map[config.StepID]output.Map) nodeInputs {
	var in nodeInputs
	for dep, out := range deps {
		if dep.Scope != id.Scope {
			in.Setup = withEntry(in.Setup, dep.Name, out)
		} else {
			in.Needs = withEntry(in.Needs, dep.Name, out)
			if values, ok := r.state.System(dep); ok {
				in.System = withEntry(in.System, dep.Name, values)
			}
		}
		if containers := r.state.Containers(dep); len(containers) > 0 {
			in.Containers = append(in.Containers, step.StepContainers{Scope: dep.Scope, Step: dep.Name, Containers: containers})
		}
	}
	slices.SortFunc(in.Containers, func(a, b step.StepContainers) int {
		return config.CompareStepID(config.StepID{Scope: a.Scope, Name: a.Step}, config.StepID{Scope: b.Scope, Name: b.Step})
	})
	return in
}

// withEntry sets m[name] to out, allocating m when it is nil.
func withEntry(m map[string]output.Map, name string, out output.Map) map[string]output.Map {
	if m == nil {
		m = make(map[string]output.Map)
	}
	m[name] = out
	return m
}

// wireDeps is the UpRequest.Deps form of in.
func (in nodeInputs) wireDeps() map[string]output.Map {
	return depsWithSetup(in.Needs, in.Setup)
}

// scopesFor builds the expr.Scopes the `with` block of id renders against.
func (r *run) scopesFor(id config.StepID, in nodeInputs) expr.Scopes {
	// A group member's own needs/with block names a sibling by that
	// sibling's bare name (the graph joins the edge to its
	// "<group>.<sibling>" node internally) - expose it under that bare
	// name here too, so needs.<sibling>... resolves the way the member
	// actually wrote it.
	deps := localizeDeps(id.Name, in.Needs)
	system := localizeDeps(id.Name, in.System)

	return expr.Scopes{Needs: deps, System: system, Setup: in.Setup, Env: expr.HostEnv(), Project: r.project, Vars: r.cfg.VariableValues}
}

// renderWith resolves the `with` block of id against in, for an Up, Ensure,
// Down, Export or tool call. The result carries every default its step
// type's schema declares.
func (r *run) renderWith(id config.StepID, step config.Step, in nodeInputs) (json.RawMessage, error) {
	tpl, err := step.WithTemplate()
	if err != nil {
		return nil, fmt.Errorf("%s: with: %w", id.Name, err)
	}
	with, err := tpl.Render(id.Name, r.scopesFor(id, in))
	if err != nil {
		return nil, fmt.Errorf("%s: with: %w", id.Name, err)
	}
	return r.applySchema(id.Name, step, with)
}

// applySchema checks with - name's fully rendered with block - against its
// own step type's schema, and returns it with the schema's defaults filled
// in, so a plugin never has to repeat them. config-validate time (see
// internal/config's validateStep) already checked every field whose value
// wasn't a bare "${...}" marker, and deferred one that was, since a
// needs/setup-sourced marker's real value doesn't exist until now - this
// catches a deferred field whose rendered value doesn't actually satisfy
// the schema (e.g. a variable declared "type: string" filling a field the
// plugin types "int").
func (r *run) applySchema(name string, step config.Step, with json.RawMessage) (json.RawMessage, error) {
	ref := step.Uses
	st, ok := r.caps[ref.Plugin].Step(ref.Step)
	if !ok {
		return with, nil
	}
	return config.ApplySchema(name+".with", with, st.Schema)
}

// stepSchema returns info's step type name's raw schema.cue bytes, or nil
// if name names no step this plugin offers.
func stepSchema(info launcher.Info, name string) []byte {
	st, _ := info.Step(name)
	return st.Schema
}

// sensitiveWithFields reports which of schema's #Config fields carry a
// "@sensitive()" attribute, keyed by field name.
func sensitiveWithFields(schema []byte) (map[string]bool, error) {
	if len(schema) == 0 {
		return nil, nil //nolint:nilnil // no schema means no sensitive fields, a valid empty result
	}
	s, err := cueschema.ParseSource("schema.cue", schema)
	if err != nil {
		return nil, fmt.Errorf("with: parse schema: %w", err)
	}
	fields := s.Definitions["Config"].Fields
	sensitive := make(map[string]bool, len(fields))
	for _, f := range fields {
		if f.Sensitive {
			sensitive[f.Name] = true
		}
	}
	return sensitive, nil
}
