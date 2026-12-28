package engine

import (
	"fmt"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/dag"
)

// graphNode is one node of the execution graph: a concrete step, or a
// virtual group node that completes once every member has.
type graphNode struct {
	step  *config.Step
	group *config.Group
}

// executionGraph is the dependency graph of both scopes. Dependencies, not
// scope boundaries, decide what may run, so setup and env nodes share it.
type executionGraph struct {
	nodes map[config.StepID]graphNode
	needs map[config.StepID][]config.StepID
}

// newExecutionGraph resolves every needs entry of cfg into an edge between
// scoped identities and validates the result. It creates nothing: a missing
// dependency, a setup node needing an env node, and a cycle all fail here.
func newExecutionGraph(cfg *config.Config) (*executionGraph, error) {
	g := &executionGraph{
		nodes: make(map[config.StepID]graphNode),
		needs: make(map[config.StepID][]config.StepID),
	}
	for _, scope := range []config.Scope{config.ScopeSetup, config.ScopeEnv} {
		for name, step := range cfg.Steps(scope) {
			id := config.StepID{Scope: scope, Name: name}
			g.nodes[id] = graphNode{step: &step}
			deps := make([]config.StepID, 0, len(step.Needs))
			for _, need := range step.Needs {
				dep, ok := cfg.ResolveNeedID(id, need)
				if !ok {
					return nil, needError(id, need)
				}
				deps = append(deps, dep)
			}
			g.needs[id] = deps
		}
		for name, group := range cfg.Groups(scope) {
			id := config.StepID{Scope: scope, Name: name}
			g.nodes[id] = graphNode{group: &group}
			deps := make([]config.StepID, 0, len(group.Members))
			for _, member := range group.Members {
				deps = append(deps, config.StepID{Scope: scope, Name: config.MemberName(name, member)})
			}
			g.needs[id] = deps
		}
	}
	if err := g.graph(g.needs).Validate(); err != nil {
		return nil, fmt.Errorf("engine: execution graph: %w", err)
	}
	return g, nil
}

// needError explains why need of id did not resolve.
func needError(id config.StepID, need config.Need) error {
	if need.Setup && id.Scope != config.ScopeEnv {
		return fmt.Errorf("engine: %s: needs %q: only an env step can use a %q dependency: %w",
			id, need, "setup.", config.ErrCrossScopeNeed)
	}
	return fmt.Errorf("engine: %s: needs %q: %w", id, need, config.ErrUnknownStep)
}

func (g *executionGraph) graph(needs map[config.StepID][]config.StepID) *dag.Graph[config.StepID] {
	return dag.New(needs, config.CompareStepID)
}

// dag returns the graph's DAG, for walking it.
func (g *executionGraph) dag() *dag.Graph[config.StepID] {
	return g.graph(g.needs)
}

// scope returns the subgraph of one scope's nodes. The setup subgraph is
// dependency-closed because setup cannot need env; an env subgraph is not,
// so an edge to a node outside the scope is dropped from it.
func (g *executionGraph) scope(scope config.Scope) *executionGraph {
	sub := &executionGraph{
		nodes: make(map[config.StepID]graphNode),
		needs: make(map[config.StepID][]config.StepID),
	}
	for id, deps := range g.needs {
		if id.Scope != scope {
			continue
		}
		kept := make([]config.StepID, 0, len(deps))
		for _, dep := range deps {
			if dep.Scope == scope {
				kept = append(kept, dep)
			}
		}
		sub.nodes[id] = g.nodes[id]
		sub.needs[id] = kept
	}
	return sub
}

// step returns the declaration of the step id names. ok is false for a group
// and for a node outside the graph.
func (g *executionGraph) step(id config.StepID) (config.Step, bool) {
	n, ok := g.nodes[id]
	if !ok || n.step == nil {
		return config.Step{}, false
	}
	return *n.step, true
}

// group returns the declaration of the group id names. ok is false for a
// step and for a node outside the graph.
func (g *executionGraph) group(id config.StepID) (config.Group, bool) {
	n, ok := g.nodes[id]
	if !ok || n.group == nil {
		return config.Group{}, false
	}
	return *n.group, true
}

// steps returns every step of the graph.
func (g *executionGraph) steps() map[config.StepID]config.Step {
	out := make(map[config.StepID]config.Step, len(g.nodes))
	for id, n := range g.nodes {
		if n.step != nil {
			out[id] = *n.step
		}
	}
	return out
}
