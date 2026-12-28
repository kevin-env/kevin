// Package engine creates a kevin environment and removes it again.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-isatty"
	"golang.org/x/sync/singleflight"

	"github.com/kevin-env/kevin/internal/command"
	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/logging"
	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/pki/ca"
	"github.com/kevin-env/kevin/internal/plugins/launcher"
	"github.com/kevin-env/kevin/internal/proxy"
	"github.com/kevin-env/kevin/internal/relay"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/statedir"
	"github.com/kevin-env/kevin/internal/step"
	"github.com/kevin-env/kevin/internal/ui/browser"
	"github.com/kevin-env/kevin/internal/ui/console"
	"github.com/kevin-env/kevin/internal/ui/mcpserver"
)

var log = logging.New("engine")

// wantsLiveUI reports whether Run/Teardown should replace the plain
// per-event text stream with termui's live-updating step list: only when
// nothing already claims Events (a caller that supplied its own writer,
// such as a test, always gets the plain stream), stderr is actually a
// terminal, and debug logging is off - debug logging and a redrawing
// block would otherwise interleave and corrupt each other.
func wantsLiveUI(_ context.Context, opts Options) bool {
	return opts.Events == nil &&
		isatty.IsTerminal(os.Stderr.Fd()) &&
		!opts.Debug
}

// eventsWriter picks the writer that emit sends its per-event text lines
// to: the caller's own writer when it gave one, os.Stderr otherwise - or,
// when termui already owns the terminal, io.Discard, since termui's live
// block is what shows that same information instead.
func eventsWriter(opts Options, live bool) io.Writer {
	switch {
	case opts.Events != nil:
		return opts.Events
	case live:
		return io.Discard
	default:
		return os.Stderr
	}
}

// Options control one run.
type Options struct {
	// Dir is the project directory that holds the environment file.
	Dir string

	// Name selects a named environment (<Name>.kevin.<ext> or
	// .<Name>.kevin.<ext>) in Dir over the default; "" selects the
	// unnamed environment.
	Name string

	// Tags injects CUE "@tag" values (see config.Load) into a
	// package-mode environment file. A bare NAME is shorthand for
	// NAME=true. A non-empty Tags is rejected as an error at load time
	// when the resolved environment file declares no CUE package.
	Tags []string

	// VarFile is a var-file path ("KEY=VALUE" per line) supplying
	// variables: block values, or "" for none.
	VarFile string

	// Vars holds each "--var KEY=VALUE" argument, unparsed.
	Vars []string

	// Engine is the resolved container engine. The caller resolves it
	// (--engine/KEVIN_ENGINE, or auto-detection) before calling Run or
	// Teardown - the engine is a host choice, not something the
	// environment file configures.
	Engine step.Engine

	// IPv6 selects whether the project network has IPv6 addressing. The
	// zero value is [IPv6Auto].
	IPv6 IPv6Mode

	// Runtime overrides the container runtime. Nil selects Engine.
	Runtime Runtime

	// StartRelay starts the traffic relay. Nil uses relay.Start.
	StartRelay func(context.Context, container.Containers, relay.Options) (Relay, error)

	// Mode selects what Run brings up: [RunEnvironment] or [RunSetup].
	Mode RunMode

	// Keep waits for ctx like a normal run, but removes no step on exit.
	Keep bool

	// NoWait returns as soon as the steps are up, instead of blocking until
	// ctx is canceled. setup uses this: its steps persist across runs, so
	// the command must exit rather than hold the process open. NoWait
	// implies Keep - a step that returns before Down never removes anything.
	NoWait bool

	// Debug is whether the caller asked for debug-level terminal logging.
	// A live-updating step list would corrupt that interleaved output, so
	// wantsLiveUI falls back to the plain per-event text stream when it's
	// set.
	Debug bool

	// Open opens the console URL in the default browser once it's listening.
	Open bool

	// Events receives step output. The default is os.Stderr.
	Events io.Writer

	// OnEnvironment receives the environment that Run builds, once every
	// server binds and before any step runs. A caller reads the proxy
	// address, the console address, or the relay address through this hook.
	OnEnvironment func(step.Env)
}

// RunMode selects what Run brings up.
type RunMode uint8

const (
	// RunEnvironment walks one graph of every setup and env step: setup
	// steps through Ensure, env steps through Up. On exit Run removes the
	// env steps and keeps the setup steps.
	RunEnvironment RunMode = iota + 1

	// RunSetup walks the setup steps only, through Ensure, and removes
	// nothing on exit.
	RunSetup
)

// Valid reports whether m is one of the run modes.
func (m RunMode) Valid() bool {
	return m == RunEnvironment || m == RunSetup
}

// selects returns the part of g that m walks.
func (m RunMode) selects(g *executionGraph) *executionGraph {
	if m == RunSetup {
		return g.scope(config.ScopeSetup)
	}
	return g
}

// Run loads the environment, starts its plugins, and brings up the steps that
// opts.Mode selects, in one walk of their dependency graph. Run then blocks
// until ctx is canceled, and removes the env steps in reverse order, even
// when a step failed. Run never removes a setup step.
//
// With [Options.Keep], Run still blocks until ctx is canceled, but removes
// nothing.
func Run(ctx context.Context, opts Options) (runErr error) {
	if !opts.Mode.Valid() {
		return fmt.Errorf("engine: run needs a mode, got %d", opts.Mode)
	}
	h, err := bootstrapRun(ctx, opts)
	if err != nil {
		return err
	}
	cfg, rt := h.Config, h.Runtime

	// r exists from here on, and every subsequent early return past this
	// point has already created some project-labeled docker resource
	// (network, relay). committed flips true only once r.up is about to
	// run - shutdown owns cleanup from there.
	r := &run{cfg: cfg, runtime: rt, mode: opts.Mode, graph: opts.Mode.selects(h.Graph), events: h.Events}
	committed := false
	var logs *sessionLogs
	var svc *services
	defer func() {
		if !committed {
			runErr = errors.Join(runErr, r.shutdown(ctx, r.relay, false))
		}
		closeErr := r.closeForwards()
		if svc != nil {
			closeErr = errors.Join(closeErr, svc.Close())
		}
		if logs != nil {
			logs.Close()
		}
		h.Close()
		runErr = errors.Join(runErr, closeErr)
	}()

	workspace, authority, err := prepare(ctx, cfg, rt, opts.IPv6)
	if err != nil {
		return err
	}
	openedLogs, err := openSessionLogs(workspace)
	if err != nil {
		return err
	}
	logs = &openedLogs

	svc, err = r.startServices(ctx, h, opts, prepared{Workspace: workspace, Authority: authority, Logs: *logs})
	if err != nil {
		return err
	}
	store, rl := r.store, svc.relay

	env := environment(cfg, opts.Engine, &liveServices{
		ProxyAddr:           svc.proxy.addr,
		ConsoleAddr:         svc.web.addr,
		Relay:               rl.Addr(),
		RelayProxy:          rl.ProxyEndpoint(),
		RelaySOCKS5Addr:     rl.SOCKS5Addr(),
		RelaySOCKS5UDPAddrs: rl.SOCKS5UDPAddrs(),
	})
	r.env = env
	r.project["http_proxy_addr"] = svc.proxy.addr
	r.project["relay"] = rl.Addr()
	notifyEnvironment(opts, env)

	if err := h.Configure(ctx, env); err != nil {
		return err
	}

	if err := r.registerSteps(store); err != nil {
		return err
	}

	defer h.startUI(ctx, store)()

	// Every step's own resources are now shutdown's responsibility, called
	// unconditionally below - the deferred cleanup above must step aside.
	committed = true

	_ = r.up(ctx)
	stopWatch := r.startWatch(ctx, opts.NoWait)
	awaitDone(ctx, opts.NoWait)
	r.reruns.stop()
	stopWatch()

	// The session's error reflects the steps still Failed when the caller
	// canceled ctx, not r.up's original upErr: a step a rerun fixed along
	// the way does not count against the exit code. It is read before
	// shutdown, whose Down turns a failed step's row into Removed.
	stepErr := r.finalStepErr()

	// keep leaves the environment's own resources (containers, network,
	// CA, relay) in place; this process's own proxy/console still shut
	// down normally either way.
	return errors.Join(stepErr, r.shutdown(ctx, rl, opts.Keep || opts.NoWait))
}

// awaitDone waits for ctx to be canceled, unless noWait is set. Reaching
// this line usually means every step is up; a failed step keeps the
// session alive - proxy, console, everything - so its console card's
// rerun button can fix it without restarting the whole environment.
func awaitDone(ctx context.Context, noWait bool) {
	if noWait {
		return
	}
	<-ctx.Done()
}

// openBrowser opens url, and logs a failure rather than failing the run.
func openBrowser(ctx context.Context, url string) {
	if err := browser.Open(ctx, command.DefaultStarter, url); err != nil {
		log.Ctx(ctx).Warn("open browser", "error", err)
	}
}

// shutdownTimeout bounds how long shutdown waits for steps, the relay, and
// orphans to be removed.
const shutdownTimeout = 5 * time.Minute

// shutdown removes the run's env steps and releases the routes the session
// registered for its setup steps. keep leaves every resource, including the
// relay, in place; otherwise the relay only stops if no setup resource is
// still live and sharing it.
func (r *run) shutdown(ctx context.Context, rl trafficRelay, keep bool) error {
	// Removal needs a live context. Reaching this line usually means that the
	// user pressed Ctrl-C, which already canceled ctx. The timeout keeps a
	// hung container engine from holding the process forever.
	downCtx, cancelDown := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancelDown()
	return r.drainAndShutdown(downCtx, rl, keep)
}

func (r *run) drainAndShutdown(ctx context.Context, rl trafficRelay, keep bool) error {
	r.reruns.stop()
	// A setup run has no authority to destroy retained setup resources, even
	// when it fails before any steps are dispatched.
	keep = keep || r.mode == RunSetup
	var downErr error
	if !keep {
		downErr = r.down(ctx, config.ScopeEnv)
	}
	// Setup resources outlive the session, but the intercepts the session
	// registered for them point at this process's proxy.
	r.releaseIntercepts(ctx, config.ScopeSetup)
	if downErr != nil {
		// Reaping could remove prerequisites kept by the reverse walk.
		return downErr
	}

	var relayErr error
	if !keep && rl != nil {
		// rl is nil when Run's own early cleanup calls this before the
		// relay ever started. Stop the relay before reap removes the
		// network: a container still joined to the network blocks the
		// removal.
		relayErr = r.stopRelayIfAlone(ctx, rl, config.ScopeEnv)
	}
	var reapErr error
	if !keep {
		reapErr = r.reap(ctx, config.ScopeEnv)
	}
	return errors.Join(downErr, relayErr, reapErr)
}

// finalStepErr joins one error per step that still reports Failed when the
// session ends - what a rerun never fixed.
func (r *run) finalStepErr() error {
	var errs []error
	for _, s := range r.store.Snapshot().Steps {
		if s.State == session.Failed {
			errs = append(errs, fmt.Errorf("%s: %s", r.label(s.ID()), s.Message))
		}
	}
	return errors.Join(errs...)
}

// relayStart is what startRelay needs beyond the environment file.
type relayStart struct {
	// ProxyAddr is where the proxy listens on the host. The relay reaches it
	// through the tunnel that Start opens.
	ProxyAddr string

	// Scope labels the relay container: setup for a setup-only run, env
	// otherwise.
	Scope config.Scope

	// Authority mints the relay's control channel certificates.
	Authority *ca.CA
}

// startRelay starts the relay.
//
//nolint:ireturn // The caller supplies the relay implementation through Options.StartRelay.
func (opts Options) startRelay(ctx context.Context, rt container.Containers, cfg *config.Config, start relayStart) (Relay, error) {
	starter := opts.StartRelay
	if starter == nil {
		starter = func(ctx context.Context, rt container.Containers, opts relay.Options) (Relay, error) {
			return relay.Start(ctx, rt, opts)
		}
	}
	rl, err := starter(ctx, rt, relay.Options{
		Project:       cfg.Project,
		Network:       networkName(cfg.Project),
		Domain:        cfg.Domain,
		ProxyAddr:     start.ProxyAddr,
		Image:         relay.Ref(cfg.Relay.Image),
		Scope:         start.Scope,
		Authority:     start.Authority,
		FakeIPv4Range: cfg.Relay.Intercept.IPv4Range,
		FakeIPv6Range: cfg.Relay.Intercept.IPv6Range,
	})
	if err != nil {
		return nil, err
	}

	log.Ctx(ctx).Info("relay listening", "addr", rl.Addr())
	return rl, nil
}

// notifyEnvironment calls opts.OnEnvironment with env, when the caller set
// the hook.
func notifyEnvironment(opts Options, env step.Env) {
	if opts.OnEnvironment != nil {
		opts.OnEnvironment(env)
	}
}

// prepare creates the workspace, the shared network, and the authority. It
// returns the workspace path and the authority.
func prepare(ctx context.Context, cfg *config.Config, rt networkPreparer, ipv6 IPv6Mode) (string, *ca.CA, error) {
	workspace := statedir.For(cfg.Dir, cfg.Name).Workspace()
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return "", nil, fmt.Errorf("supervisor: create %s: %w", workspace, err)
	}

	if err := rt.Available(ctx); err != nil {
		return "", nil, err
	}
	labels := map[string]string{container.LabelProject: cfg.Project}
	if err := createNetwork(ctx, rt, networkName(cfg.Project), labels, ipv6); err != nil {
		return "", nil, err
	}

	manager := ca.NewManager(cfg.Dir, cfg.Name, cfg.Project, ca.Options{})
	if _, err := manager.LoadOrGenerateRoot(); err != nil {
		return "", nil, err
	}
	authority, err := manager.LoadOrGenerateIntermediate()
	if err != nil {
		return "", nil, err
	}
	return workspace, authority, nil
}

// stepNames lists every step of the environment, in both scopes. A workload of
// one scope can still reach a workload of the other.
func stepNames(cfg *config.Config) []string {
	names := make([]string, 0, len(cfg.Setup)+len(cfg.Env))
	for name := range cfg.Setup {
		names = append(names, name)
	}
	for name := range cfg.Env {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// networkName is the docker network of one project.
func networkName(project string) string { return "kevin-" + project }

// proxyEnv is the proxy environment for a workload. relayProxy is the
// host:port of the relay's proxy port: a workload reaches the proxy through
// the relay, and never on the host. NO_PROXY keeps traffic between two
// workloads away from the proxy. Pass every step name: a step reaches another
// by that name on the docker network, and the proxy runs outside the network
// and cannot resolve it.
func proxyEnv(relayProxy, network string, steps []string) map[string]string {
	endpoint := "http://" + relayProxy

	return map[string]string{
		"HTTP_PROXY":  endpoint,
		"HTTPS_PROXY": endpoint,
		"http_proxy":  endpoint,
		"https_proxy": endpoint,
		"NO_PROXY":    noProxy(network, steps),
		"no_proxy":    noProxy(network, steps),
	}
}

// noProxy lists the destinations that a workload reaches directly.
func noProxy(network string, steps []string) string {
	direct := make([]string, 0, 6+len(steps))
	direct = append(direct,
		"localhost",
		"127.0.0.1",
		"::1",
		network,
		".svc",
		".cluster.local",
	)
	// A step joins the network under its own name. That name resolves inside
	// the network and nowhere else.
	return strings.Join(append(direct, steps...), ",")
}

// progressTick is how often trackProgress reports an estimate to the
// console while a step runs.
const progressTick = 500 * time.Millisecond

// progressCap bounds the reported fraction below 100%: the estimate is a
// median of past runs, and a real run may still take longer.
const progressCap = 0.95

// liveServices is what a running session adds to the plugin environment.
type liveServices struct {
	ProxyAddr           string
	ConsoleAddr         string
	Relay               string
	RelayProxy          string
	RelaySOCKS5Addr     string
	RelaySOCKS5UDPAddrs map[int]string
}

// environment is the plugin environment of the session. It names no scope:
// Configure is scope-neutral, and each lifecycle request sets the scope of
// its own node (see envFor). live is nil when no proxy, console or relay
// runs: Teardown, and a command that only exports steps.
func environment(cfg *config.Config, engine step.Engine, live *liveServices) step.Env {
	network := networkName(cfg.Project)
	env := step.Env{
		Project:    cfg.Project,
		Workspace:  statedir.For(cfg.Dir, cfg.Name).Workspace(),
		Network:    network,
		CAPath:     statedir.ForUser().RootCert(),
		Domain:     cfg.Domain,
		ProjectDir: cfg.Dir,
		Engine:     engine,
	}
	if live != nil {
		env.HTTPProxyAddr = live.ProxyAddr
		env.ConsoleAddr = live.ConsoleAddr
		env.ProxyEnv = proxyEnv(live.RelayProxy, network, stepNames(cfg))
		env.Relay = live.Relay
		env.RelaySOCKS5Addr = live.RelaySOCKS5Addr
		env.RelaySOCKS5UDPAddrs = live.RelaySOCKS5UDPAddrs
	}
	return env
}

// Teardown removes the declared setup steps, in reverse dependency order,
// whether or not each is present. A Down must be idempotent, thus a step that
// is gone already is not an error. Inputs come from Export, since no run is
// live. A step whose inputs cannot be recovered is not removed, and neither
// is anything it needs; independent branches are still removed.
func Teardown(ctx context.Context, opts Options) error {
	h, err := bootstrap(ctx, opts)
	if err != nil {
		return err
	}
	defer h.Close()
	cfg, rt, workspace := h.Config, h.Runtime, h.Workspace

	env := environment(cfg, opts.Engine, nil)
	if err = h.Configure(ctx, env); err != nil {
		return err
	}

	stepLog, err := openNDJSONLog(workspace, statedir.LogsFile)
	if err != nil {
		return err
	}
	defer func() { _ = stepLog.Close() }()

	r := &run{
		cfg:     cfg,
		runtime: rt,
		graph:   h.Graph.scope(config.ScopeSetup),
		events:  h.Events,
		// Teardown serves no page - just a store for r's step-mutation calls
		// and, when live, the terminal UI to read.
		store:   session.NewStore(),
		env:     env,
		timings: loadTimings(ctx, filepath.Join(workspace, timingsFileName)),
		stepLog: stepLog.Logger,

		ownership: loadOwnership(ctx, filepath.Join(workspace, ownershipFileName)),
	}
	// No proxy runs during Teardown, so unlike Run, there's no
	// http_proxy_addr in r.project to offer - the CA files still exist on
	// disk regardless.
	r.fill(h)
	r.recoverSetupInputs(ctx)

	if err := r.registerSteps(r.store); err != nil {
		return err
	}

	defer h.startUI(ctx, r.store)()

	downErr := r.down(ctx, config.ScopeSetup)
	if downErr != nil {
		return downErr
	}

	// Teardown is the only place a setup-owned relay is ever removed for
	// good - shutdown leaves it up while setup is still live, reap always
	// skips it. Stop it before reap removes the network, same as shutdown.
	relayErr := r.closeSetupRelay(ctx, cfg)

	// reap runs last: it sweeps any orphaned container behind, then the
	// project network - but only once nothing in the env scope is still
	// live and sharing that network with this project's setup scope.
	return errors.Join(downErr, relayErr, r.reap(ctx, config.ScopeSetup))
}

// recoverSetupInputs records every declared setup node as a removal
// candidate, with the outputs its Export recovers. Dependencies go first, so
// a step's own Export can read their outputs. A step whose Export fails keeps
// nil outputs and is recorded in r.unexported: Down still runs for it, but a
// dependent whose with block needs those outputs fails to render and is not
// removed.
func (r *run) recoverSetupInputs(ctx context.Context) {
	r.unexported = make(map[config.StepID]error)
	for _, id := range r.graph.dag().TopoSort() {
		r.state.Complete(id, nil)
		var outputs output.Map
		var err error
		if grp, ok := r.graph.group(id); ok {
			outputs, err = r.recoverGroupOutputs(id, grp)
		} else {
			var exported exportedStep
			exported, err = r.exportCrossScopeStep(ctx, id.Name)
			outputs = exported.Outputs
		}
		if err != nil {
			r.unexported[id] = r.withoutOutputs(id, err)
			continue
		}
		r.state.Complete(id, outputs)
	}
}

// recoverGroupOutputs evaluates the outputs of the setup group id from the
// outputs its members recovered.
func (r *run) recoverGroupOutputs(id config.StepID, grp config.Group) (output.Map, error) {
	current := r.state.Current()
	members := make(map[string]output.Map, len(grp.Members))
	for _, member := range grp.Members {
		members[member] = current[config.StepID{Scope: id.Scope, Name: config.MemberName(id.Name, member)}]
	}
	return evalGroupOutputs(id.Name, grp, members)
}

// closeSetupRelay removes the project's relay container, if one exists and
// the env scope isn't still live and sharing it.
func (r *run) closeSetupRelay(ctx context.Context, cfg *config.Config) error {
	rl, err := relay.Lookup(ctx, r.runtime, cfg.Project, networkName(cfg.Project))
	if err != nil || rl == nil {
		return err
	}
	return r.stopRelayIfAlone(ctx, rl, config.ScopeSetup)
}

type run struct {
	cfg     *config.Config
	runtime projectRuntime
	proxy   routeTable
	store   *session.Store

	// mode is what Run brings up; zero outside Run.
	mode RunMode

	// graph holds the nodes this command acts on and their edges: both
	// scopes for a run, the setup scope for a setup run or Teardown. Every
	// node carries its own scope, so nothing below decides by a run-wide one.
	graph *executionGraph

	plugins    map[string]stepPlugin
	caps       map[string]launcher.Info
	env        step.Env
	project    map[string]string
	relay      trafficRelay
	toolRoutes map[string]toolRoute
	events     io.Writer
	timings    *timingStore
	stepLog    *slog.Logger
	ownership  *ownershipStore

	state   runState
	reruns  rerunGate
	rerunMu sync.Mutex

	// exportGroup deduplicates concurrent exportCrossScopeStep calls for
	// the same setup step name, so several consumers share one Export call
	// instead of each triggering their own. Unlike a plain cache,
	// singleflight forgets a call once it completes - a failed call never
	// poisons a later, independent retry.
	exportGroup singleflight.Group

	// unexported holds the Export error of each node Teardown could not
	// recover outputs for.
	unexported map[config.StepID]error
}

// envFor returns the session's plugin environment for a request about id.
func (r *run) envFor(id config.StepID) step.Env {
	env := r.env
	env.Scope = id.Scope
	return env
}

// label is how id appears in event lines and messages: its bare name, or its
// scoped name when both scopes use that name.
func (r *run) label(id config.StepID) string {
	if r.cfg == nil {
		return id.Name
	}
	other := config.ScopeSetup
	if id.Scope == config.ScopeSetup {
		other = config.ScopeEnv
	}
	if _, ok := r.cfg.Steps(other)[id.Name]; ok {
		return id.String()
	}
	if _, ok := r.cfg.Groups(other)[id.Name]; ok {
		return id.String()
	}
	return id.Name
}

// services are the servers and relay a running session owns.
type services struct {
	proxy *proxyServer
	relay Relay
	web   *consoleServer
}

// Close stops the proxy and the console. It does not stop the relay.
func (s *services) Close() error {
	return errors.Join(s.proxy.Close(), s.web.Close())
}

// prepared is what Run sets up before it starts any server.
type prepared struct {
	Workspace string
	Authority *ca.CA
	Logs      sessionLogs
}

// startServices starts the proxy, the relay and the console, and wires them
// into r. On error it stops whatever it started.
func (r *run) startServices(ctx context.Context, h *host, opts Options, p prepared) (_ *services, err error) {
	cfg := h.Config
	network := networkName(cfg.Project)
	store := session.NewStore()

	server, err := startProxy(ctx, h.Runtime, p.Authority, proxyOptionsFor(cfg, network, recordRequest(store, p.Logs.Traffic.Logger)))
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = server.Close()
		}
	}()
	log.Ctx(ctx).Info("proxy listening", "addr", server.addr)

	relayScope := config.ScopeEnv
	if opts.Mode == RunSetup {
		relayScope = config.ScopeSetup
	}
	rl, err := opts.startRelay(ctx, h.Runtime, cfg, relayStart{ProxyAddr: server.addr, Scope: relayScope, Authority: p.Authority})
	if err != nil {
		return nil, err
	}
	r.relay = rl

	store.SetProxyAddr(server.addr)
	r.proxy = server.proxy
	r.store = store
	r.fill(h)
	r.timings = loadTimings(ctx, filepath.Join(p.Workspace, timingsFileName))
	r.stepLog = p.Logs.Step.Logger
	r.ownership = loadOwnership(ctx, filepath.Join(p.Workspace, ownershipFileName))
	tools, toolRoutes := collectTools(ctx, r.graph.steps(), h.Caps)
	r.toolRoutes = toolRoutes

	web, err := startConsole(ctx, r.newMux(cfg, p.Workspace, server.proxy, tools), cfg.Console.Listen)
	if err != nil {
		return nil, err
	}
	consoleURL := "http://" + web.addr
	log.Ctx(ctx).Info("console listening", "url", consoleURL)
	log.Ctx(ctx).Info("mcp listening", "url", consoleURL+mcpserver.Path)
	if opts.Open {
		go openBrowser(ctx, consoleURL)
	}
	return &services{proxy: server, relay: rl, web: web}, nil
}

// sessionLogs are the NDJSON logs a running session writes.
type sessionLogs struct {
	Step    ndjsonLog
	Traffic ndjsonLog
}

// openSessionLogs opens the step and traffic logs under workspace.
func openSessionLogs(workspace string) (sessionLogs, error) {
	step, err := openNDJSONLog(workspace, statedir.LogsFile)
	if err != nil {
		return sessionLogs{}, err
	}
	traffic, err := openNDJSONLog(workspace, trafficFileName)
	if err != nil {
		_ = step.Close()
		return sessionLogs{}, err
	}
	return sessionLogs{Step: step, Traffic: traffic}, nil
}

// Close closes both logs.
func (l sessionLogs) Close() {
	_ = l.Step.Close()
	_ = l.Traffic.Close()
}

// proxyOptionsFor builds the proxy's options from the environment file.
func proxyOptionsFor(cfg *config.Config, network string, onRecord func(proxy.Record)) proxyOptions {
	return proxyOptions{
		Network:     network,
		Listen:      cfg.Proxy.Listen,
		GatewayPort: cfg.Proxy.GatewayPort,
		Domain:      cfg.Domain,
		Allow:       cfg.Proxy.Egress.Allow,
		Deny:        cfg.Proxy.Egress.Deny,
		Passthrough: cfg.Proxy.Egress.Passthrough,
		OnRecord:    onRecord,
	}
}

// recordRequest returns the proxy's OnRecord hook: it adds each request to
// store and writes it to the traffic log.
func recordRequest(store *session.Store, traffic *slog.Logger) func(proxy.Record) {
	return func(rec proxy.Record) {
		req := session.Request{
			Time:   rec.Time,
			Method: rec.Method,
			Host:   rec.Host,
			Path:   rec.Path,
			Status: rec.Status,
			Millis: rec.Duration.Milliseconds(),
			Routed: rec.Routed,
			Denied: rec.Denied,
		}
		store.Record(req)
		traffic.Info("request",
			"request_time", req.Time, "method", req.Method, "host", req.Host, "path", req.Path,
			"status", req.Status, "millis", req.Millis,
			"routed", req.Routed, "denied", req.Denied)
	}
}

// newMux serves the console pages and the MCP endpoint.
func (r *run) newMux(cfg *config.Config, workspace string, p *proxy.Proxy, tools []mcpserver.ToolDef) *http.ServeMux {
	mcpServer := mcpserver.New(mcpserver.Options{
		Project:  cfg.Project,
		Domain:   cfg.Domain,
		LogsPath: filepath.Join(workspace, statedir.LogsFile),
		View:     r.store,
		Proxy:    egressView{proxy: p},
		Control:  r,
		Tools:    tools,
	})
	view := console.New(console.Config{
		Project: cfg.Project,
		Network: networkName(cfg.Project),
		Store:   r.store,
		Rerun:   r.Rerun,
	})
	mux := http.NewServeMux()
	view.RegisterRoutes(mux)
	mux.Handle(mcpserver.Path, mcpServer.Handler())
	return mux
}
