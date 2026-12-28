package config

import "cmp"

// StepID identifies one step or group across both scopes. Name is the
// flattened name used within a scope, including a group member's
// "<group>.<member>" form. Two scopes can use the same Name.
type StepID struct {
	Scope Scope
	Name  string
}

// String returns the display form "<scope>.<name>".
func (id StepID) String() string {
	return id.Scope.String() + "." + id.Name
}

// CompareStepID orders ids by scope (setup first), then by name.
func CompareStepID(a, b StepID) int {
	if a.Scope != b.Scope {
		if a.Scope == ScopeSetup {
			return -1
		}
		if b.Scope == ScopeSetup {
			return 1
		}
		return cmp.Compare(a.Scope, b.Scope)
	}
	return cmp.Compare(a.Name, b.Name)
}

// ResolveNeedID resolves one needs entry of the step or group from to the
// identity of the node it names. A "setup.<name>" entry names a setup node
// and is valid only from an env node. Any other entry resolves in from's own
// scope, with the sibling-member rule of [ResolveNeed]. ok is false when the
// entry names nothing that exists or is not allowed from that scope.
func (c *Config) ResolveNeedID(from StepID, dep Need) (StepID, bool) {
	if dep.Setup {
		if from.Scope != ScopeEnv {
			return StepID{}, false
		}
		id := StepID{Scope: ScopeSetup, Name: dep.Step}
		if _, ok := c.Setup[dep.Step]; ok {
			return id, true
		}
		if _, ok := c.Groups(ScopeSetup)[dep.Step]; ok {
			return id, true
		}
		return StepID{}, false
	}
	name, ok := ResolveNeed(from.Name, dep, c.Steps(from.Scope), c.Groups(from.Scope))
	if !ok {
		return StepID{}, false
	}
	return StepID{Scope: from.Scope, Name: name}, true
}
