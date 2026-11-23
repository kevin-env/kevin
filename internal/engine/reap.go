package engine

import (
	"context"
	"errors"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/relay"
)

// reap removes the docker resources of the project that no step removed. A
// crash of a plugin can leave a container behind, and the labels find it.
//
// reap skips a relay-role container (shutdown/Teardown own its lifecycle)
// and a still-live resource of the other scope (see otherScopeLive),
// leaving the shared project network in place when it finds one.
func (r *run) reap(ctx context.Context) error {
	names, err := r.runtime.ListByLabel(ctx, container.LabelProject, r.cfg.Project)
	if err != nil {
		return err
	}
	relays, err := r.runtime.ListByLabel(ctx, container.LabelRole, relay.Role)
	if err != nil {
		return err
	}

	skip := make(map[string]struct{}, len(relays))
	for _, name := range relays {
		skip[name] = struct{}{}
	}

	otherLive, err := r.otherScopeLive(ctx)
	if err != nil {
		return err
	}
	for name := range otherLive {
		skip[name] = struct{}{}
	}

	var errs []error
	for _, name := range names {
		if _, ok := skip[name]; ok {
			continue
		}
		r.emit(name, "orphan, removing")
		if removeErr := r.runtime.Remove(ctx, name); removeErr != nil {
			errs = append(errs, removeErr)
		}
	}

	if len(otherLive) == 0 {
		// A container that carries no label of this project, or one of its
		// own other scope, may still be attached. The next run removes the
		// network once it is empty.
		if netErr := r.runtime.NetworkRemove(ctx, networkName(r.cfg.Project)); !errors.Is(netErr, container.ErrNetworkInUse) {
			errs = append(errs, netErr)
		}
	}
	return errors.Join(errs...)
}

// otherScopeLive reports the container names of this project's other scope
// (setup or env) that are still live.
func (r *run) otherScopeLive(ctx context.Context) (map[string]struct{}, error) {
	otherScope := config.ScopeSetup
	if r.scope == config.ScopeSetup {
		otherScope = config.ScopeEnv
	}

	names, err := r.runtime.ListByLabel(ctx, container.LabelScope, container.ScopeLabel(r.cfg.Project, otherScope.String()))
	if err != nil {
		return nil, err
	}

	live := make(map[string]struct{}, len(names))
	for _, name := range names {
		live[name] = struct{}{}
	}
	return live, nil
}
