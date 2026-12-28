package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/config/expr"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/step"
	"github.com/kevin-env/kevin/internal/uerr"
)

// trackProgress starts a ticker that reports an estimated completion
// fraction for step id to the console, based on estimate. estimate <= 0
// means no history exists for this step; trackProgress then does nothing,
// and the console keeps showing the plain state pill with no bar. The
// returned stop func must be called exactly once, when the step's plugin
// call returns; it also stops the ticker if ctx is canceled first.
func (r *run) trackProgress(ctx context.Context, id config.StepID, estimate time.Duration) func() {
	if estimate <= 0 {
		return func() {}
	}

	ctx, cancel := context.WithCancel(ctx)
	start := time.Now()
	go func() {
		ticker := time.NewTicker(progressTick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				fraction := float64(time.Since(start)) / float64(estimate)
				if fraction > progressCap {
					fraction = progressCap
				}
				r.store.SetStepProgress(id, fraction)
			}
		}
	}()
	return cancel
}

// inputRows builds one Detail row per top-level field of raw (name's
// declared `with:` block, before rendering), pairing it with rendered's
// corresponding value. A field is Sensitive when schemaSensitive names it,
// or when any of its "${needs.../setup.../vars...}" markers resolve to a
// sensitive value in scopes or name a variable sensitiveVars marks. A
// `with` block with no fields (a step that declared none) reports no rows.
func inputRows(step config.Step, rendered json.RawMessage, scopes expr.Scopes, schemaSensitive, sensitiveVars map[string]bool) ([]session.Detail, error) {
	if len(step.With) == 0 {
		return nil, nil
	}
	tpl, err := step.WithTemplate()
	if err != nil {
		return nil, fmt.Errorf("with: %w", err)
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(step.With, &rawFields); err != nil {
		return nil, fmt.Errorf("with: decode: %w", err)
	}
	var renderedFields map[string]json.RawMessage
	if err := json.Unmarshal(rendered, &renderedFields); err != nil {
		return nil, fmt.Errorf("with: decode rendered: %w", err)
	}

	names := make([]string, 0, len(rawFields))
	for field := range rawFields {
		names = append(names, field)
	}
	sort.Strings(names)

	rows := make([]session.Detail, 0, len(names))
	for _, field := range names {
		sensitive := schemaSensitive[field] || tpl.FieldSensitive(field, scopes, sensitiveVars)
		rows = append(rows, session.Detail{
			Label:     field,
			Value:     scalarString(renderedFields[field]),
			Sensitive: sensitive,
			Copyable:  !sensitive,
		})
	}
	return rows, nil
}

// scalarString renders one with-field's rendered value for display: a JSON
// string unquotes to its bare text, anything else (a number, bool, object,
// array) keeps its compact JSON form.
func scalarString(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return strings.TrimSpace(string(raw))
}

// outputRows converts a step's outputs into the rows its detail dialog
// shows, sorted by key for a stable order across renders.
func outputRows(values map[string]output.Value) []session.Detail {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	rows := make([]session.Detail, 0, len(keys))
	for _, k := range keys {
		v := values[k]
		rows = append(rows, session.Detail{Label: k, Value: v.String, Sensitive: v.Sensitive, Copyable: !v.Sensitive})
	}
	return rows
}

// reportUpFailure marks id Failed and logs err, unless ctx is already
// canceled - then err is just this step's in-flight call reacting to the
// same shutdown that's tearing down the whole run, not a genuine failure.
// markSkipped gives an unreported step this treatment its final state.
func (r *run) reportUpFailure(ctx context.Context, id config.StepID, err error) {
	if ctx.Err() != nil {
		return
	}
	msg := uerr.Display(err)
	r.emit(r.label(id), "failed: "+msg)
	r.store.SetStep(id, session.Failed, msg)
}

// warnDenied names the hosts that the proxy denied since start, after the Up
// of step name failed, unless a canceled run caused the failure. Another step
// can have made some of the requests.
func (r *run) warnDenied(ctx context.Context, name string, start time.Time) {
	if ctx.Err() != nil {
		return
	}
	var hosts []string
	for _, req := range session.DeniedSince(r.store.Snapshot().Requests, start) {
		if !slices.Contains(hosts, req.Host) {
			hosts = append(hosts, req.Host)
		}
	}
	if len(hosts) == 0 {
		return
	}
	r.emit(name, fmt.Sprintf("warning: the proxy denied requests to %s while %s was starting; to allow them, add the hosts to proxy.egress.allow in kevin.cue",
		strings.Join(hosts, ", "), name))
}

// onEvent returns a handler that renders the log and progress events of one
// plugin. A step's own log lines go to the web console and the durable log
// file, not to the terminal - the terminal only narrates kevin's own DAG
// progress (up/ready/failed/removed, elsewhere in this package).
func (r *run) onEvent(id config.StepID) stepEvents {
	return stepEvents{r: r, id: id, conflict: &atomic.Pointer[error]{}}
}

// stepEvents is the step.Events of one step's Up or Down call. The zero value
// is not usable. Call [run.onEvent].
type stepEvents struct {
	r  *run
	id config.StepID
	// conflict keeps the first ownership conflict a report caused. A report
	// has no reply, so the call can only fail once it returns.
	conflict *atomic.Pointer[error]
}

var _ step.Events = stepEvents{}

func (e stepEvents) Log(stream, text string, _ time.Time) {
	e.r.store.Log(e.id, stream, text)
	e.r.stepLog.Info(text, "scope", e.id.Scope.String(), "step", e.id.Name, "stream", stream)
}

func (e stepEvents) Progress(label string, current, total int64) {
	if total > 0 {
		e.r.emit(e.r.label(e.id), fmt.Sprintf("%s (%d/%d)", label, current, total))
		return
	}
	e.r.emit(e.r.label(e.id), label)
}

func (e stepEvents) Ownership(entry step.Ownership) {
	if err := e.r.ownership.Update(e.id, entry); err != nil {
		e.conflict.CompareAndSwap(nil, &err)
	}
}

// ownershipConflict is the first conflict the reports of e caused, or nil.
func (e stepEvents) ownershipConflict() error {
	if err := e.conflict.Load(); err != nil {
		return *err
	}
	return nil
}

func (r *run) emit(step, text string) {
	_, _ = fmt.Fprintf(r.events, "%-16s %s\n", step, text)
}
