package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/kevin-env/kevin/internal/plugins/wire"
	"github.com/kevin-env/kevin/internal/uerr"
	"github.com/kevin-env/kevin/protos/pb"
)

// Serve runs p as a kevin plugin. Serve blocks until the supervisor
// disconnects. Serve is the whole body of the main function of a plugin.
func Serve(p Plugin) {
	go exitWhenOrphaned(os.Getppid(), time.Second, func() { os.Exit(1) })
	goplugin.Serve(&goplugin.ServeConfig{
		HandshakeConfig: wire.Handshake,
		VersionedPlugins: map[int]goplugin.PluginSet{
			wire.ProtocolVersion: {wire.Name: &wire.GRPCPlugin{Register: p.register}},
		},
		GRPCServer: goplugin.DefaultGRPCServer,
	})
}

// exitWhenOrphaned calls exit once the parent process is no longer parent.
func exitWhenOrphaned(parent int, interval time.Duration, exit func()) {
	// go-plugin only stops a plugin on a clean Kill, so a killed supervisor would orphan it.
	for range time.Tick(interval) {
		if os.Getppid() != parent {
			exit()
			return
		}
	}
}

// register adds the plugin service for p to the gRPC server of the plugin.
func (p Plugin) register(s *grpc.Server) {
	pb.RegisterPluginServer(s, &server{provider: p})
}

// server translates the gRPC surface into calls on a [Plugin].
type server struct {
	provider Plugin
}

func (s *server) Info(context.Context, *pb.InfoRequest) (*pb.InfoResponse, error) {
	names := slices.Sorted(maps.Keys(s.provider.Steps))
	steps := make([]*pb.StepType, 0, len(names))
	for _, name := range names {
		step := s.provider.Steps[name]
		_, prepares := preparerOf(step)
		_, ensures := ensurerOf(step)
		_, exports := exporterOf(step)
		_, downs := downerOf(step)
		idempotentStep, _ := step.(IdempotentStep)
		toolProvider, hasTools := toolProviderOf(step)
		var tools []*pb.ToolDefinition
		if hasTools {
			for _, t := range toolProvider.Tools() {
				tools = append(tools, &pb.ToolDefinition{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema, ReadOnly: t.ReadOnly})
			}
		}
		steps = append(steps, &pb.StepType{
			Name:       name,
			CueSchema:  step.Schema(),
			Export:     exports,
			Down:       downs,
			Kind:       stepKindToProto(step.Kind()),
			Idempotent: idempotentStep != nil && idempotentStep.Idempotent(),
			Tools:      tools,
			Prepare:    prepares,
			Ensure:     ensures,
		})
	}
	return &pb.InfoResponse{
		Name:         s.provider.Name,
		Version:      s.provider.Version,
		ConfigSchema: s.provider.ConfigSchema,
		Steps:        steps,
		Icon:         s.provider.Icon,
	}, nil
}

func (s *server) Configure(ctx context.Context, req *pb.ConfigureRequest) (*pb.ConfigureResponse, error) {
	config := req.GetConfig()
	if s.provider.Configure == nil {
		if len(config) > 0 {
			return nil, fmt.Errorf("plugin: %q: %w", s.provider.Name, ErrConfigureNotSupported)
		}
		return &pb.ConfigureResponse{}, nil
	}
	if err := s.provider.Configure(ctx, config, envFromProto(req.GetEnv())); err != nil {
		return nil, withUserMessage(err)
	}
	return &pb.ConfigureResponse{}, nil
}

// preparerOf returns step's Preparer, if it has one. A [Typed] step has
// Prepare only when the step it wraps does.
func preparerOf(step Step) (Preparer, bool) { //nolint:ireturn // Preparer is the SDK's contract
	p, ok := step.(Preparer)
	return p, ok && supports(step, capPrepare)
}

// ensurerOf returns step's Ensurer, if it has one. A [Typed] step has Ensure
// only when the step it wraps does.
func ensurerOf(step Step) (Ensurer, bool) { //nolint:ireturn // Ensurer is the SDK's contract
	e, ok := step.(Ensurer)
	return e, ok && supports(step, capEnsure)
}

// downerOf returns step's Downer, if it has one. A [Typed] step has Down only
// when the step it wraps does.
func downerOf(step Step) (Downer, bool) { //nolint:ireturn // Downer is the SDK's contract
	d, ok := step.(Downer)
	return d, ok && supports(step, capDown)
}

// exporterOf returns step's Exporter, if it has one.
func exporterOf(step Step) (Exporter, bool) { //nolint:ireturn // Exporter is the SDK's contract
	e, ok := step.(Exporter)
	return e, ok && supports(step, capExport)
}

// toolProviderOf returns step's ToolProvider, if it has one.
func toolProviderOf(step Step) (ToolProvider, bool) { //nolint:ireturn // ToolProvider is the SDK's contract
	p, ok := step.(ToolProvider)
	return p, ok && supports(step, capTools)
}

// supports reports whether step has the optional part c. A step that is not
// [capable] has whatever its method set shows.
func supports(step Step, c capability) bool {
	if cs, ok := step.(capable); ok {
		return cs.supports(c)
	}
	return true
}

// withUserMessage returns err unchanged, unless err carries a human-facing
// message attached via [Wrap] - then it returns a gRPC status error that
// carries that message as a [pb.UserMessage] detail, so it survives the
// RPC boundary for the supervisor to reconstruct.
func withUserMessage(err error) error {
	var ue *uerr.Error
	if !errors.As(err, &ue) {
		return err
	}
	st, detailErr := status.New(codes.Unknown, err.Error()).
		WithDetails(&pb.UserMessage{Key: ue.Format(), Args: ue.Args()})
	if detailErr != nil {
		return err
	}
	return fmt.Errorf("plugin: %w", st.Err())
}

// step returns the step type that typ names. step returns
// [ErrUnknownStepType] naming every type that the provider offers, when typ
// names none of them.
func (s *server) step(typ string) (Step, error) { //nolint:ireturn // there is no single concrete type to return.
	step, ok := s.provider.Steps[typ]
	if !ok {
		names := slices.Sorted(maps.Keys(s.provider.Steps))
		return nil, fmt.Errorf("plugin: %q offers no step type %q, available: %s: %w",
			s.provider.Name, typ, strings.Join(names, ", "), ErrUnknownStepType)
	}
	return step, nil
}

func (s *server) Up(req *pb.UpRequest, stream grpc.ServerStreamingServer[pb.Event]) error {
	step, err := s.step(req.GetType())
	if err != nil {
		return err
	}

	out := &emitter{stream: stream}

	result, err := step.Up(stream.Context(), upRequestFromProto(req), out)
	return finishUp(out, result, err)
}

func (s *server) Ensure(req *pb.UpRequest, stream grpc.ServerStreamingServer[pb.Event]) error {
	step, err := s.step(req.GetType())
	if err != nil {
		return err
	}
	ensurer, ok := ensurerOf(step)
	if !ok {
		return fmt.Errorf("plugin: %q step type %q: %w", s.provider.Name, req.GetType(), ErrNotImplemented)
	}

	out := &emitter{stream: stream}

	result, err := ensurer.Ensure(stream.Context(), upRequestFromProto(req), out)
	return finishUp(out, result, err)
}

// finishUp ends an Up or Ensure stream: it returns err, or sends result as the
// one terminal event.
func finishUp(out *emitter, result *Result, err error) error {
	if err != nil {
		return withUserMessage(err)
	}
	if result == nil {
		result = &Result{}
	}

	routes := make([]*pb.Route, 0, len(result.Routes))
	for _, r := range result.Routes {
		pr := &pb.Route{Host: r.Host, Upstream: upstreamToProto(r.Upstream), Tls: r.TLS, Mode: routeModeToProto(r.Mode)}
		if r.Intercept != nil {
			ports := make([]int32, len(r.Intercept.Ports))
			for i, p := range r.Intercept.Ports {
				ports[i] = int32(p) //nolint:gosec // a port is always within int32 range
			}
			pr.Intercept = &pb.Intercept{Ports: ports}
		}
		routes = append(routes, pr)
	}

	exposedPorts := make([]*pb.ExposedPort, 0, len(result.ExposedPorts))
	for _, ep := range result.ExposedPorts {
		exposedPorts = append(exposedPorts, &pb.ExposedPort{
			Name: ep.Name, Protocol: protocolToProto(ep.Protocol), Upstream: upstreamToProto(ep.Upstream),
			HostPort:      int32(ep.HostPort), //nolint:gosec // HostPort is a TCP port, always within int32 range
			RelayUdpAddrs: wire.PortsToProto(ep.RelayUDPAddrs),
		})
	}

	details := make([]*pb.Detail, 0, len(result.Details))
	for _, d := range result.Details {
		details = append(details, &pb.Detail{Label: d.Label, Value: valueToProto(d.Value), Copyable: d.Copyable, Href: d.Href})
	}

	faults := make([]*pb.NetworkFault, 0, len(result.Faults))
	for _, f := range result.Faults {
		faults = append(faults, &pb.NetworkFault{
			Id: f.ID, NetnsPath: f.NetnsPath, Interface: f.Interface,
			DelayMs: f.DelayMS, JitterMs: f.JitterMS,
			LossPercent: f.LossPercent, CorruptPercent: f.CorruptPercent,
			DuplicatePercent: f.DuplicatePercent, ReorderPercent: f.ReorderPercent,
			RateKbit: f.RateKbit,
		})
	}

	return out.send(&pb.Event{Event: &pb.Event_Result{Result: &pb.Result{
		Outputs:      &pb.Outputs{Values: outputsToProto(result.Outputs)},
		Routes:       routes,
		ExposedPorts: exposedPorts,
		Details:      details,
		Containers:   containersToProto(result.Containers),
		Faults:       faults,
		Ownership:    ownershipsToProto(result.Ownership),
	}}})
}

// upRequestFromProto lifts a wire UpRequest, which both Prepare and Up take.
func upRequestFromProto(req *pb.UpRequest) *UpRequest {
	return &UpRequest{
		Step:       req.GetStep(),
		Type:       req.GetType(),
		Env:        envFromProto(req.GetEnv()),
		Config:     req.GetConfig(),
		Deps:       depsFromProto(req.GetDeps()),
		Containers: containersFromProto(req.GetContainers()),
		Ownership:  ownershipsFromProto(req.GetOwnership()),
	}
}

func (s *server) Prepare(ctx context.Context, req *pb.UpRequest) (*pb.PrepareResponse, error) {
	step, err := s.step(req.GetType())
	if err != nil {
		return nil, err
	}

	preparer, ok := preparerOf(step)
	if !ok {
		return nil, status.Errorf(codes.Unimplemented, "plugin: %q step type %q does not support prepare", s.provider.Name, req.GetType())
	}

	result, err := preparer.Prepare(ctx, upRequestFromProto(req))
	if err != nil {
		return nil, withUserMessage(err)
	}
	if result == nil {
		result = &PrepareResult{}
	}
	return &pb.PrepareResponse{EgressAllow: result.EgressAllow, OwnershipKeys: result.OwnershipKeys}, nil
}

func (s *server) Down(req *pb.DownRequest, stream grpc.ServerStreamingServer[pb.Event]) error {
	step, err := s.step(req.GetType())
	if err != nil {
		return err
	}

	downer, ok := downerOf(step)
	if !ok {
		// In practice, this should not be called by a well-behaved plugin that indicated it doesn't support Down.
		// However, this case is here for defensive purposes.
		return status.Errorf(codes.Unimplemented, "plugin: %q step type %q does not support down", s.provider.Name, req.GetType())
	}

	err = downer.Down(stream.Context(), &DownRequest{
		Step:      req.GetStep(),
		Type:      req.GetType(),
		Env:       envFromProto(req.GetEnv()),
		Config:    req.GetConfig(),
		Outputs:   outputsFromProto(req.GetOutputs().GetValues()),
		Ownership: ownershipsFromProto(req.GetOwnership()),
	}, &emitter{stream: stream})
	return withUserMessage(err)
}

func (s *server) Export(ctx context.Context, req *pb.ExportRequest) (*pb.ExportResponse, error) {
	step, err := s.step(req.GetType())
	if err != nil {
		return nil, err
	}

	exporter, ok := exporterOf(step)
	if !ok {
		// In practice, this should not be called by a well-behaved plugin that indicated it doesn't support Export.
		// However, this case is here for defensive purposes.
		return nil, status.Errorf(codes.Unimplemented, "plugin: %q step type %q does not support export", s.provider.Name, req.GetType())
	}

	result, err := exporter.Export(ctx, &ExportRequest{
		Step:      req.GetStep(),
		Type:      req.GetType(),
		Env:       envFromProto(req.GetEnv()),
		Config:    req.GetConfig(),
		Ownership: ownershipsFromProto(req.GetOwnership()),
	})
	if err != nil {
		return nil, withUserMessage(err)
	}
	if result == nil {
		result = &ExportResult{}
	}
	return &pb.ExportResponse{
		Out:        &pb.Outputs{Values: outputsToProto(result.Out)},
		Containers: containersToProto(result.Containers),
	}, nil
}

func (s *server) CallTool(ctx context.Context, req *pb.ToolCallRequest) (*pb.ToolCallResponse, error) {
	step, err := s.step(req.GetType())
	if err != nil {
		return nil, err
	}

	toolProvider, ok := toolProviderOf(step)
	if !ok {
		// In practice, this should not be called by a well-behaved plugin that indicated it doesn't support tools.
		// However, this case is here for defensive purposes.
		return nil, status.Errorf(codes.Unimplemented, "plugin: %q step type %q does not support tools", s.provider.Name, req.GetType())
	}

	result, err := toolProvider.CallTool(ctx, &ToolCallRequest{
		Step:      req.GetStep(),
		Type:      req.GetType(),
		Env:       envFromProto(req.GetEnv()),
		Config:    req.GetConfig(),
		Deps:      depsFromProto(req.GetDeps()),
		Tool:      req.GetTool(),
		Arguments: req.GetArguments(),
	})
	if err != nil {
		return nil, withUserMessage(err)
	}
	if result == nil {
		result = &ToolCallResult{}
	}
	content, err := json.Marshal(result.Content)
	if err != nil {
		return nil, fmt.Errorf("plugin: %q tool %q: marshal content: %w", s.provider.Name, req.GetTool(), err)
	}
	return &pb.ToolCallResponse{Content: content, IsError: result.IsError, ErrorMessage: result.ErrorMessage}, nil
}

func envFromProto(e *pb.Environment) Env {
	return Env{
		Project:             e.GetProject(),
		Workspace:           e.GetWorkspace(),
		Network:             e.GetNetwork(),
		Engine:              engineFromProto(e.GetEngine()),
		CAPath:              e.GetCaPath(),
		HTTPProxyAddr:       e.GetHttpProxyAddr(),
		ConsoleAddr:         e.GetConsoleAddr(),
		ProxyEnv:            e.GetProxyEnv(),
		Domain:              e.GetDomain(),
		Relay:               e.GetRelay(),
		RelaySOCKS5Addr:     e.GetRelaySocks5Addr(),
		RelaySOCKS5UDPAddrs: wire.PortsFromProto(e.GetRelaySocks5UdpAddrs()),
		ProjectDir:          e.GetProjectDir(),
		Scope:               scopeFromProto(e.GetScope()),
	}
}

func depsFromProto(deps map[string]*pb.Outputs) map[string]map[string]Value {
	if len(deps) == 0 {
		return nil
	}
	out := make(map[string]map[string]Value, len(deps))
	for name, o := range deps {
		out[name] = outputsFromProto(o.GetValues())
	}
	return out
}

// containerInfoFromProto lifts a wire ContainerInfo into its SDK form.
func containerInfoFromProto(c *pb.ContainerInfo) ContainerInfo {
	return ContainerInfo{
		ID: c.GetId(), Name: c.GetName(), NetnsPath: c.GetNetns().GetPath(),
		ExcludeCIDRs: c.GetNetns().GetExcludeCidrs(),
	}
}

// containersFromProto lifts a wire StepContainers list into its SDK form.
func containersFromProto(containers []*pb.StepContainers) []StepContainers {
	if len(containers) == 0 {
		return nil
	}
	out := make([]StepContainers, 0, len(containers))
	for _, sc := range containers {
		infos := make([]ContainerInfo, 0, len(sc.GetContainers()))
		for _, c := range sc.GetContainers() {
			infos = append(infos, containerInfoFromProto(c))
		}
		out = append(out, StepContainers{Scope: scopeFromProto(sc.GetScope()), Step: sc.GetStep(), Containers: infos})
	}
	return out
}

// containersToProto lowers an SDK ContainerInfo list to its wire form.
func containersToProto(containers []ContainerInfo) []*pb.ContainerInfo {
	out := make([]*pb.ContainerInfo, 0, len(containers))
	for _, c := range containers {
		info := &pb.ContainerInfo{Id: c.ID, Name: c.Name}
		if c.NetnsPath != "" || len(c.ExcludeCIDRs) > 0 {
			info.Netns = &pb.Netns{Path: c.NetnsPath, ExcludeCidrs: c.ExcludeCIDRs}
		}
		out = append(out, info)
	}
	return out
}

// upstreamToProto lowers an SDK Upstream to its wire form.
func upstreamToProto(u Upstream) *pb.Upstream {
	if u.Relay != nil {
		return &pb.Upstream{Kind: &pb.Upstream_Relay{Relay: &pb.RelayTarget{Relay: u.Relay.Relay, Target: u.Relay.Target}}}
	}
	return &pb.Upstream{Kind: &pb.Upstream_Addr{Addr: u.Addr}}
}

func protocolToProto(p Protocol) pb.Protocol {
	if p == ProtocolUDP {
		return pb.Protocol_PROTOCOL_UDP
	}
	return pb.Protocol_PROTOCOL_TCP
}

func engineFromProto(e pb.Engine) Engine {
	if e == pb.Engine_ENGINE_PODMAN {
		return EnginePodman
	}
	return EngineDocker
}

func scopeFromProto(s pb.Scope) Scope {
	switch s {
	case pb.Scope_SCOPE_ENV:
		return ScopeEnv
	case pb.Scope_SCOPE_SETUP:
		return ScopeSetup
	case pb.Scope_SCOPE_UNSPECIFIED:
		return ScopeUnspecified
	default:
		return ScopeUnspecified
	}
}

// ownershipToProto lowers an SDK Ownership to its wire form.
func ownershipToProto(o Ownership) *pb.Ownership {
	return &pb.Ownership{Key: o.Key, Identity: o.Identity, State: ownershipStateToProto(o.State)}
}

func ownershipStateToProto(s OwnershipState) pb.OwnershipState {
	switch s {
	case OwnershipStateCreating:
		return pb.OwnershipState_OWNERSHIP_STATE_CREATING
	case OwnershipStateCreated:
		return pb.OwnershipState_OWNERSHIP_STATE_CREATED
	case OwnershipStateAbsent:
		return pb.OwnershipState_OWNERSHIP_STATE_ABSENT
	case OwnershipStateUnspecified:
		return pb.OwnershipState_OWNERSHIP_STATE_UNSPECIFIED
	default:
		return pb.OwnershipState_OWNERSHIP_STATE_UNSPECIFIED
	}
}

func ownershipStateFromProto(s pb.OwnershipState) OwnershipState {
	switch s {
	case pb.OwnershipState_OWNERSHIP_STATE_CREATING:
		return OwnershipStateCreating
	case pb.OwnershipState_OWNERSHIP_STATE_CREATED:
		return OwnershipStateCreated
	case pb.OwnershipState_OWNERSHIP_STATE_ABSENT:
		return OwnershipStateAbsent
	case pb.OwnershipState_OWNERSHIP_STATE_UNSPECIFIED:
		return OwnershipStateUnspecified
	default:
		return OwnershipStateUnspecified
	}
}

// ownershipsToProto lowers an SDK Ownership list to its wire form.
func ownershipsToProto(entries []Ownership) []*pb.Ownership {
	if len(entries) == 0 {
		return nil
	}
	out := make([]*pb.Ownership, len(entries))
	for i, o := range entries {
		out[i] = ownershipToProto(o)
	}
	return out
}

// ownershipsFromProto lifts a wire Ownership list into its SDK form.
func ownershipsFromProto(entries []*pb.Ownership) []Ownership {
	if len(entries) == 0 {
		return nil
	}
	out := make([]Ownership, len(entries))
	for i, o := range entries {
		out[i] = Ownership{Key: o.GetKey(), Identity: o.GetIdentity(), State: ownershipStateFromProto(o.GetState())}
	}
	return out
}

// valueToProto lowers an SDK Value to its wire form.
func valueToProto(v Value) *pb.Value {
	return &pb.Value{Kind: &pb.Value_StringValue{StringValue: v.Reveal()}, Sensitive: v.IsSensitive()}
}

// valueFromProto lifts a wire Value into an SDK Value.
func valueFromProto(v *pb.Value) Value { //nolint:ireturn // String or Sensitive-wrapped-String, decided by the wire value's own sensitive flag
	var val Value = String(v.GetStringValue())
	if v.GetSensitive() {
		val = Sensitive{val}
	}
	return val
}

// outputsToProto lowers a map of SDK Values to their wire form.
func outputsToProto(m map[string]Value) map[string]*pb.Value {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]*pb.Value, len(m))
	for k, v := range m {
		out[k] = valueToProto(v)
	}
	return out
}

// outputsFromProto lifts a map of wire Values into SDK Values.
func outputsFromProto(m map[string]*pb.Value) map[string]Value {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]Value, len(m))
	for k, v := range m {
		out[k] = valueFromProto(v)
	}
	return out
}

// emitter sends log, progress, and ownership events on the open stream. It is safe for
// concurrent use: gRPC allows one Send at a time, and a Step may log from
// several goroutines, such as a child process's stdout and stderr.
type emitter struct {
	mu     sync.Mutex
	stream grpc.ServerStreamingServer[pb.Event]
}

// send writes one event under the lock, so a step that keeps logging after
// Up returns cannot interleave with the final result.
func (e *emitter) send(ev *pb.Event) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.stream.Send(ev); err != nil {
		return fmt.Errorf("plugin: send an event: %w", err)
	}
	return nil
}

func (e *emitter) Log(stream, text string) {
	_ = e.send(&pb.Event{Event: &pb.Event_Log{Log: &pb.LogLine{
		Stream:   stream,
		Text:     text,
		UnixNano: time.Now().UnixNano(),
	}}})
}

func (e *emitter) Own(entry Ownership) {
	_ = e.send(&pb.Event{Event: &pb.Event_Ownership{Ownership: ownershipToProto(entry)}})
}

func (e *emitter) Progress(label string, current, total int64) {
	_ = e.send(&pb.Event{Event: &pb.Event_Progress{Progress: &pb.Progress{
		Label:   label,
		Current: current,
		Total:   total,
	}}})
}
