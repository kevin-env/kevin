// Package launcher starts plugin binaries.
// Each plugin process stays alive for the life of the supervisor.
package launcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/kevin-env/kevin/internal/logging"
	"github.com/kevin-env/kevin/internal/plugins/wire"
	"github.com/kevin-env/kevin/internal/step"
	"github.com/kevin-env/kevin/internal/uerr"
	"github.com/kevin-env/kevin/protos/pb"
)

var log = logging.New("pluginhost")

// Spec describes how to start a plugin.
type Spec struct {
	// Cmd is the plugin binary. Dir resolves a relative path.
	Cmd string

	// Args are passed to the binary.
	Args []string

	// Env holds extra environment variables, on top of the environment of the
	// supervisor.
	Env map[string]string

	// Dir is the project directory. Dir resolves Cmd, and Dir is the working
	// directory of the plugin process.
	Dir string
}

// Client is a running plugin process. A Client is safe for concurrent use.
type Client struct {
	name   string
	client *goplugin.Client
	api    pb.PluginClient
	closer io.Closer
}

// Launch starts the plugin binary and connects to the process. The process runs until a call to Close.
func Launch(ctx context.Context, name string, spec Spec) (*Client, error) {
	cmdPath := spec.Cmd
	if !filepath.IsAbs(cmdPath) && (filepath.Base(cmdPath) != cmdPath) {
		cmdPath = filepath.Join(spec.Dir, cmdPath)
	}

	// Not using CommandContext deliberately.
	// go-plugin owns the process lifetime. An interrupt cancels ctx.
	// The supervisor still needs the plugin alive to call Down on the steps.
	//nolint:gosec,noctx // launching a configured plugin binary is the whole point
	cmd := exec.Command(cmdPath, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = os.Environ()
	for k, v := range spec.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	logger, closer := hclogToSlog(log.Ctx(ctx).With("plugin", name))
	client := goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig:  wire.Handshake,
		VersionedPlugins: map[int]goplugin.PluginSet{wire.ProtocolVersion: {wire.Name: &wire.GRPCPlugin{}}},
		Cmd:              cmd,
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC},
		AutoMTLS:         true,
		Logger:           logger,
	})

	cleanup := func() {
		client.Kill()
		_ = closer.Close()
	}

	rpc, err := client.Client()
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("launcher: connect to plugin %q: %w", name, err)
	}

	raw, err := rpc.Dispense(wire.Name)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("launcher: dispense plugin %q: %w", name, err)
	}

	api, ok := raw.(pb.PluginClient)
	if !ok {
		cleanup()
		return nil, fmt.Errorf("launcher: plugin %q returned %T: %w", name, raw, ErrNameMismatch)
	}

	return &Client{
		name:   name,
		client: client,
		api:    api,
		closer: closer,
	}, nil
}

// StepInfo is what a plugin reports about one step type it offers.
type StepInfo struct {
	// Name identifies the step type.
	Name string

	// Schema constrains the with block of this step type.
	Schema []byte

	// Export reports whether this step type implements Export.
	Export bool

	// Down reports whether this step type implements Down.
	Down bool

	// Kind reports what this step type is.
	Kind step.Kind

	// Idempotent reports whether this step type is safe to call Up on
	// again - safe to include in a cascading rerun triggered by a
	// different step.
	Idempotent bool

	// Tools are the MCP tools this step type offers. Empty means this
	// step type does not implement CallTool.
	Tools []ToolInfo

	// Prepare reports whether this step type implements Prepare.
	Prepare bool

	// Ensure reports whether this step type implements Ensure, the
	// preservation-aware bring-up that persistent setup requires.
	Ensure bool
}

// ToolInfo is what a plugin reports about one MCP tool a step type offers.
type ToolInfo struct {
	// Name identifies the tool.
	Name string

	// Description explains the tool to an MCP client.
	Description string

	// InputSchema is the tool's parameters, a JSON Schema document.
	InputSchema []byte

	// ReadOnly reports that the tool changes nothing.
	ReadOnly bool
}

// Info is what a plugin reports about itself.
type Info struct {
	// Name identifies the plugin.
	Name string

	// Version appears in diagnostics only.
	Version string

	// Schema constrains the config block of the plugin. It is empty when the
	// plugin takes no configuration.
	Schema []byte

	// Steps are the step types the plugin offers.
	Steps []StepInfo

	// Icon is a small PNG image that represents the plugin, or nil when
	// it gave none.
	Icon []byte
}

// Step returns the step type name, and false when the plugin offers none by
// that name.
func (i Info) Step(name string) (StepInfo, bool) {
	for _, st := range i.Steps {
		if st.Name == name {
			return st, true
		}
	}
	return StepInfo{}, false
}

// Info reports the plugin identity, the configuration schema, and the step
// types the plugin offers.
func (c *Client) Info(ctx context.Context) (Info, error) {
	resp, err := c.api.Info(ctx, &pb.InfoRequest{})
	if err != nil {
		return Info{}, fmt.Errorf("launcher: %q Info: %w", c.name, wrapRPCErr(err))
	}
	steps := make([]StepInfo, 0, len(resp.GetSteps()))
	for _, st := range resp.GetSteps() {
		tools := make([]ToolInfo, 0, len(st.GetTools()))
		for _, t := range st.GetTools() {
			tools = append(tools, ToolInfo{Name: t.GetName(), Description: t.GetDescription(), InputSchema: t.GetInputSchema(), ReadOnly: t.GetReadOnly()})
		}
		steps = append(steps, StepInfo{
			Name:       st.GetName(),
			Schema:     st.GetCueSchema(),
			Export:     st.GetExport(),
			Down:       st.GetDown(),
			Kind:       kindFromProto(st.GetKind()),
			Idempotent: st.GetIdempotent(),
			Tools:      tools,
			Prepare:    st.GetPrepare(),
			Ensure:     st.GetEnsure(),
		})
	}
	info := Info{
		Name:    resp.GetName(),
		Version: resp.GetVersion(),
		Schema:  resp.GetConfigSchema(),
		Steps:   steps,
		Icon:    resp.GetIcon(),
	}
	if info.Name != c.name {
		return info, fmt.Errorf("launcher: configured as %q but identifies as %q: %w", c.name, info.Name, ErrNameMismatch)
	}
	return info, nil
}

// Configure sends the config block of the plugin. Configure must run once,
// before any step of this plugin runs.
func (c *Client) Configure(ctx context.Context, config []byte, env step.Env) error {
	if _, err := c.api.Configure(ctx, &pb.ConfigureRequest{Config: config, Env: envToProto(env)}); err != nil {
		return fmt.Errorf("launcher: %q Configure: %w", c.name, wrapRPCErr(err))
	}
	return nil
}

// Prepare asks a step what it needs before req's Up runs.
func (c *Client) Prepare(ctx context.Context, req step.UpRequest) (step.PrepareResult, error) {
	resp, err := c.api.Prepare(ctx, upRequestToProto(req))
	if err != nil {
		return step.PrepareResult{}, fmt.Errorf("launcher: %q Prepare %q: %w", c.name, req.Step, wrapRPCErr(err))
	}
	return step.PrepareResult{EgressAllow: resp.GetEgressAllow(), OwnershipKeys: resp.GetOwnershipKeys()}, nil
}

// Up creates a step. Up reports every log line, progress report, and
// ownership entry to ev before it returns. A failure is a [*MutationError].
func (c *Client) Up(ctx context.Context, req step.UpRequest, ev step.Events) (step.Result, error) {
	return c.bringUp(ctx, "Up", c.api.Up, req, ev)
}

// Ensure brings a step up while preserving what already exists. Ensure
// reports every log line, progress report, and ownership entry to ev before it
// returns. A failure is a [*MutationError].
func (c *Client) Ensure(ctx context.Context, req step.UpRequest, ev step.Events) (step.Result, error) {
	return c.bringUp(ctx, "Ensure", c.api.Ensure, req, ev)
}

// bringUp runs a call that streams events and ends with exactly one result.
// Success needs the result followed by a clean end of stream. A missing or
// duplicate result, or an error after the result, leaves the remote outcome
// unknown.
func (c *Client) bringUp(ctx context.Context, op string, call func(context.Context, *pb.UpRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[pb.Event], error), req step.UpRequest, ev step.Events) (step.Result, error) {
	fail := func(err error) (step.Result, error) {
		return step.Result{}, &MutationError{Plugin: c.name, Op: op, Target: fmt.Sprintf("%q", req.Step), Err: err}
	}
	stream, err := call(ctx, upRequestToProto(req))
	if err != nil {
		return fail(wrapRPCErr(err))
	}

	var result *pb.Result
	for {
		e, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			return fail(wrapRPCErr(recvErr))
		}
		if r := e.GetResult(); r != nil {
			if result != nil {
				return fail(ErrDuplicateResult)
			}
			result = r
			continue
		}
		dispatchEvent(ev, e)
	}

	if result == nil {
		return fail(ErrNoResult)
	}
	return resultFromProto(result), nil
}

// Export asks a step how to reach what it created.
func (c *Client) Export(ctx context.Context, req step.ExportRequest) (step.ExportResult, error) {
	resp, err := c.api.Export(ctx, exportRequestToProto(req))
	if err != nil {
		return step.ExportResult{}, fmt.Errorf("launcher: %q Export %q: %w", c.name, req.Step, wrapRPCErr(err))
	}
	return exportResultFromProto(resp), nil
}

// CallTool runs one of a step type's declared tools against a step
// instance.
func (c *Client) CallTool(ctx context.Context, req step.ToolCall) (step.ToolResult, error) {
	resp, err := c.api.CallTool(ctx, toolCallToProto(req))
	if err != nil {
		return step.ToolResult{}, &MutationError{
			Plugin: c.name, Op: "CallTool", Target: fmt.Sprintf("%q on %q", req.Tool, req.Step),
			Err: wrapRPCErr(err),
		}
	}
	return toolResultFromProto(resp), nil
}

// Down removes a step. Down reports every log line, progress report, and
// ownership entry to ev before it returns. A failure is a [*MutationError].
func (c *Client) Down(ctx context.Context, req step.DownRequest, ev step.Events) error {
	fail := func(err error) error {
		return &MutationError{Plugin: c.name, Op: "Down", Target: fmt.Sprintf("%q", req.Step), Err: wrapRPCErr(err)}
	}
	stream, err := c.api.Down(ctx, downRequestToProto(req))
	if err != nil {
		return fail(err)
	}
	for {
		e, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			return nil
		}
		if recvErr != nil {
			return fail(recvErr)
		}
		dispatchEvent(ev, e)
	}
}

// Close stops the plugin process.
func (c *Client) Close() {
	c.client.Kill()
	_ = c.closer.Close()
}

// wrapRPCErr converts an RPC error into a launcher error.
func wrapRPCErr(err error) error {
	if status.Code(err) == codes.Unavailable {
		return fmt.Errorf("%w: %w", ErrCrashed, err)
	}
	if msg := userMessage(err); msg != nil {
		return uerr.WrapText(err, msg.GetKey(), msg.GetArgs()...)
	}
	return err
}

// userMessage returns the [pb.UserMessage] detail on err's gRPC status, or
// nil if err carries none - either because it isn't a status error, or
// because the plugin never wrapped it with a human-facing message.
func userMessage(err error) *pb.UserMessage {
	st, ok := status.FromError(err)
	if !ok {
		return nil
	}
	for _, d := range st.Details() {
		if msg, ok := d.(*pb.UserMessage); ok {
			return msg
		}
	}
	return nil
}
