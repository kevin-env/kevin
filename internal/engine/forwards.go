package engine

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/relay/portforward"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/step"
)

// forward is a local loopback listener that r.up opened for a relay-routed
// exposed port - a [portforward.TCP] or a [portforward.UDP] - closed at
// session teardown by closeForwards.
type forward interface {
	Addr() net.Addr
	Close() error
}

var (
	_ forward = (*portforward.TCP)(nil)
	_ forward = (*portforward.UDP)(nil)
)

// addForward records f under step for closeForwards to close at session
// teardown. Concurrent DAG steps call this from separate goroutines during
// r.up.
func (r *run) addForward(id config.StepID, f forward) {
	r.state.AddForward(id, f)
}

// closeStepForwards closes the forwards a previous Up of step opened, so a
// rerun does not stack listeners.
func (r *run) closeStepForwards(id config.StepID) {
	for _, f := range r.state.TakeForwards(id) {
		_ = f.Close()
	}
}

// exposePorts runs exposePort for each of eps, and reports the step failed on
// the first error.
func (r *run) exposePorts(ctx context.Context, id config.StepID, eps []step.ExposedPort, systemThis output.Map) error {
	for _, ep := range eps {
		if err := r.exposePort(ctx, id, ep, systemThis); err != nil {
			r.reportUpFailure(ctx, id, err)
			return err
		}
	}
	return nil
}

// exposePort records ep's upstream as a system output, and - for a
// relay-routed entry - opens a local forward for it (a TCP dial-per-
// connection forward, or a UDP ASSOCIATE session, by ep's protocol),
// recording that too. A failed UDP forward is an error; a failed TCP one is
// only a warning.
func (r *run) exposePort(ctx context.Context, id config.StepID, ep step.ExposedPort, systemThis output.Map) error {
	name := r.label(id)
	udp := ep.Protocol == step.UDP
	r.emit(name, fmt.Sprintf("exposing %s %s at %s", ep.Protocol, ep.Name, ep.Upstream.Dial()))
	systemThis["expose_"+ep.Name] = output.Value{String: ep.Upstream.Dial()}

	target := ep.Upstream.Relay
	if target == nil {
		return nil
	}
	spec := portforward.Spec{
		Name:          ep.Name,
		Relay:         target.Relay,
		Target:        target.Target,
		HostPort:      ep.HostPort,
		RelayUDPAddrs: ep.RelayUDPAddrs,
	}
	var pf forward
	var fwdErr error
	if udp {
		pf, fwdErr = portforward.StartUDP(ctx, spec)
	} else {
		pf, fwdErr = portforward.StartTCP(ctx, spec)
	}
	if fwdErr != nil {
		if udp {
			return fmt.Errorf("local forward for %s: %w", ep.Name, fwdErr)
		}
		r.emit(name, "warning: local forward for "+ep.Name+": "+fwdErr.Error())
		return nil
	}
	r.addForward(id, pf)
	addr := pf.Addr().String()
	r.emit(name, fmt.Sprintf("forwarding %s at %s", ep.Name, addr))
	r.store.AddStepDetail(id, session.Detail{
		Label: ep.Name + " (local)", Value: addr, Copyable: true,
	})
	systemThis["forward_"+ep.Name] = output.Value{String: addr}
	return nil
}

// closeForwards closes every forward listener r.up opened.
func (r *run) closeForwards() error {
	forwards := r.state.TakeAllForwards()
	var errs []error
	for _, fs := range forwards {
		for _, pf := range fs {
			errs = append(errs, pf.Close())
		}
	}
	return errors.Join(errs...)
}
