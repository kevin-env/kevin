package engine

import (
	"maps"
	"slices"
	"sync"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/step"
)

// runState holds scoped step state and is safe for concurrent use.
type runState struct {
	mu sync.Mutex

	// current holds each node's valid result, the only dependency input a
	// later attempt may use. evidence keeps cleanup outputs even after a result
	// is invalidated. cleanupConfig holds the inputs of the same mutation.
	// containers holds the containers a step published for a dependent's
	// UpRequest.Containers.
	current       map[config.StepID]output.Map
	evidence      map[config.StepID]output.Map
	containers    map[config.StepID][]step.Container
	cleanupConfig map[config.StepID][]byte

	// system holds kevin-computed values (expose_<name>/forward_<name> for
	// an ExposedPort), kept apart from a step's own outputs so the two never
	// collide. They are read into the "system" CEL variable.
	system map[config.StepID]output.Map

	// faults holds the fault IDs a step's most recent Up applied through the
	// relay, so downStep can clear them even though DownRequest carries no
	// Result.
	faults map[config.StepID][]string

	// intercepting holds the steps whose latest Up registered an intercept
	// with the relay, so a rerun that drops it, or a step that goes away,
	// knows to release it.
	intercepting map[config.StepID]bool

	forwards map[config.StepID][]forward

	// locks holds one mutex per node. Attempts reject overlap rather than wait.
	locks map[config.StepID]*sync.Mutex
}

// TryLock takes name's lock without waiting and returns the func that
// releases it. It reports false, with a nil func, when another call holds it.
func (s *runState) TryLock(name config.StepID) (func(), bool) {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = map[config.StepID]*sync.Mutex{}
	}
	l, found := s.locks[name]
	if !found {
		l = &sync.Mutex{}
		s.locks[name] = l
	}
	s.mu.Unlock()
	if !l.TryLock() {
		return nil, false
	}
	return l.Unlock, true
}

// Complete records out as id's current result and as its cleanup evidence.
func (s *runState) Complete(id config.StepID, out output.Map) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil {
		s.current = make(map[config.StepID]output.Map)
	}
	if s.evidence == nil {
		s.evidence = make(map[config.StepID]output.Map)
	}
	s.current[id] = out
	s.evidence[id] = out
}

// Invalidate forgets the current result of every node in ids. Their
// evidence stays, so Down still sees what came up.
func (s *runState) Invalidate(ids ...config.StepID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		delete(s.current, id)
	}
}

// Current returns a copy of every node's valid result.
func (s *runState) Current() map[config.StepID]output.Map {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.current)
}

// Evidence returns a copy of each node's cleanup outputs.
func (s *runState) Evidence() map[config.StepID]output.Map {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.evidence)
}

// SetCleanupEvidence retains the inputs and outputs of a mutation that may need cleanup.
func (s *runState) SetCleanupEvidence(id config.StepID, with []byte, out output.Map) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleanupConfig == nil {
		s.cleanupConfig = make(map[config.StepID][]byte)
	}
	if s.evidence == nil {
		s.evidence = make(map[config.StepID]output.Map)
	}
	s.cleanupConfig[id] = slices.Clone(with)
	s.evidence[id] = out
}

// CleanupConfig returns the inputs retained for a mutation, if any.
func (s *runState) CleanupConfig(id config.StepID) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	config, ok := s.cleanupConfig[id]
	return slices.Clone(config), ok
}

// Started records that id's Up or Ensure is about to run with with, so Down
// finds the step even when the call fails. Outputs of an earlier success stay.
func (s *runState) Started(id config.StepID, with []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleanupConfig == nil {
		s.cleanupConfig = make(map[config.StepID][]byte)
	}
	if s.evidence == nil {
		s.evidence = make(map[config.StepID]output.Map)
	}
	s.cleanupConfig[id] = slices.Clone(with)
	if _, ok := s.evidence[id]; !ok {
		s.evidence[id] = nil
	}
}

// Containers returns the containers name last published, or nil if it never
// published any.
func (s *runState) Containers(name config.StepID) []step.Container {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.containers[name]
}

// SetContainers records name's published containers, replacing whatever an
// earlier Up recorded for it.
func (s *runState) SetContainers(name config.StepID, containers []step.Container) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(containers) == 0 {
		delete(s.containers, name)
		return
	}
	if s.containers == nil {
		s.containers = make(map[config.StepID][]step.Container)
	}
	s.containers[name] = containers
}

// SetSystem records name's kevin-computed values.
func (s *runState) SetSystem(name config.StepID, values output.Map) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.system == nil {
		s.system = make(map[config.StepID]output.Map)
	}
	if len(values) == 0 {
		delete(s.system, name)
		return
	}
	s.system[name] = values
}

// System returns the recorded kevin-computed values of the step id names.
func (s *runState) System(id config.StepID) (output.Map, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	values, ok := s.system[id]
	return values, ok
}

// SetFaults replaces name's applied fault IDs. A later Up fully supersedes
// an earlier one, mirroring how ApplyFault replaces rather than stacks.
func (s *runState) SetFaults(name config.StepID, ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(ids) == 0 {
		delete(s.faults, name)
		return
	}
	if s.faults == nil {
		s.faults = make(map[config.StepID][]string)
	}
	s.faults[name] = ids
}

// TakeFaults returns name's applied fault IDs and forgets them.
func (s *runState) TakeFaults(name config.StepID) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := s.faults[name]
	delete(s.faults, name)
	return ids
}

// SetIntercepting records whether name has intercepts registered with the
// relay.
func (s *runState) SetIntercepting(name config.StepID, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !on {
		delete(s.intercepting, name)
		return
	}
	if s.intercepting == nil {
		s.intercepting = make(map[config.StepID]bool)
	}
	s.intercepting[name] = true
}

// Intercepting reports whether name has intercepts registered with the
// relay.
func (s *runState) Intercepting(name config.StepID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.intercepting[name]
}

// InterceptingIDs returns the steps that have intercepts registered with the
// relay.
func (s *runState) InterceptingIDs() []config.StepID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Keys(s.intercepting))
}

// AddForward records f under step.
func (s *runState) AddForward(step config.StepID, f forward) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.forwards == nil {
		s.forwards = make(map[config.StepID][]forward)
	}
	s.forwards[step] = append(s.forwards[step], f)
}

// TakeForwards returns step's forwards and forgets them.
func (s *runState) TakeForwards(step config.StepID) []forward {
	s.mu.Lock()
	defer s.mu.Unlock()
	fs := s.forwards[step]
	delete(s.forwards, step)
	return fs
}

// TakeAllForwards returns every step's forwards and forgets them.
func (s *runState) TakeAllForwards() map[config.StepID][]forward {
	s.mu.Lock()
	defer s.mu.Unlock()
	fs := s.forwards
	s.forwards = nil
	return fs
}
