//go:build integration

package helm

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"

	"github.com/kevin-env/kevin/internal/command"
	helmcmd "github.com/kevin-env/kevin/internal/command/helm"
	kindcmd "github.com/kevin-env/kevin/internal/command/kind"
	"github.com/kevin-env/kevin/internal/container/docker"
	"github.com/kevin-env/kevin/plugin"
)

// HelmSuite drives the helm step against a real single-node kind cluster, with
// a local chart that holds one ConfigMap. A cluster takes minutes to create,
// so the suite creates exactly one, and each test uses its own namespace.
//
// Tier: integration.
type HelmSuite struct {
	suite.Suite

	cluster    string
	kubeconfig string
	chart      string
}

func TestHelmSuite(t *testing.T) {
	suite.Run(t, new(HelmSuite))
}

// SetupSuite writes the chart and creates the cluster once for every test in
// the suite.
func (s *HelmSuite) SetupSuite() {
	t := s.T()
	if err := (docker.Client{}).Available(t.Context()); err != nil {
		t.Skip("docker is unavailable:", err)
	}
	if err := helmcmd.New(command.Default).Available(t.Context()); err != nil {
		t.Skip("helm is unavailable:", err)
	}
	for _, binary := range []string{"kind", "kubectl"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skip(binary+" is unavailable:", err)
		}
	}

	dir := t.TempDir()
	s.chart = filepath.Join(dir, "chart")
	s.writeFile(filepath.Join(s.chart, "Chart.yaml"), "apiVersion: v2\nname: settings\nversion: 0.1.0\n")
	// The value is not quoted, so a number makes an upgrade that the API
	// server rejects.
	s.writeFile(filepath.Join(s.chart, "templates", "configmap.yaml"),
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-settings\ndata:\n  message: {{ .Values.message }}\n")
	s.writeFile(filepath.Join(s.chart, "values.yaml"), "message: default\n")

	s.cluster = "helm-it-" + uuid.NewString()[:8]
	s.kubeconfig = filepath.Join(dir, "kubeconfig")
	kind := kindcmd.New(command.Default)
	t.Cleanup(func() {
		s.NoError(kind.Delete(context.WithoutCancel(t.Context()),
			kindcmd.DeleteSpec{Name: s.cluster, Kubeconfig: s.kubeconfig}, io.Discard))
	})
	s.Require().NoError(kind.Create(t.Context(), kindcmd.CreateSpec{
		Name:       s.cluster,
		Kubeconfig: s.kubeconfig,
		Config:     "kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\n",
		Wait:       5 * time.Minute,
	}, os.Stderr, os.Stderr))
}

func (s *HelmSuite) writeFile(path, content string) {
	s.Require().NoError(os.MkdirAll(filepath.Dir(path), 0o700))
	s.Require().NoError(os.WriteFile(path, []byte(content), 0o600))
}

// TestEnsureUpgradesTheRelease proves that, in either scope, Ensure installs a
// missing release, and that a later Ensure with other values upgrades that same
// release, even after an upgrade that failed.
func (s *HelmSuite) TestEnsureUpgradesTheRelease() {
	for _, scope := range scopes {
		env, release := s.env(scope), "owned-"+scope.String()
		s.Require().NoError(s.ensure(env, release, "one"))
		s.Equal(releaseState{Revision: 1, Status: "deployed"}, s.state(release, release))
		s.Equal("one", s.message(release, release))

		s.Require().NoError(s.ensure(env, release, "two"))
		s.Equal(releaseState{Revision: 2, Status: "deployed"}, s.state(release, release))
		s.Equal("two", s.message(release, release))

		s.Require().Error(s.ensure(env, release, "5"), "the API server must reject a number in a ConfigMap")
		s.Equal(releaseState{Revision: 3, Status: "failed"}, s.state(release, release))

		s.Require().NoError(s.ensure(env, release, "three"))
		s.Equal(releaseState{Revision: 4, Status: "deployed"}, s.state(release, release))
		s.Equal("three", s.message(release, release))
	}
}

// TestAReleaseOfAnyoneIsTakenOver proves that, in either scope, Ensure upgrades
// a release that has the name, whoever installed it, and that a second step
// of another project that names the release takes it over as well.
func (s *HelmSuite) TestAReleaseOfAnyoneIsTakenOver() {
	for _, scope := range scopes {
		env := s.env(scope)

		native := "native-" + scope.String()
		s.installNatively(native)
		s.Require().NoError(s.ensure(env, native, "kevin"))
		s.Equal(releaseState{Revision: 2, Status: "deployed"}, s.state(native, native))
		s.Equal("kevin", s.message(native, native))

		other := "other-" + scope.String()
		stranger := env
		stranger.Project += "-stranger"
		s.Require().NoError(s.ensure(stranger, other, "one"))
		s.Require().NoError(s.ensure(env, other, "two"))
		s.Equal(releaseState{Revision: 2, Status: "deployed"}, s.state(other, other))
		s.Equal("two", s.message(other, other))
	}
}

// TestAReinstallOverHistoryDeploys proves that, in either scope, Ensure
// installs over a release that was uninstalled with its history kept.
func (s *HelmSuite) TestAReinstallOverHistoryDeploys() {
	for _, scope := range scopes {
		env, release := s.env(scope), "history-"+scope.String()
		s.Require().NoError(s.ensure(env, release, "one"))
		s.run("helm", "uninstall", release, "--keep-history", "--kubeconfig", s.kubeconfig, "-n", release)

		s.Require().NoError(s.ensure(env, release, "two"))
		s.Equal("deployed", s.state(release, release).Status)
		s.Equal("two", s.message(release, release))
	}
}

// TestDownUninstallsTheNamedRelease proves that, in either scope, Down
// uninstalls the release that has the name even when someone else installed it,
// and that a release of the same name in another namespace stays.
func (s *HelmSuite) TestDownUninstallsTheNamedRelease() {
	for _, scope := range scopes {
		env := s.env(scope)
		native, twin := "down-"+scope.String(), "twin-"+scope.String()
		s.installNatively(native)
		s.installNatively(twin+"-other", twin)

		s.Require().NoError(s.down(env, native))
		_, err := s.status(native, native)
		s.Require().ErrorIs(err, helmcmd.ErrReleaseNotFound)

		s.Require().NoError(s.ensureIn(env, twin, twin+"-owned", "kevin"))
		s.Require().NoError(s.downIn(env, twin, twin+"-owned"))
		_, err = s.status(twin, twin+"-owned")
		s.Require().ErrorIs(err, helmcmd.ErrReleaseNotFound)
		s.Equal(releaseState{Revision: 1, Status: "deployed"}, s.state(twin, twin+"-other"))
		s.Equal("native", s.message(twin, twin+"-other"))

		s.Require().NoError(s.downIn(env, twin, twin+"-owned"), "an absent release is not an error")
	}
}

// TestExportReportsTheInstalledRelease proves that, in either scope, Export
// reads back what Ensure returned, without a new revision, reports a release
// that helm itself installed, and fails once the release is gone.
func (s *HelmSuite) TestExportReportsTheInstalledRelease() {
	step := typed(Step{cli: helmcmd.New(command.Default)})
	for _, scope := range scopes {
		env, release := s.env(scope), "exported-"+scope.String()
		with := s.with(release, release, "one")

		ensured, err := step.Ensure(s.T().Context(), &plugin.UpRequest{Step: "app", Env: env, Config: with}, &capture{})
		s.Require().NoError(err)

		req := &plugin.ExportRequest{Step: "app", Env: env, Config: with}
		exported, err := step.Export(s.T().Context(), req)
		s.Require().NoError(err)
		s.Equal(ensured.Outputs, exported.Out)
		s.Equal(releaseState{Revision: 1, Status: "deployed"}, s.state(release, release))

		s.Require().NoError(s.down(env, release))
		_, err = step.Export(s.T().Context(), req)
		s.Require().ErrorIs(err, ErrNotInstalled)

		s.installNatively(release)
		exported, err = step.Export(s.T().Context(), req)
		s.Require().NoError(err, "a release that helm installed is exported")
		s.Equal(ensured.Outputs, exported.Out)
	}
}

// env is the environment of a step in scope.
func (s *HelmSuite) env(scope plugin.Scope) plugin.Env {
	return plugin.Env{Project: s.cluster, Scope: scope}
}

// with builds the with block of a release. atomic is off so that a failed
// upgrade leaves the release in the failed state.
func (s *HelmSuite) with(release, namespace, message string) []byte {
	values := filepath.Join(s.T().TempDir(), "values.yaml")
	s.writeFile(values, "message: "+message+"\n")
	data := s.marshal(map[string]any{
		"kubeconfig": s.kubeconfig, "release": release, "namespace": namespace,
		"chart": s.chart, "values_files": []string{values}, "wait": "2m", "atomic": false,
	})
	return withDefaults(s.T(), string(data))
}

func (s *HelmSuite) marshal(v any) []byte {
	data, err := json.Marshal(v)
	s.Require().NoError(err)
	return data
}

// ensure runs Ensure for a release in the namespace of the same name.
func (s *HelmSuite) ensure(env plugin.Env, release, message string) error {
	return s.ensureIn(env, release, release, message)
}

func (s *HelmSuite) ensureIn(env plugin.Env, release, namespace, message string) error {
	_, err := typed(Step{cli: helmcmd.New(command.Default)}).Ensure(s.T().Context(),
		&plugin.UpRequest{Step: "app", Env: env, Config: s.with(release, namespace, message)}, &capture{})
	return err
}

// down runs Down for a release in the namespace of the same name.
func (s *HelmSuite) down(env plugin.Env, release string) error {
	return s.downIn(env, release, release)
}

func (s *HelmSuite) downIn(env plugin.Env, release, namespace string) error {
	return typed(Step{cli: helmcmd.New(command.Default)}).Down(s.T().Context(),
		&plugin.DownRequest{Step: "app", Env: env, Config: s.with(release, namespace, "unused")}, &capture{})
}

// installNatively installs a release with helm itself. The release name is
// namespace unless one is given.
func (s *HelmSuite) installNatively(namespace string, release ...string) {
	name := namespace
	if len(release) > 0 {
		name = release[0]
	}
	s.run("helm", "install", name, s.chart, "--kubeconfig", s.kubeconfig,
		"-n", namespace, "--create-namespace", "--set", "message=native")
}

func (s *HelmSuite) status(release, namespace string) (helmcmd.Release, error) {
	return helmcmd.New(command.Default).Status(s.T().Context(),
		helmcmd.StatusSpec{Kubeconfig: s.kubeconfig, Release: release, Namespace: namespace})
}

// releaseState is the latest revision of a release.
type releaseState struct {
	Revision int
	Status   string
}

func (s *HelmSuite) state(release, namespace string) releaseState {
	out := s.run("helm", "status", release, "--kubeconfig", s.kubeconfig, "-n", namespace, "-o", "json")
	var status struct {
		Version int `json:"version"`
	}
	s.Require().NoError(json.Unmarshal([]byte(out), &status))
	observed, err := s.status(release, namespace)
	s.Require().NoError(err)
	s.Require().Equal(release, observed.Name)
	s.Require().Equal(namespace, observed.Namespace)
	return releaseState{Revision: status.Version, Status: observed.Status}
}

// message reads what the ConfigMap of a release holds in the cluster.
func (s *HelmSuite) message(release, namespace string) string {
	return s.run("kubectl", "--kubeconfig", s.kubeconfig, "-n", namespace,
		"get", "configmap", release+"-settings", "-o", "jsonpath={.data.message}")
}

func (s *HelmSuite) run(binary string, args ...string) string {
	out, err := exec.CommandContext(s.T().Context(), binary, args...).Output()
	s.Require().NoError(err, "%s %v", binary, args)
	return string(out)
}
