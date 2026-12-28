package engine

import (
	"context"
	"errors"
	"time"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/run/api"
	"github.com/kevin-env/kevin/internal/run/session"
)

// Rerun runs a step again, as RerunStep does, and reports what changed.
//
// A rerun that ran and left a step failed, the targeted step or a cascaded
// dependent, is a result: the failure is already in the session, and Failed
// is set when the targeted step is the one that failed. Rerun returns an
// error when the rerun did not start (session.ErrStepBusy, which a cascaded
// dependent that is busy also reports, session.ErrUnknownStep,
// session.ErrMissingDependency, and
// config.ErrAmbiguousSelector), or when
// it stopped for another reason, such as a canceled context.
func (r *run) Rerun(ctx context.Context, req api.RerunRequest) (api.RerunResult, error) {
	selector := req.Step
	if req.Scope.Valid() {
		selector = config.StepID{Scope: req.Scope, Name: req.Step}.String()
	}
	id, err := r.resolveStep(selector)
	if err != nil {
		return api.RerunResult{}, err
	}

	before := stepStates(r.store.Snapshot().Steps)
	start := time.Now()

	ran, err := r.rerunStep(ctx, id.String(), req.Cascade)
	if errors.Is(err, session.ErrMissingDependency) && ran {
		// The target ran and a cascaded dependent was then skipped: report
		// what changed along with the reason.
		result, _ := rerunResult(id, before, r.store.Snapshot().Steps)
		return result, err
	}
	if errors.Is(err, session.ErrStepBusy) || errors.Is(err, session.ErrUnknownStep) || errors.Is(err, session.ErrShuttingDown) || errors.Is(err, session.ErrMissingDependency) {
		return api.RerunResult{}, err
	}

	if err != nil && ctx.Err() != nil {
		return api.RerunResult{}, err
	}

	v := r.store.Snapshot()
	result, anyFailed := rerunResult(id, before, v.Steps)
	if err != nil && !anyFailed {
		return api.RerunResult{}, err
	}
	for _, d := range session.DeniedSince(v.Requests, start) {
		result.Denied = append(result.Denied, api.DeniedRequest{Time: d.Time, Method: d.Method, Host: d.Host, Path: d.Path})
	}
	return result, nil
}

// rerunResult diffs steps against their states before the rerun. It also
// reports whether a step the rerun touched ended failed.
func rerunResult(target config.StepID, before map[config.StepID]string, steps []session.Step) (api.RerunResult, bool) {
	result := api.RerunResult{Scope: target.Scope, Step: target.Name}
	var anyFailed bool
	for _, st := range steps {
		touched := st.ID() == target || before[st.ID()] != stepState(st)
		if touched && st.State == session.Failed {
			anyFailed = true
		}
		if st.ID() == target && st.State == session.Failed {
			result.Failed = true
		}
		if touched {
			result.Changed = append(result.Changed, api.StepSummaryOf(st))
		}
	}
	return result, anyFailed
}

// stepStates maps each step to its state and message.
func stepStates(steps []session.Step) map[config.StepID]string {
	out := make(map[config.StepID]string, len(steps))
	for _, st := range steps {
		out[st.ID()] = stepState(st)
	}
	return out
}

func stepState(st session.Step) string {
	return string(st.State) + "\x00" + st.Message
}
