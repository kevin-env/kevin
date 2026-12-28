package engine

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/container/engines"
	"github.com/kevin-env/kevin/internal/plugins/load"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/statedir"
	"github.com/kevin-env/kevin/internal/ui/termui"
)

// host is what Run and Teardown both need before they can touch a step: the
// loaded environment with its plugins running, and the container runtime.
type host struct {
	load.Loaded

	Runtime   Runtime
	Workspace string

	// Graph is the validated dependency graph of both scopes.
	Graph *executionGraph

	// Events is where step output goes, resolved from [Options.Events].
	Events io.Writer

	live bool
}

// bootstrap loads the environment, starts its plugins and picks the
// container runtime. The caller must Close the host. On error everything
// bootstrap started is already stopped.
func bootstrap(ctx context.Context, opts Options) (*host, error) {
	live := wantsLiveUI(ctx, opts)
	loaded, err := load.Load(ctx, load.Options{
		Dir: opts.Dir, Name: opts.Name, Tags: opts.Tags,
		Vars: config.VariableInputs{File: opts.VarFile, Set: opts.Vars},
	})
	if err != nil {
		loaded.Close()
		return nil, err
	}
	graph, err := newExecutionGraph(loaded.Config)
	if err != nil {
		loaded.Close()
		return nil, err
	}
	rt := opts.Runtime
	if rt == nil {
		rt = engines.For(opts.Engine)
	}
	return &host{
		Loaded:    loaded,
		Runtime:   rt,
		Workspace: statedir.For(loaded.Config.Dir, loaded.Config.Name).Workspace(),
		Graph:     graph,
		Events:    eventsWriter(opts, live),
		live:      live,
	}, nil
}

func bootstrapRun(ctx context.Context, opts Options) (*host, error) {
	h, err := bootstrap(ctx, opts)
	if err != nil {
		return nil, err
	}
	if err := validateSetupEnsure(h); err != nil {
		h.Close()
		return nil, err
	}
	return h, nil
}

func validateSetupEnsure(h *host) error {
	names := make([]string, 0, len(h.Config.Setup))
	for name := range h.Config.Setup {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ref := h.Config.Setup[name].Uses
		st, _ := h.Caps[ref.Plugin].Step(ref.Step)
		if !st.Ensure {
			return fmt.Errorf("engine: setup step %q: %s:%s does not support Ensure", name, ref.Plugin, ref.Step)
		}
	}
	return nil
}

// Close stops the plugins.
func (h *host) Close() {
	h.Loaded.Close()
}

// startUI starts the terminal step list when the terminal wants one, and
// returns the func that stops it.
func (h *host) startUI(ctx context.Context, store *session.Store) func() {
	if !h.live {
		return func() {}
	}
	return termui.New(os.Stderr).Start(ctx, store)
}

// fill sets the parts of r that come from the loaded environment.
func (r *run) fill(h *host) {
	r.plugins = stepPlugins(h.Plugins)
	r.caps = h.Caps
	r.project = statedir.For(h.Config.Dir, h.Config.Name).Vars()
}

// stopRelayIfAlone closes rl, on removing scope, unless the other scope is
// still live and sharing it.
func (r *run) stopRelayIfAlone(ctx context.Context, rl trafficRelay, scope config.Scope) error {
	otherLive, err := r.otherScopeLive(ctx, scope)
	if err != nil || len(otherLive) > 0 {
		return err
	}
	return rl.Close()
}
