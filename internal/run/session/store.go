package session

import (
	"bytes"
	"slices"
	"sync"

	"github.com/kevin-env/kevin/internal/config"
)

const (
	// maxLines is the size of the "All" tab's tail.
	maxLines = 2000

	// maxRequests is the size of the Proxy tab's tail.
	maxRequests = 50
)

// Event is one change Store reports to its listener, if it has one - a
// Step, a StepProgress, a Line, or a Request, depending on what changed.
type Event interface{ event() }

func (Step) event()         {}
func (StepProgress) event() {}
func (Line) event()         {}
func (Request) event()      {}

// Store holds the state of one session - the DAG's steps, their log
// output, and the proxy's request tail. The zero value is not usable.
// Call [NewStore]. A Store is safe for concurrent use.
type Store struct {
	mu        sync.RWMutex // guards the fields below
	steps     map[config.StepID]*Step
	order     []config.StepID // steps, in the order they were added
	lines     []Line          // the "All" tab's tail
	requests  []Request
	proxyAddr string
	onChange  func(Event)
}

// NewStore builds an empty Store.
func NewStore() *Store {
	return &Store{steps: map[config.StepID]*Step{}}
}

// OnChange registers fn to be called after every mutation, with the value
// that changed. Only one listener is needed today (the console's SSE
// push), so this replaces any previously registered fn rather than
// fanning out to several.
func (s *Store) OnChange(fn func(Event)) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

func (s *Store) notify(e Event) {
	s.mu.RLock()
	fn := s.onChange
	s.mu.RUnlock()
	if fn != nil {
		fn(e)
	}
}

// SetProxyAddr records where the proxy listens, for a consumer to show.
func (s *Store) SetProxyAddr(addr string) {
	s.mu.Lock()
	s.proxyAddr = addr
	s.mu.Unlock()
}

// maxIconBytes bounds what AddStep will embed for a provider's icon -
// generous headroom over a small (48x48 or less) PNG.
const maxIconBytes = 64 * 1024

// pngMagic is the signature every PNG file starts with.
var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// validIcon returns icon unchanged, or nil when it's empty, oversized, or
// doesn't start with the PNG signature.
func validIcon(icon []byte) []byte {
	if len(icon) == 0 || len(icon) > maxIconBytes || !bytes.HasPrefix(icon, pngMagic) {
		return nil
	}
	return icon
}

// AddStep puts a step on before it runs, in the Pending state. It reads the
// identity fields of spec: Scope, Name, Label (empty shows Name), Kind, Provider,
// Icon, Needs, Compact, Group and IsGroup; every other field is ignored. A
// step already added is left as it is.
func (s *Store) AddStep(spec Step) {
	if spec.Label == "" {
		spec.Label = spec.Name
	}
	s.mu.Lock()
	id := spec.ID()
	if _, ok := s.steps[id]; !ok {
		s.steps[id] = &Step{
			Scope: spec.Scope, Name: spec.Name, Label: spec.Label, State: Pending, Kind: spec.Kind, Provider: spec.Provider,
			Icon: validIcon(spec.Icon), Needs: slices.Clone(spec.Needs), Compact: spec.Compact,
			Group: spec.Group, IsGroup: spec.IsGroup,
		}
		s.order = append(s.order, id)
	}
	step := *s.steps[id]
	s.mu.Unlock()

	s.notify(step)
}

// SetStep moves a step to a new state. An unknown step is added.
func (s *Store) SetStep(id config.StepID, state State, message string) {
	s.mu.Lock()
	step, ok := s.steps[id]
	if !ok {
		step = &Step{Scope: id.Scope, Name: id.Name, Label: id.Name}
		s.steps[id] = step
		s.order = append(s.order, id)
	}
	step.State = state
	step.Message = message
	snapshot := *step
	s.mu.Unlock()

	s.notify(snapshot)
}

// SetStepIfState moves an existing step only if it is in the expected state.
func (s *Store) SetStepIfState(id config.StepID, expected, state State, message string) {
	s.mu.Lock()
	step, ok := s.steps[id]
	if !ok || step.State != expected {
		s.mu.Unlock()
		return
	}
	step.State = state
	step.Message = message
	snapshot := *step
	s.mu.Unlock()
	s.notify(snapshot)
}

// AddStepDetail records one row for a step's card. A step can publish more
// than one detail, so AddStepDetail appends rather than overwrites.
func (s *Store) AddStepDetail(id config.StepID, d Detail) {
	s.mu.Lock()
	step, ok := s.steps[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	// A fresh backing array on every append: a snapshot already handed to
	// Snapshot() or a previous notify must never see itself mutated later.
	step.Details = append(append([]Detail(nil), step.Details...), d)
	snapshot := *step
	s.mu.Unlock()

	s.notify(snapshot)
}

// ClearStepDetails removes every detail row a step's card holds. An
// unknown step is a no-op.
func (s *Store) ClearStepDetails(id config.StepID) {
	s.mu.Lock()
	step, ok := s.steps[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	step.Details = nil
	snapshot := *step
	s.mu.Unlock()

	s.notify(snapshot)
}

// SetStepInputs records a step's resolved `with:` config rows, replacing
// any previous set. An unknown step is a no-op.
func (s *Store) SetStepInputs(id config.StepID, rows []Detail) {
	s.mu.Lock()
	step, ok := s.steps[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	step.Inputs = append([]Detail(nil), rows...)
	snapshot := *step
	s.mu.Unlock()

	s.notify(snapshot)
}

// SetStepOutputs records a step's published Result.Outputs rows, replacing
// any previous set. An unknown step is a no-op.
func (s *Store) SetStepOutputs(id config.StepID, rows []Detail) {
	s.mu.Lock()
	step, ok := s.steps[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	step.Outputs = append([]Detail(nil), rows...)
	snapshot := *step
	s.mu.Unlock()

	s.notify(snapshot)
}

// SetStepProgress records an estimated completion fraction for a step. An
// unknown step is a no-op. Unlike the other setters, this notifies a
// [StepProgress] rather than a [Step].
func (s *Store) SetStepProgress(id config.StepID, fraction float64) {
	s.mu.Lock()
	step, ok := s.steps[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	step.Progress = fraction
	s.mu.Unlock()

	s.notify(StepProgress{Scope: id.Scope, Name: id.Name, Progress: fraction})
}

// SetStepIdempotent records whether a step's type is safe to call Up on
// again. An unknown step is a no-op.
func (s *Store) SetStepIdempotent(id config.StepID, idempotent bool) {
	s.mu.Lock()
	step, ok := s.steps[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	step.Idempotent = idempotent
	snapshot := *step
	s.mu.Unlock()

	s.notify(snapshot)
}

// Log records one line of output from a step, both in the shared "All"
// tail and in that step's own tail.
func (s *Store) Log(id config.StepID, stream, text string) {
	line := Line{Scope: id.Scope, Step: id.Name, Stream: stream, Text: text}

	s.mu.Lock()
	s.lines = append(s.lines, line)
	if len(s.lines) > maxLines {
		s.lines = s.lines[len(s.lines)-maxLines:]
	}
	s.mu.Unlock()

	s.notify(line)
}

// Record adds one request that passed through the proxy. The caller sets
// r.Time; Record does not stamp it.
func (s *Store) Record(r Request) {
	s.mu.Lock()
	s.requests = append([]Request{r}, s.requests...)
	if len(s.requests) > maxRequests {
		s.requests = s.requests[:maxRequests]
	}
	s.mu.Unlock()

	s.notify(r)
}

// Snapshot returns the current state.
func (s *Store) Snapshot() View {
	s.mu.RLock()
	defer s.mu.RUnlock()

	steps := make([]Step, 0, len(s.order))
	for _, id := range s.order {
		steps = append(steps, *s.steps[id])
	}
	// A step's own tail is the "All" buffer filtered by identity, not a
	// separately maintained copy - maxLines already bounds the source, so
	// this filter is cheap and runs only on a snapshot, not per event.
	stepLogs := make(map[config.StepID][]Line, len(steps))
	for _, l := range s.lines {
		stepLogs[l.ID()] = append(stepLogs[l.ID()], l)
	}
	return View{
		ProxyAddr: s.proxyAddr,
		Steps:     steps,
		Logs:      append([]Line(nil), s.lines...),
		StepLogs:  stepLogs,
		Requests:  append([]Request(nil), s.requests...),
	}
}
