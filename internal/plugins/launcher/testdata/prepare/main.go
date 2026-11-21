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
func (prepared) Up(context.Context, *plugin.UpRequest, plugin.Emitter) (*plugin.Result, error) {
	return &plugin.Result{}, nil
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
	return &plugin.PrepareResult{EgressAllow: []string{cfg.Host, "dependency.example"}}, nil
}
