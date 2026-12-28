package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/dag"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/proxy"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/step"
	"github.com/kevin-env/kevin/internal/uerr"
)

// upPlan is everything a step's Up call needs, resolved before it runs.
type upPlan struct {
	id      config.StepID
	ref     config.StepRef
	client  stepPlugin
	req     step.UpRequest
	timeout time.Duration
}

// planUpInputs renders the with block of the step id against its dependency
// inputs into the request for its Up or Ensure call, and publishes the
// rendered inputs. A failure is reported to the session.
func (r *run) planUpInputs(ctx context.Context, id config.StepID, in nodeInputs) (upPlan, error) {
	cfgStep, _ := r.graph.step(id)
	ref := cfgStep.Uses
	with, err := r.renderWith(id, cfgStep, in)
	if err != nil {
		r.reportUpFailure(ctx, id, err)
		return upPlan{}, err
	}
	schemaSensitive, schemaErr := sensitiveWithFields(stepSchema(r.caps[ref.Plugin], ref.Step))
	if schemaErr != nil {
		r.emit(r.label(id), "warning: inputs: "+uerr.Display(schemaErr))
	} else if rows, rowsErr := inputRows(cfgStep, with, r.scopesFor(id, in), schemaSensitive, r.cfg.SensitiveVariables()); rowsErr != nil {
		r.emit(r.label(id), "warning: inputs: "+uerr.Display(rowsErr))
	} else {
		r.store.SetStepInputs(id, rows)
	}

	return upPlan{
		id:     id,
		ref:    ref,
		client: r.plugins[ref.Plugin],
		req: step.UpRequest{
			Step:       id.Name,
			Type:       ref.Step,
			Env:        r.envFor(id),
			Config:     with,
			Deps:       in.wireDeps(),
			Containers: in.Containers,
			Ownership:  r.ownership.Entries(id),
		},
		timeout: time.Duration(cfgStep.Timeout),
	}, nil
}

// callUp prepares plan's step, then marks it started and calls Up, all bounded
// by its timeout when positive, and reports a failure. A step that fails in
// Prepare never started, so shutdown calls no Down for it; one whose Up failed
// does get a Down. An ownership conflict fails the step even when Up succeeded.
func (r *run) callUp(ctx context.Context, plan upPlan, start time.Time) (step.Result, error) {
	upCtx := ctx
	if plan.timeout > 0 {
		var cancel context.CancelFunc
		upCtx, cancel = context.WithTimeout(ctx, plan.timeout)
		defer cancel()
	}
	if err := r.prepare(upCtx, plan); err != nil {
		return step.Result{}, r.failCall(ctx, upCtx, plan, start, err)
	}
	if err := upCtx.Err(); err != nil {
		return step.Result{}, r.failCall(ctx, upCtx, plan, start, err)
	}
	r.state.Started(plan.id, plan.req.Config)
	events := r.onEvent(plan.id)
	result, err := dispatchStep(upCtx, plan, events)
	if err == nil {
		r.state.SetCleanupEvidence(plan.id, plan.req.Config, result.Outputs)
	}
	var refused error
	if err == nil {
		// The result is what the step holds, even when the call outlived upCtx.
		refused = r.ownership.Set(plan.id, result.Ownership)
	}
	if conflict := cmp.Or(events.ownershipConflict(), refused); conflict != nil {
		return step.Result{}, r.failConflict(ctx, upCtx, plan, start, conflict, err)
	}
	if err == nil {
		err = upCtx.Err()
	}
	if err != nil {
		return step.Result{}, r.failCall(ctx, upCtx, plan, start, err)
	}
	return result, nil
}

func dispatchStep(ctx context.Context, plan upPlan, events step.Events) (step.Result, error) {
	if plan.id.Scope == config.ScopeSetup {
		return plan.client.Ensure(ctx, plan.req, events)
	}
	return plan.client.Up(ctx, plan.req, events)
}

// prepare calls Prepare for plan when its step type implements it, declares
// the ownership keys Prepare names, and replaces the egress hosts the step
// owns in the proxy with the ones Prepare names. A step type without Prepare
// has none of either. A key that another step declared or reported in this
// session fails here, before Up can change anything. The hosts are in place
// before Up runs, so the step can reach them while it starts.
func (r *run) prepare(ctx context.Context, plan upPlan) error {
	var prepared step.PrepareResult
	if stepPrepares(r.caps[plan.ref.Plugin], plan.ref.Step) {
		var err error
		if prepared, err = plan.client.Prepare(ctx, plan.req); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("engine: prepare %q: %w", plan.id.Name, err)
	}
	if err := r.ownership.Declare(plan.id, prepared.OwnershipKeys); err != nil {
		return err
	}
	r.proxy.SetEgress(plan.id.String(), prepared.EgressAllow)
	return nil
}

// failCall reports err from plan's Prepare or Up call, which ran under upCtx,
// and returns the error the step fails with.
func (r *run) failCall(ctx, upCtx context.Context, plan upPlan, start time.Time, err error) error {
	if timedOut(ctx, upCtx) {
		err = timeoutError(plan)
		r.reportUpFailure(ctx, plan.id, err)
		return err
	}
	r.reportUpFailure(ctx, plan.id, err)
	r.warnDenied(ctx, r.label(plan.id), start)
	return err
}

// timedOut reports whether the step's own deadline, on upCtx, ended its call.
// The parent ctx, not upCtx, tells a timeout from an interrupted run.
func timedOut(ctx, upCtx context.Context) bool {
	return ctx.Err() == nil && errors.Is(upCtx.Err(), context.DeadlineExceeded)
}

func timeoutError(plan upPlan) error {
	return uerr.Wrap(fmt.Errorf("%s: %w", plan.id.Name, session.ErrStepTimeout),
		"timed out after %s; raise timeout in kevin.cue", plan.timeout)
}

// failConflict reports the ownership conflict that plan's Up, which ran under
// upCtx, caused, and returns the error the step fails with. upErr is what Up
// itself returned.
func (r *run) failConflict(ctx, upCtx context.Context, plan upPlan, start time.Time, conflict, upErr error) error {
	if upErr == nil {
		r.reportUpFailure(ctx, plan.id, conflict)
		return conflict
	}
	if timedOut(ctx, upCtx) {
		upErr = timeoutError(plan)
	}
	if ctx.Err() == nil {
		r.emit(r.label(plan.id), "warning: up also failed: "+uerr.Display(upErr))
	}
	// The conflict leads, so that it is the message the step shows even when
	// upErr carries one of its own.
	err := errors.Join(uerr.Wrap(conflict, "%s", conflict), upErr)
	r.reportUpFailure(ctx, plan.id, err)
	r.warnDenied(ctx, r.label(plan.id), start)
	return err
}

// upNode brings up the node id names: Ensure for a setup step, Up for an env
// step, or the outputs of a group. It is the dag.NodeFunc both the initial
// bring-up and a rerun run through, so a rerun gets route registration,
// egress allow, detail/progress reporting, and timing history exactly like
// the first attempt. deps holds the current results of its dependencies. On
// success it also records its own output into r.state directly, rather than
// leaving that to the walk's aggregate return value.
func (r *run) upNode(ctx context.Context, id config.StepID, deps map[config.StepID]output.Map) (_ output.Map, err error) {
	grp, group := r.graph.group(id)
	unlock, ok := r.state.TryLock(id)
	if !ok {
		return nil, fmt.Errorf("%s: %w", id, session.ErrStepBusy)
	}
	defer unlock()
	r.state.Invalidate(append(r.graph.dag().Dependents(id), id)...)
	if group {
		out, groupErr := r.upGroup(ctx, id, grp, deps)
		if groupErr != nil {
			return nil, groupErr
		}
		r.state.Complete(id, out)
		r.emit(r.label(id), "ready")
		r.store.SetStep(id, session.Ready, "")
		return out, nil
	}

	defer func() {
		if err != nil {
			r.clearRoutes(ctx, id)
		}
	}()

	plan, err := r.planUpInputs(ctx, id, r.inputsFor(id, deps))
	if err != nil {
		return nil, err
	}

	estimate, _ := r.timings.EstimateUp(id, plan.ref.String())
	start := time.Now()
	stop := r.trackProgress(ctx, id, estimate)
	defer stop()

	r.emit(r.label(id), "up")
	r.store.SetStep(id, session.Running, "")
	// A rerun's Up republishes whatever detail rows are still true; clear
	// the old ones first so a rerun doesn't pile a second copy onto them.
	r.store.ClearStepDetails(id)

	result, err := r.callUp(ctx, plan, start)
	if err != nil {
		return nil, err
	}
	return r.publish(ctx, plan, result, start)
}

// publish applies result to the relay, proxy, port forwards and session, marks
// the step Ready, and records its outputs.
func (r *run) publish(ctx context.Context, plan upPlan, result step.Result, start time.Time) (output.Map, error) {
	name := r.label(plan.id)
	if relayErr := r.wireRelay(ctx, plan.id, result); relayErr != nil {
		return nil, relayErr
	}
	systemThis := output.Map{}
	r.closeStepForwards(plan.id)
	if err := r.exposePorts(ctx, plan.id, result.ExposedPorts, systemThis); err != nil {
		return nil, err
	}
	r.state.SetSystem(plan.id, systemThis)
	r.state.SetContainers(plan.id, result.Containers)
	r.state.Complete(plan.id, result.Outputs)

	for _, d := range result.Details {
		r.emit(name, "detail: "+d.Label)
		r.store.AddStepDetail(plan.id, sessionDetail(d))
	}

	r.emit(name, "ready")
	r.store.SetStep(plan.id, session.Ready, "")
	r.timings.RecordUp(ctx, plan.id, plan.ref.String(), time.Since(start))

	r.store.SetStepOutputs(plan.id, outputRows(result.Outputs))
	return result.Outputs, nil
}

// wireRelay registers result's routes with the host proxy, and tells the
// relay to transparently capture each of result's Containers' egress - a
// builtin:container step reports one, a builtin:kubernetes step one per node,
// treated identically here. A step with none (exec, a resourceless step)
// has nothing to register.
func (r *run) wireRelay(ctx context.Context, id config.StepID, result step.Result) error {
	if err := r.addRoutes(ctx, id, result); err != nil {
		return err
	}
	containers := result.Containers
	for _, c := range containers {
		netnsPath := c.NetnsPath
		if netnsPath == "" {
			continue
		}
		captureID := id.String()
		if len(containers) > 1 {
			captureID += "/" + c.Name
		}
		if err := r.relay.RegisterCapture(ctx, captureID, netnsPath, c.ExcludeCIDRs); err != nil {
			r.reportUpFailure(ctx, id, err)
			return err
		}
	}

	ids := make([]string, 0, len(result.Faults))
	for _, f := range result.Faults {
		// A plugin builds a fault ID from the bare step name, which both
		// scopes can use.
		f.ID = id.Scope.String() + "." + f.ID
		if err := r.relay.ApplyFault(ctx, f); err != nil {
			r.reportUpFailure(ctx, id, err)
			return err
		}
		ids = append(ids, f.ID)
	}
	r.state.SetFaults(id, ids)
	return nil
}

// sessionDetail is the console row for d.
func sessionDetail(d step.Detail) session.Detail {
	return session.Detail{
		Label:     d.Label,
		Value:     d.Value.String,
		Copyable:  d.Copyable,
		Href:      d.Href,
		Sensitive: d.Value.Sensitive,
	}
}

// proxyRoute is the proxy's form of rt.
func proxyRoute(rt step.Route) proxy.Route {
	mode := proxy.RouteModeMITM
	switch rt.Mode {
	case step.RouteModeMITM:
	case step.RouteModePassthrough:
		mode = proxy.RouteModePassthrough
	case step.RouteModeRaw:
		mode = proxy.RouteModeRaw
	}
	route := proxy.Route{Host: rt.Host, Upstream: rt.Upstream.Addr, TLS: rt.TLS, Mode: mode}
	if rt.Upstream.Relay != nil {
		route.Upstream = rt.Upstream.Relay.Target
		route.Relay = rt.Upstream.Relay.Relay
	}
	return route
}

// addRoutes replaces id's routes in the host proxy with result's, and, for a
// route marked Intercept, registers it with the relay too - its own DNS
// answers for the host, and it opens a listener for the route's declared
// ports. The egress hosts that prepare set stay in place.
func (r *run) addRoutes(ctx context.Context, id config.StepID, result step.Result) error {
	name := r.label(id)
	routes := make([]proxy.Route, 0, len(result.Routes))
	var intercepts []relay.Intercept
	for _, route := range result.Routes {
		routes = append(routes, proxyRoute(route))
		if route.Intercept != nil {
			intercepts = append(intercepts, relay.Intercept{Host: route.Host, Ports: route.Intercept.Ports})
		}
	}
	r.proxy.SetRoutes(id.String(), routes)
	for _, route := range result.Routes {
		r.emit(name, "serving https://"+route.Host)
	}

	if len(intercepts) == 0 && !r.state.Intercepting(id) {
		return nil
	}
	// A failed call may still have registered some, so the flag stays set
	// for clearRoutes to retry the release.
	if len(intercepts) > 0 {
		r.state.SetIntercepting(id, true)
	}
	if err := r.relay.SetIntercepts(ctx, id.String(), intercepts); err != nil {
		r.reportUpFailure(ctx, id, err)
		return err
	}
	if len(intercepts) == 0 {
		r.state.SetIntercepting(id, false)
	}
	return nil
}

// clearRoutes removes the routes and egress hosts name owns, and releases
// its intercepts in the relay. Teardown runs no proxy and no relay, so either
// can be nil.
func (r *run) clearRoutes(ctx context.Context, id config.StepID) {
	if r.proxy != nil {
		r.proxy.ClearStep(id.String())
	}
	r.releaseIntercept(ctx, id)
}

// releaseIntercept releases the intercepts id registered with the relay.
// Teardown runs no relay, so it can be nil.
func (r *run) releaseIntercept(ctx context.Context, id config.StepID) {
	if r.relay == nil || !r.state.Intercepting(id) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), relayReleaseTimeout)
	defer cancel()
	if err := r.relay.SetIntercepts(ctx, id.String(), nil); err != nil {
		r.emit(r.label(id), "warning: release intercepts: "+err.Error())
		return
	}
	r.state.SetIntercepting(id, false)
}

// relayReleaseTimeout bounds the relay call that releases a step's intercepts.
const relayReleaseTimeout = 10 * time.Second

// up walks r.graph once. Nodes of both scopes share the walk and its
// MaxParallel budget, so only dependencies order them: an env node that
// needs no setup node does not wait for setup.
func (r *run) up(ctx context.Context) error {
	g := r.graph.dag()
	results, err := dag.Walk(ctx, g, r.upNode, r.cfg.Engine.MaxParallel)
	for _, id := range g.Steps() {
		if _, ok := results[id]; !ok {
			r.store.SetStepIfState(id, session.Pending, session.Skipped, "")
		}
	}
	return err
}

// releaseIntercepts releases the relay intercepts of every node of scope,
// leaving the node itself in place.
func (r *run) releaseIntercepts(ctx context.Context, scope config.Scope) {
	for _, id := range r.state.InterceptingIDs() {
		if id.Scope == scope {
			r.releaseIntercept(ctx, id)
		}
	}
}

// clearFaults removes every fault name's last Up applied, regardless of
// whether name's own plugin implements Downer at all - a netem qdisc is
// relay-side state a plugin process has no way to reach directly (see
// wireRelay), so this must run engine-side, unconditionally, on the way
// down. Does nothing for a step that never applied one. A ClearFault
// failure (a namespace that's already gone, e.g. its container step was
// torn down first) is logged, not fatal - the fault is moot either way.
func (r *run) clearFaults(ctx context.Context, id config.StepID) {
	name := r.label(id)
	for _, fault := range r.state.TakeFaults(id) {
		if err := r.relay.ClearFault(ctx, fault); err != nil {
			r.emit(name, "warning: clear fault: "+err.Error())
		}
	}
}
