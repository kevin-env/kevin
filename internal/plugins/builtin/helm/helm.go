// Package helm installs or upgrades a Helm release on an existing
// Kubernetes cluster, using the host helm binary. Down uninstalls the
// release unless the step sets keep, which leaves it in place. A release that
// already has the name is upgraded and taken over, in either scope.
package helm

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/kevin-env/kevin/internal/command"
	helmcmd "github.com/kevin-env/kevin/internal/command/helm"
	"github.com/kevin-env/kevin/internal/plugins/builtin/kubeconfig"
	"github.com/kevin-env/kevin/plugin"
)

//go:embed schema.cue
var schema []byte

// config is the decoded with block of one step.
type config struct {
	Kubeconfig       string   `json:"kubeconfig"`
	Context          string   `json:"context"`
	Release          string   `json:"release"`
	Namespace        string   `json:"namespace"`
	CreateNamespace  bool     `json:"create_namespace"`
	Chart            string   `json:"chart"`
	Repo             string   `json:"repo"`
	Version          string   `json:"version"`
	ValuesFiles      []string `json:"values_files"`
	PostRenderer     string   `json:"post_renderer"`
	PostRendererArgs []string `json:"post_renderer_args"`
	Wait             string   `json:"wait"`
	Atomic           bool     `json:"atomic"`
	Keep             bool     `json:"keep"`
}

// cli is the part of the helm command line that a Step calls.
type cli interface {
	Status(ctx context.Context, spec helmcmd.StatusSpec) (helmcmd.Release, error)
	UpgradeInstall(ctx context.Context, spec helmcmd.UpgradeSpec) (string, error)
	Uninstall(ctx context.Context, spec helmcmd.UninstallSpec) (string, error)
}

// Step is the helm step.
type Step struct {
	cli cli
}

// New returns the helm step, running helm with [command.Default].
func New() plugin.Step { return plugin.Typed(schema, Step{cli: helmcmd.New(command.Default)}) } //nolint:ireturn // the step is the SDK contract

// Step must keep satisfying plugin.TypedStep.
var _ plugin.TypedStep[config] = Step{}

// Kind reports that a helm step performs an action.
func (Step) Kind() plugin.StepKind { return plugin.StepKindAction }

// Step must keep satisfying plugin.TypedDowner.
var _ plugin.TypedDowner[config] = Step{}

// Step must keep satisfying plugin.IdempotentStep.
var _ plugin.IdempotentStep = Step{}

// Idempotent reports that a helm step is idempotent. Up always runs helm
// upgrade --install, which reconciles the release instead of erroring
// when it already exists.
func (Step) Idempotent() bool { return true }

// Step must keep satisfying plugin.TypedPreparer.
var _ plugin.TypedPreparer[config] = Step{}

// Prepare names the ownership key of the release.
func (Step) Prepare(_ context.Context, cfg config, _ *plugin.UpRequest) (*plugin.PrepareResult, error) {
	return &plugin.PrepareResult{OwnershipKeys: []string{ownershipKey(cfg)}}, nil
}

// Up installs the release, or upgrades the one that has the name and takes it
// over, whoever installed it. Helm decides what an upgrade changes, whatever
// state the release is in.
func (s Step) Up(ctx context.Context, cfg config, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	spec, err := upgradeSpec(cfg, req.Env)
	if err != nil {
		return nil, err
	}
	return s.upgradeInstall(ctx, cfg, spec, out)
}

// Step must keep satisfying plugin.TypedEnsurer.
var _ plugin.TypedEnsurer[config] = Step{}

// Ensure does what Up does, in either scope. The scopes differ in how long the
// release lives, not in what is done to one that exists.
func (s Step) Ensure(ctx context.Context, cfg config, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	return s.Up(ctx, cfg, req, out)
}

// status asks helm for the release of the step. It returns nil if there is
// none.
func (s Step) status(ctx context.Context, cfg config) (*helmcmd.Release, error) {
	release, err := s.cli.Status(ctx, helmcmd.StatusSpec{
		Kubeconfig: cfg.Kubeconfig,
		Context:    cfg.Context,
		Release:    cfg.Release,
		Namespace:  cfg.Namespace,
	})
	if errors.Is(err, helmcmd.ErrReleaseNotFound) {
		return nil, nil //nolint:nilnil // a missing release is a lookup miss, not a failure
	}
	if err != nil {
		return nil, fmt.Errorf("helm: check for release %q: %w", cfg.Release, err)
	}
	return &release, nil
}

// upgradeSpec builds the helm upgrade --install call that the with block
// declares.
func upgradeSpec(cfg config, env plugin.Env) (helmcmd.UpgradeSpec, error) {
	wait, err := parseDuration(cfg.Wait)
	if err != nil {
		return helmcmd.UpgradeSpec{}, fmt.Errorf("helm: wait %q: %w", cfg.Wait, err)
	}

	values := make([]string, len(cfg.ValuesFiles))
	for i, f := range cfg.ValuesFiles {
		values[i] = resolvePath(f, env.ProjectDir)
	}

	return helmcmd.UpgradeSpec{
		Kubeconfig:       cfg.Kubeconfig,
		Context:          cfg.Context,
		Release:          cfg.Release,
		Namespace:        cfg.Namespace,
		CreateNamespace:  cfg.CreateNamespace,
		Chart:            resolveChart(cfg.Chart, cfg.Repo, env.ProjectDir),
		Repo:             cfg.Repo,
		Version:          cfg.Version,
		ValuesFiles:      values,
		PostRenderer:     cfg.PostRenderer,
		PostRendererArgs: cfg.PostRendererArgs,
		Wait:             wait,
		Atomic:           cfg.Atomic,
	}, nil
}

// upgradeInstall runs spec and reports the release.
func (s Step) upgradeInstall(ctx context.Context, cfg config, spec helmcmd.UpgradeSpec, out plugin.Emitter) (*plugin.Result, error) {
	out.Log("stdout", "upgrading release "+cfg.Release)
	if _, err := s.cli.UpgradeInstall(ctx, spec); err != nil {
		return nil, fmt.Errorf("helm: %w", err)
	}
	out.Log("stdout", "release "+cfg.Release+" ready")

	return &plugin.Result{Outputs: outputs(cfg)}, nil
}

// outputs is what a step publishes about its release.
func outputs(cfg config) map[string]plugin.Value {
	return plugin.StringMap(map[string]string{
		"release":    cfg.Release,
		"namespace":  cfg.Namespace,
		"kubeconfig": cfg.Kubeconfig,
		"context":    cfg.Context,
	})
}

// Step must keep satisfying plugin.TypedExporter.
var _ plugin.TypedExporter[config] = Step{}

// Export reports the outputs that Up and Ensure publish, for a release that is
// installed, whoever installed it. Without a release it returns
// [ErrNotInstalled]. Export changes nothing.
func (s Step) Export(ctx context.Context, cfg config, _ *plugin.ExportRequest) (*plugin.ExportResult, error) {
	release, err := s.status(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, notInstalled(cfg)
	}
	return &plugin.ExportResult{Out: outputs(cfg)}, nil
}

// notInstalled reports that there is no release to export.
func notInstalled(cfg config) error {
	return fmt.Errorf("helm: release %q is not in namespace %q, run `kevin run` or `kevin setup` first: %w", cfg.Release, cfg.Namespace, ErrNotInstalled)
}

// Down uninstalls the release in either scope, whatever its labels. If the
// step's with block sets keep, Down does nothing and the release stays
// installed.
func (s Step) Down(ctx context.Context, cfg config, req *plugin.DownRequest, out plugin.Emitter) error {
	if cfg.Keep {
		out.Log("stdout", "keeping release "+cfg.Release)
		return nil
	}
	if kubeconfig.Missing(req.Env.Workspace, cfg.Kubeconfig) {
		// The cluster never finished, or is gone, so the release went with it.
		out.Log("stdout", "release "+cfg.Release+" already gone: its cluster has no kubeconfig")
		return nil
	}
	err := s.uninstall(ctx, cfg, out)
	// The cluster of a kubeconfig that kevin wrote is removed after its
	// releases, so one that is down for a moment loses the release with it.
	if errors.Is(err, helmcmd.ErrClusterUnreachable) && kubeconfig.IsCluster(req.Env.Workspace, cfg.Kubeconfig) {
		out.Log("stdout", "release "+cfg.Release+" already gone: its cluster does not answer")
		return nil
	}
	return err
}

// uninstall removes the release. A release that is already gone is not an
// error.
func (s Step) uninstall(ctx context.Context, cfg config, out plugin.Emitter) error {
	out.Log("stdout", "uninstalling release "+cfg.Release)
	if _, err := s.cli.Uninstall(ctx, helmcmd.UninstallSpec{
		Kubeconfig: cfg.Kubeconfig,
		Context:    cfg.Context,
		Release:    cfg.Release,
		Namespace:  cfg.Namespace,
	}); err != nil {
		if errors.Is(err, helmcmd.ErrReleaseNotFound) {
			out.Log("stdout", "release "+cfg.Release+" already gone")
			return nil
		}
		return fmt.Errorf("helm: %w", err)
	}
	out.Log("stdout", "release "+cfg.Release+" uninstalled")
	return nil
}

// parseDuration reads the wait duration. It returns 0 if s is empty.
func parseDuration(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	return time.ParseDuration(s) //nolint:wrapcheck // caller wraps
}

// resolveChart resolves chart as a local path, unless repo is set (chart is
// then a name inside that repo) or chart already carries a URL scheme, such
// as oci://.
func resolveChart(chart, repo, projectDir string) string {
	if repo != "" || strings.Contains(chart, "://") {
		return chart
	}
	return resolvePath(chart, projectDir)
}

// resolvePath resolves a path against the project directory.
// An absolute path, an empty path, or a missing project directory pass through
// unchanged.
func resolvePath(path, projectDir string) string {
	if path == "" || projectDir == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(projectDir, path)
}
