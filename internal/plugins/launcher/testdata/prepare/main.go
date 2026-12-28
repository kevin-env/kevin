package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/kevin-env/kevin/plugin"
)

func main() {
	plugin.Serve(plugin.Plugin{
		Name:  "prepare-fixture",
		Steps: map[string]plugin.Step{"prepared": prepared{}},
	})
}

type prepared struct{}

func (prepared) Schema() []byte        { return nil }
func (prepared) Kind() plugin.StepKind { return plugin.StepKindResource }

// Up reports an ownership entry the way a step does around its tool call. The
// identity comes from the request, which shows the request carried the entry.
func (prepared) Up(_ context.Context, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	if len(req.Ownership) != 1 {
		return nil, fmt.Errorf("unexpected ownership: %+v", req.Ownership)
	}
	entry := plugin.Ownership{Key: req.Ownership[0].Key, State: plugin.OwnershipStateCreating}
	out.Own(entry)
	entry.Identity, entry.State = req.Ownership[0].Identity, plugin.OwnershipStateCreated
	out.Own(entry)
	return &plugin.Result{Ownership: []plugin.Ownership{entry}}, nil
}

func (prepared) Down(_ context.Context, req *plugin.DownRequest, out plugin.Emitter) error {
	for _, entry := range req.Ownership {
		out.Own(entry)
	}
	return nil
}

func (prepared) Prepare(_ context.Context, req *plugin.UpRequest) (*plugin.PrepareResult, error) {
	var cfg struct {
		Host string `json:"host"`
	}
	if err := json.Unmarshal(req.Config, &cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if req.Step != "cluster" || req.Type != "prepared" || req.Env.Project != "project" ||
		req.Deps["registry"]["host"] != plugin.String("dependency.example") ||
		len(req.Containers) != 1 || req.Containers[0].Step != "registry" ||
		len(req.Containers[0].Containers) != 1 || req.Containers[0].Containers[0].ID != "container-id" {
		return nil, fmt.Errorf("unexpected prepare request: %+v", req)
	}
	return &plugin.PrepareResult{
		EgressAllow:   []string{cfg.Host, "dependency.example"},
		OwnershipKeys: []string{"fixture:" + req.Step},
	}, nil
}
