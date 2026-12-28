package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/kevin-env/kevin/plugin"
)

// version holds the version string. The build sets this value.
var version = "v0.0.1"

//go:embed schema.cue
var schema []byte

type echo struct{}

// echo must keep satisfying plugin.Step.
var _ plugin.Step = echo{}

func (echo) Schema() []byte { return schema }

func (echo) Kind() plugin.StepKind { return plugin.StepKindResource }

func (echo) Up(ctx context.Context, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	cfg, err := decode(req.Config)
	if err != nil {
		return nil, err
	}

	if cfg.Message != "" {
		out.Log("stdout", cfg.Message)
	}
	if g := currentGreeting(); g != "" {
		out.Log("stdout", "provider greeting: "+g)
	}
	for _, dep := range slices.Sorted(maps.Keys(req.Deps)) {
		out.Log("stdout", fmt.Sprintf("saw %s: %v", dep, req.Deps[dep]))
	}

	if cfg.Delay != "" {
		d, parseErr := time.ParseDuration(cfg.Delay)
		if parseErr != nil {
			return nil, fmt.Errorf("echo: delay %q: %w", cfg.Delay, parseErr)
		}
		out.Progress("waiting", 0, 0)
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return nil, ctx.Err() //nolint:wrapcheck // context.Canceled/DeadlineExceeded is the idiomatic bare sentinel
		}
	}

	if cfg.Fail {
		return nil, ErrRequested
	}

	outputs := cfg.Outputs
	if outputs == nil {
		outputs = map[string]string{}
	}
	outputs["step"] = req.Step

	details := make([]plugin.Detail, 0, len(cfg.Details))
	for _, d := range cfg.Details {
		details = append(details, plugin.Detail{Label: d.Label, Value: plugin.String(d.Value), Copyable: d.Copyable, Href: d.Href})
	}

	// A step reports the same values from Up and Export, as a real
	// plugin does, so a consumer reads one value from either. An outputs
	// entry wins a key that export also sets, so a test can tell what Up
	// returned from what Export returns.
	values := exported(cfg)
	maps.Copy(values, plugin.StringMap(outputs))
	return &plugin.Result{Outputs: values, Details: details}, nil
}

func (e echo) Ensure(ctx context.Context, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	return e.Up(ctx, req, out)
}

// Down logs "removing <step>", then cfg.Message if the with block sets one.
func (echo) Down(_ context.Context, req *plugin.DownRequest, out plugin.Emitter) error {
	out.Log("stdout", "removing "+req.Step)
	cfg, err := decode(req.Config)
	if err != nil {
		return err
	}
	if cfg.Message != "" {
		out.Log("stdout", cfg.Message)
	}
	return nil
}

// echo must keep satisfying plugin.Exporter.
var _ plugin.Exporter = echo{}

// Export reports cfg.Export as Out, for a cross-scope needs reference or a
// `commands:` entry's run, with any key named in cfg.ExportSensitive
// wrapped plugin.Sensitive. It fails when cfg.Fail is set.
func (echo) Export(_ context.Context, req *plugin.ExportRequest) (*plugin.ExportResult, error) {
	cfg, err := decode(req.Config)
	if err != nil {
		return nil, err
	}
	// A step whose Up always fails never created anything to export, like a
	// cluster that never bootstrapped.
	if cfg.Fail {
		return nil, plugin.Wrap(ErrRequested, "a step that fails has nothing to export")
	}
	out := exported(cfg)
	// exportCalls lets a test prove a caller memoizes Export instead of
	// calling it once per consumer.
	out["export_calls"] = plugin.String(strconv.Itoa(int(exportCalls.Add(1))))
	return &plugin.ExportResult{Out: out}, nil
}

// exported returns cfg.Export as values, with any key named in
// cfg.ExportSensitive wrapped plugin.Sensitive.
func exported(cfg config) map[string]plugin.Value {
	out := plugin.StringMap(cfg.Export)
	if out == nil {
		out = make(map[string]plugin.Value, 1)
	}
	for _, k := range cfg.ExportSensitive {
		if v, ok := out[k]; ok {
			out[k] = plugin.Sensitive{Value: v}
		}
	}
	return out
}

// exportCalls counts every Export call this process has served.
var exportCalls atomic.Int64

// echo must keep satisfying plugin.ToolProvider.
var _ plugin.ToolProvider = echo{}

// toolName is the one MCP tool echo's Tools/CallTool implement.
const toolName = "echo"

// Tools returns one demo tool, toolName.
func (echo) Tools() []plugin.ToolDef {
	return []plugin.ToolDef{{
		Name:        toolName,
		Description: "echoes its arguments back alongside this step's message and resolved deps",
		InputSchema: []byte(`{"type":"object"}`),
	}}
}

// CallTool reports req.Config's message, req.Deps, and the decoded
// req.Arguments. It returns an error result when the arguments set
// "fail" true, and a real Go error when req.Tool is not toolName.
func (echo) CallTool(_ context.Context, req *plugin.ToolCallRequest) (*plugin.ToolCallResult, error) {
	if req.Tool != toolName {
		return nil, fmt.Errorf("echo: unknown tool %q", req.Tool)
	}
	cfg, err := decode(req.Config)
	if err != nil {
		return nil, err
	}
	var args map[string]any
	if len(req.Arguments) > 0 {
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return nil, fmt.Errorf("echo: decode arguments: %w", err)
		}
	}
	if fail, _ := args["fail"].(bool); fail {
		return &plugin.ToolCallResult{IsError: true, ErrorMessage: "requested failure"}, nil
	}
	return &plugin.ToolCallResult{Content: map[string]any{
		"message":   cfg.Message,
		"arguments": args,
		"deps":      req.Deps,
	}}, nil
}
