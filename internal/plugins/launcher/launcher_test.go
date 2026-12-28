package launcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/kevin-env/kevin/internal/output"
	"github.com/kevin-env/kevin/internal/step"
	"github.com/kevin-env/kevin/internal/uerr"
	"github.com/kevin-env/kevin/protos/pb"
)

var echoPlugin = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "kevin-plugin-*")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "kevin-plugin-echo")
	cmd := exec.CommandContext(context.Background(), "go", "build", "-o", bin,
		"github.com/kevin-env/kevin/cmd/kevin-plugin-echo")
	if out, buildErr := cmd.CombinedOutput(); buildErr != nil {
		return "", fmt.Errorf("build echo plugin: %w: %s", buildErr, out)
	}
	return bin, nil
})

// buildEchoPlugin returns the echo plugin binary, built once per test run.
// It reports Name: "echo".
func buildEchoPlugin(t *testing.T) string {
	t.Helper()
	bin, err := echoPlugin()
	require.NoError(t, err)
	return bin
}

func TestLaunch(t *testing.T) {
	tests := []struct {
		name       string
		pluginName string
		spec       Spec
		wantErr    string
	}{
		{
			name:       "a missing binary",
			pluginName: "ghost",
			spec:       Spec{Cmd: filepath.Join(t.TempDir(), "no-such-plugin"), Dir: t.TempDir()},
			wantErr:    "ghost",
		},
		{
			// A program that exits at once cannot complete the handshake.
			name:       "a binary that does not speak the protocol",
			pluginName: "true",
			spec:       Spec{Cmd: "/usr/bin/true", Dir: t.TempDir()},
			wantErr:    "true",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Launch(t.Context(), tt.pluginName, tt.spec)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}

	t.Run("resolves a relative binary against Dir", func(t *testing.T) {
		// A bare filename (no separator) is left for exec.Command to find on
		// PATH instead, so the relative path needs a directory component to
		// exercise the join against Dir.
		dir := t.TempDir()
		bin := filepath.Join(dir, "sub", "kevin-plugin-echo")
		require.NoError(t, os.MkdirAll(filepath.Dir(bin), 0o750))
		data, err := os.ReadFile(buildEchoPlugin(t))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(bin, data, 0o700))

		client, err := Launch(t.Context(), "echo", Spec{Cmd: filepath.Join("sub", "kevin-plugin-echo"), Dir: dir})
		require.NoError(t, err)
		t.Cleanup(client.Close)

		_, err = client.Info(t.Context())
		require.NoError(t, err)
	})
}

func TestLaunchRefusesAnOldProtocol(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "old-protocol-plugin")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "./testdata/oldprotocol")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)

	_, err = Launch(t.Context(), "old", Spec{Cmd: bin, Dir: t.TempDir()})

	require.ErrorContains(t, err, `connect to plugin "old"`)
	require.ErrorContains(t, err, "incompatible API version")
	require.ErrorContains(t, err, "Plugin version: 2")
}

func TestInfo(t *testing.T) {
	bin := buildEchoPlugin(t)

	t.Run("checks the name", func(t *testing.T) {
		tests := []struct {
			name       string
			pluginName string
			wantErr    error
		}{
			{name: "the name matches", pluginName: "echo"},
			{name: "a mismatched name fails", pluginName: "acme", wantErr: ErrNameMismatch},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				client, launchErr := Launch(t.Context(), tt.pluginName, Spec{Cmd: bin, Dir: t.TempDir()})
				require.NoError(t, launchErr)
				t.Cleanup(client.Close)

				info, infoErr := client.Info(t.Context())
				if tt.wantErr != nil {
					require.ErrorIs(t, infoErr, tt.wantErr)
					assert.Contains(t, infoErr.Error(), tt.pluginName,
						"the error must carry the configured name so the failure is traceable")
					return
				}
				require.NoError(t, infoErr)
				assert.Equal(t, "echo", info.Name)

				names := make([]string, len(info.Steps))
				for i, st := range info.Steps {
					names[i] = st.Name
				}
				assert.Contains(t, names, "echo", "the provider must report the step types it offers")
				assert.Contains(t, names, "fail", "the provider must report every step type it offers")
			})
		}
	})

	t.Run("reports the provider icon", func(t *testing.T) {
		client, err := Launch(t.Context(), "echo", Spec{Cmd: bin, Dir: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(client.Close)

		info, err := client.Info(t.Context())
		require.NoError(t, err)
		assert.NotEmpty(t, info.Icon, "the echo plugin ships a demo icon; Info must decode it")
	})

	t.Run("reports the echo step type's tools", func(t *testing.T) {
		client, err := Launch(t.Context(), "echo", Spec{Cmd: bin, Dir: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(client.Close)

		info, err := client.Info(t.Context())
		require.NoError(t, err)

		var echoStep StepInfo
		for _, st := range info.Steps {
			if st.Name == "echo" {
				echoStep = st
			}
		}
		require.Len(t, echoStep.Tools, 1)
		assert.Equal(t, "echo", echoStep.Tools[0].Name)
		assert.NotEmpty(t, echoStep.Tools[0].InputSchema)
	})
}

func TestConfigure(t *testing.T) {
	bin := buildEchoPlugin(t)

	tests := []struct {
		name   string
		config []byte
	}{
		{name: "delivers the config block", config: []byte(`{"greeting":"hi"}`)},
		{name: "accepts an empty config block", config: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, launchErr := Launch(t.Context(), "echo", Spec{Cmd: bin, Dir: t.TempDir()})
			require.NoError(t, launchErr)
			t.Cleanup(client.Close)

			require.NoError(t, client.Configure(t.Context(), tt.config, step.Env{}))
		})
	}

	t.Run("reports an error once the connection is gone", func(t *testing.T) {
		client, err := Launch(t.Context(), "echo", Spec{Cmd: bin, Dir: t.TempDir()})
		require.NoError(t, err)
		client.Close()

		err = client.Configure(t.Context(), nil, step.Env{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Configure")
	})
}

// recordEvents is a step.Events that keeps what it is given.
type recordEvents struct {
	logs      []string
	progress  []string
	ownership []step.Ownership
}

func (e *recordEvents) Ownership(entry step.Ownership) { e.ownership = append(e.ownership, entry) }

func (e *recordEvents) Log(_, text string, _ time.Time) { e.logs = append(e.logs, text) }

func (e *recordEvents) Progress(label string, _, _ int64) { e.progress = append(e.progress, label) }

func TestUp(t *testing.T) {
	bin := buildEchoPlugin(t)
	client, err := Launch(t.Context(), "echo", Spec{Cmd: bin, Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(client.Close)

	t.Run("returns the published result and streams events", func(t *testing.T) {
		var events recordEvents
		result, err := client.Up(t.Context(), step.UpRequest{
			Step:   "api",
			Type:   "echo",
			Config: []byte(`{"message":"hello"}`),
		}, &events)
		require.NoError(t, err)

		assert.Equal(t, "api", result.Outputs["step"].String)
		assert.Equal(t, []string{"hello"}, events.logs, "the message log line must reach the events")
	})

	t.Run("reports the step's error", func(t *testing.T) {
		_, err := client.Up(t.Context(), step.UpRequest{Step: "boom", Type: "fail"}, &recordEvents{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "boom")
	})

	t.Run("carries the step's human-facing message across the plugin process boundary", func(t *testing.T) {
		_, err := client.Up(t.Context(), step.UpRequest{Step: "boom", Type: "fail"}, &recordEvents{})
		require.Error(t, err)
		assert.Equal(t, "the fail step always fails, on purpose", uerr.Display(err))
	})
}

func TestPrepare(t *testing.T) {
	t.Run("prepares across the plugin process", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "prepare-plugin")
		cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "./testdata/prepare")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)

		client, err := Launch(t.Context(), "prepare-fixture", Spec{Cmd: bin, Dir: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(client.Close)

		info, err := client.Info(t.Context())
		require.NoError(t, err)
		prepared, ok := info.Step("prepared")
		require.True(t, ok)
		assert.True(t, prepared.Prepare)

		result, err := client.Prepare(t.Context(), step.UpRequest{
			Step: "cluster", Type: "prepared",
			Env:        step.Env{Project: "project"},
			Config:     []byte(`{"host":"registry.example"}`),
			Deps:       map[string]output.Map{"registry": {"host": {String: "dependency.example"}}},
			Containers: []step.StepContainers{{Step: "registry", Containers: []step.Container{{ID: "container-id"}}}},
		})
		require.NoError(t, err)
		assert.Equal(t, step.PrepareResult{
			EgressAllow:   []string{"registry.example", "dependency.example"},
			OwnershipKeys: []string{"fixture:cluster"},
		}, result)

		held := step.Ownership{Key: "fixture:cluster", Identity: []string{"node-1", "node-2"}, State: step.OwnershipStateCreated}
		creating := step.Ownership{Key: "fixture:cluster", State: step.OwnershipStateCreating}

		var events recordEvents
		up, err := client.Up(t.Context(), step.UpRequest{Step: "cluster", Type: "prepared", Ownership: []step.Ownership{held}}, &events)
		require.NoError(t, err)
		assert.Equal(t, []step.Ownership{creating, held}, events.ownership)
		assert.Equal(t, []step.Ownership{held}, up.Ownership)

		events = recordEvents{}
		require.NoError(t, client.Down(t.Context(), step.DownRequest{Step: "cluster", Type: "prepared", Ownership: []step.Ownership{creating, held}}, &events))
		assert.Equal(t, []step.Ownership{creating, held}, events.ownership)
	})

	t.Run("returns the egress hosts and sends the Up request", func(t *testing.T) {
		api := &prepareAPI{resp: &pb.PrepareResponse{EgressAllow: []string{"registry-1.docker.io"}}}
		client := &Client{name: "echo", api: api}

		got, err := client.Prepare(t.Context(), step.UpRequest{Step: "cluster", Type: "echo", Config: []byte(`{"a":1}`)})

		require.NoError(t, err)
		assert.Equal(t, step.PrepareResult{EgressAllow: []string{"registry-1.docker.io"}}, got)
		require.NotNil(t, api.req)
		assert.Equal(t, "cluster", api.req.GetStep())
		assert.Equal(t, "echo", api.req.GetType())
		assert.JSONEq(t, `{"a":1}`, string(api.req.GetConfig()))
	})

	t.Run("a step type with no Preparer fails at the plugin, not launcher", func(t *testing.T) {
		bin := buildEchoPlugin(t)
		client, err := Launch(t.Context(), "echo", Spec{Cmd: bin, Dir: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(client.Close)

		_, err = client.Prepare(t.Context(), step.UpRequest{Step: "api", Type: "echo"})

		require.Error(t, err)
		assert.Equal(t, codes.Unimplemented, status.Code(err))
	})
}

// prepareAPI is a plugin client that answers Prepare with resp and records
// the request.
type prepareAPI struct {
	pb.PluginClient

	req  *pb.UpRequest
	resp *pb.PrepareResponse
}

func (a *prepareAPI) Prepare(_ context.Context, req *pb.UpRequest, _ ...grpc.CallOption) (*pb.PrepareResponse, error) {
	a.req = req
	return a.resp, nil
}

func TestExport(t *testing.T) {
	bin := buildEchoPlugin(t)
	client, err := Launch(t.Context(), "echo", Spec{Cmd: bin, Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(client.Close)

	t.Run("reports Out", func(t *testing.T) {
		resp, exportErr := client.Export(t.Context(), step.ExportRequest{
			Step: "api", Type: "echo",
			Config: []byte(`{"export":{"greeting":"hi","password":"hunter2"},"export_sensitive":["password"]}`),
		})
		require.NoError(t, exportErr)
		values := resp.Out
		require.Contains(t, values, "greeting")
		assert.Equal(t, "hi", values["greeting"].String)
		assert.False(t, values["greeting"].Sensitive)
		require.Contains(t, values, "password")
		assert.Equal(t, "hunter2", values["password"].String)
		assert.True(t, values["password"].Sensitive, "export_sensitive must mark the value Sensitive")
	})

	t.Run("a step type with no Exporter fails at the plugin, not launcher", func(t *testing.T) {
		// The probe step type does not implement Exporter, so the plugin
		// itself - not launcher - reports the failure.
		_, exportErr := client.Export(t.Context(), step.ExportRequest{Step: "api", Type: "probe"})
		require.Error(t, exportErr)
		assert.Equal(t, codes.Unimplemented, status.Code(exportErr))
	})
}

func TestCallTool(t *testing.T) {
	bin := buildEchoPlugin(t)
	client, err := Launch(t.Context(), "echo", Spec{Cmd: bin, Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(client.Close)

	t.Run("runs the tool and returns its content", func(t *testing.T) {
		resp, callErr := client.CallTool(t.Context(), step.ToolCall{
			Step: "api", Type: "echo", Tool: "echo",
			Config:    []byte(`{"message":"hi"}`),
			Arguments: []byte(`{"n":1}`),
		})
		require.NoError(t, callErr)
		assert.False(t, resp.IsError)
		assert.JSONEq(t, `{"message":"hi","arguments":{"n":1},"deps":null}`, string(resp.Content))
	})

	t.Run("a tool-reported failure sets IsError, not an RPC error", func(t *testing.T) {
		resp, callErr := client.CallTool(t.Context(), step.ToolCall{
			Step: "api", Type: "echo", Tool: "echo", Arguments: []byte(`{"fail":true}`),
		})
		require.NoError(t, callErr)
		assert.True(t, resp.IsError)
		assert.Equal(t, "requested failure", resp.ErrorMessage)
	})

	t.Run("an unknown tool name fails at the plugin, not launcher", func(t *testing.T) {
		_, callErr := client.CallTool(t.Context(), step.ToolCall{Step: "api", Type: "echo", Tool: "no-such-tool"})
		require.Error(t, callErr)
		assert.Contains(t, callErr.Error(), "no-such-tool")
	})

	t.Run("a step type with no ToolProvider fails at the plugin, not launcher", func(t *testing.T) {
		// probe implements neither Tools nor CallTool, so the plugin
		// itself - not launcher - reports the failure.
		_, callErr := client.CallTool(t.Context(), step.ToolCall{Step: "api", Type: "probe", Tool: "echo"})
		require.Error(t, callErr)
		assert.Equal(t, codes.Unimplemented, status.Code(callErr))
	})
}

func TestDown(t *testing.T) {
	bin := buildEchoPlugin(t)
	client, err := Launch(t.Context(), "echo", Spec{Cmd: bin, Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(client.Close)

	t.Run("streams the removal log", func(t *testing.T) {
		var events recordEvents
		err := client.Down(t.Context(), step.DownRequest{Step: "api", Type: "echo"}, &events)
		require.NoError(t, err)

		require.Len(t, events.logs, 1)
		assert.Contains(t, events.logs[0], "removing api")
	})

	t.Run("reports a step type that does not implement Down", func(t *testing.T) {
		// failStep has no Down method.
		err := client.Down(t.Context(), step.DownRequest{Step: "boom", Type: "fail"}, &recordEvents{})
		require.Error(t, err)
		assert.Equal(t, codes.Unimplemented, status.Code(err))
	})
}

func TestACrashedPluginReportsErrCrashed(t *testing.T) {
	bin := buildEchoPlugin(t)

	client, err := Launch(t.Context(), "echo", Spec{Cmd: bin, Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(client.Close)

	// Confirm the plugin actually answers before taking it down.
	_, err = client.Info(t.Context())
	require.NoError(t, err, "success before crash")

	reattach := client.client.ReattachConfig()
	require.NotNil(t, reattach, "no PID to kill: ReattachConfig reported none")
	require.NotZero(t, reattach.Pid, "no PID to kill: ReattachConfig reported none")

	proc, err := os.FindProcess(reattach.Pid)
	require.NoError(t, err, "find the plugin process")
	require.NoError(t, proc.Kill(), "kill the plugin process")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		_, err = client.Info(ctx)
		if err != nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("the plugin never reported an error after its process was killed")
		case <-time.After(50 * time.Millisecond):
			// poll
		}
	}
	assert.ErrorIs(t, err, ErrCrashed)
}

func TestWrapRPCErr(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantCrashed bool
	}{
		{
			name:        "marks Unavailable as crashed",
			err:         status.Error(codes.Unavailable, "transport is closing"),
			wantCrashed: true,
		},
		{name: "leaves a plain error alone", err: errors.New("plain error")},
		{name: "leaves another grpc code alone", err: status.Error(codes.InvalidArgument, "bad request")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.wantCrashed {
				assert.ErrorIs(t, wrapRPCErr(tt.err), ErrCrashed)
				return
			}
			assert.NotErrorIs(t, wrapRPCErr(tt.err), ErrCrashed)
		})
	}

	t.Run("reconstructs a human-facing message carried as a status detail", func(t *testing.T) {
		st, err := status.New(codes.Unknown, "boom").
			WithDetails(&pb.UserMessage{Key: "no %s in stock", Args: []string{"widgets"}})
		require.NoError(t, err)

		got := wrapRPCErr(st.Err())
		assert.Equal(t, "no widgets in stock", uerr.Display(got))

		var ue *uerr.Error
		require.ErrorAs(t, got, &ue)
		assert.Equal(t, "no %s in stock", ue.Format())
		assert.Equal(t, []string{"widgets"}, ue.Args())
	})
}

func TestErrorsAreSentinels(t *testing.T) {
	assert.Contains(t, ErrNoResult.Error(), "launcher")
	assert.Contains(t, ErrNameMismatch.Error(), "launcher")
}

func TestInfoStep(t *testing.T) {
	info := Info{Steps: []StepInfo{{Name: "a", Down: true}, {Name: "b"}}}

	t.Run("finds a step type by name", func(t *testing.T) {
		st, ok := info.Step("a")

		require.True(t, ok)
		assert.True(t, st.Down)
	})

	t.Run("reports a missing step type", func(t *testing.T) {
		st, ok := info.Step("c")

		assert.False(t, ok)
		assert.Equal(t, StepInfo{}, st)
	})
}

// streamAPI is a plugin client whose Up and Ensure streams replay events and
// then end with err. openErr fails the call before a stream exists.
type streamAPI struct {
	pb.PluginClient

	events  []*pb.Event
	err     error
	openErr error
	called  string
}

func (a *streamAPI) open(op string) (grpc.ServerStreamingClient[pb.Event], error) {
	a.called = op
	if a.openErr != nil {
		return nil, a.openErr
	}
	return &replayStream{events: a.events, err: a.err}, nil
}

func (a *streamAPI) Up(context.Context, *pb.UpRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[pb.Event], error) {
	return a.open("Up")
}

func (a *streamAPI) Ensure(context.Context, *pb.UpRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[pb.Event], error) {
	return a.open("Ensure")
}

type replayStream struct {
	grpc.ClientStream

	events []*pb.Event
	err    error
}

func (s *replayStream) Recv() (*pb.Event, error) {
	if len(s.events) == 0 {
		if s.err != nil {
			return nil, s.err
		}
		return nil, io.EOF
	}
	e := s.events[0]
	s.events = s.events[1:]
	return e, nil
}

func resultEvent(key string) *pb.Event {
	return &pb.Event{Event: &pb.Event_Result{Result: &pb.Result{Outputs: &pb.Outputs{Values: map[string]*pb.Value{
		key: {Kind: &pb.Value_StringValue{StringValue: key}},
	}}}}}
}

func (a *streamAPI) Down(context.Context, *pb.DownRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[pb.Event], error) {
	return a.open("Down")
}

func ownershipEvent(key string, state pb.OwnershipState) *pb.Event {
	return &pb.Event{Event: &pb.Event_Ownership{Ownership: &pb.Ownership{Key: key, State: state}}}
}

func TestOwnershipEvents(t *testing.T) {
	events := []*pb.Event{
		ownershipEvent("a", pb.OwnershipState_OWNERSHIP_STATE_CREATING),
		ownershipEvent("a", pb.OwnershipState_OWNERSHIP_STATE_CREATED),
		ownershipEvent("a", pb.OwnershipState_OWNERSHIP_STATE_ABSENT),
	}
	want := []step.Ownership{
		{Key: "a", State: step.OwnershipStateCreating},
		{Key: "a", State: step.OwnershipStateCreated},
		{Key: "a", State: step.OwnershipStateAbsent},
	}

	for _, op := range []string{"Up", "Ensure"} {
		t.Run(op+" dispatches entries before the result", func(t *testing.T) {
			c := &Client{name: "demo", api: &streamAPI{events: append(slices.Clone(events), resultEvent("a"))}}
			call := c.Up
			if op == "Ensure" {
				call = c.Ensure
			}
			var got recordEvents

			_, err := call(t.Context(), step.UpRequest{Step: "db"}, &got)

			require.NoError(t, err)
			assert.Equal(t, want, got.ownership)
		})
	}

	t.Run("a failed Up has already dispatched its entries", func(t *testing.T) {
		c := &Client{name: "demo", api: &streamAPI{events: slices.Clone(events), err: status.Error(codes.Unavailable, "gone")}}
		var got recordEvents

		_, err := c.Up(t.Context(), step.UpRequest{Step: "db"}, &got)

		var mutErr *MutationError
		require.ErrorAs(t, err, &mutErr)
		assert.Equal(t, want, got.ownership)
	})

	t.Run("Down dispatches entries", func(t *testing.T) {
		c := &Client{name: "demo", api: &streamAPI{events: slices.Clone(events)}}
		var got recordEvents

		require.NoError(t, c.Down(t.Context(), step.DownRequest{Step: "db"}, &got))

		assert.Equal(t, want, got.ownership)
	})
}

func TestEnsureAndUpOutcomes(t *testing.T) {
	tests := []struct {
		name  string
		api   streamAPI
		cause error
	}{
		{name: "one result and a clean end succeeds"},
		{name: "a missing result is unknown", api: streamAPI{events: []*pb.Event{}}, cause: ErrNoResult},
		{name: "a second result is unknown", api: streamAPI{events: []*pb.Event{resultEvent("a"), resultEvent("b")}}, cause: ErrDuplicateResult},
		{
			name: "a transport error after the result is unknown",
			api:  streamAPI{events: []*pb.Event{resultEvent("a")}, err: status.Error(codes.Unknown, "late")},
		},
		{name: "a handler error has no completion proof", api: streamAPI{err: status.Error(codes.Unknown, "boom")}},
		{name: "a lost transport is unknown", api: streamAPI{err: status.Error(codes.Unavailable, "gone")}, cause: ErrCrashed},
		{name: "a canceled call is unknown", api: streamAPI{err: status.Error(codes.Canceled, "canceled")}},
		{name: "an unimplemented status is unknown", api: streamAPI{openErr: status.Error(codes.Unimplemented, "no")}},
		{name: "a failed open of another kind is unknown", api: streamAPI{openErr: errors.New("dial")}},
	}
	for _, op := range []string{"Up", "Ensure"} {
		for _, tt := range tests {
			t.Run(op+" "+tt.name, func(t *testing.T) {
				api := tt.api
				if tt.name == "one result and a clean end succeeds" {
					api.events = []*pb.Event{resultEvent("a")}
				}
				c := &Client{name: "demo", api: &api}
				call := c.Up
				if op == "Ensure" {
					call = c.Ensure
				}

				res, err := call(t.Context(), step.UpRequest{Step: "db"}, &recordEvents{})

				assert.Equal(t, op, api.called)
				if tt.name == "one result and a clean end succeeds" {
					require.NoError(t, err)
					assert.Contains(t, res.Outputs, "a")
					return
				}
				var mutErr *MutationError
				require.ErrorAs(t, err, &mutErr)
				assert.Equal(t, op, mutErr.Op)
				if tt.cause != nil {
					require.ErrorIs(t, err, tt.cause)
				}
			})
		}
	}
}
