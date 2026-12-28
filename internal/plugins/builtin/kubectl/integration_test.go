//go:build integration

package kubectl

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"

	"github.com/kevin-env/kevin/internal/command"
	kindcmd "github.com/kevin-env/kevin/internal/command/kind"
	kubectlcmd "github.com/kevin-env/kevin/internal/command/kubectl"
	"github.com/kevin-env/kevin/internal/container/docker"
	"github.com/kevin-env/kevin/plugin"
)

// namespace holds every object that the suite declares or adds by hand.
const namespace = "default"

// KubectlSuite applies, reapplies and removes a persistent step against one
// single-node kind cluster, which the suite creates once.
//
// Tier: integration.
type KubectlSuite struct {
	suite.Suite

	kubeconfig string
}

func TestKubectlSuite(t *testing.T) {
	suite.Run(t, new(KubectlSuite))
}

// SetupSuite creates the cluster.
func (s *KubectlSuite) SetupSuite() {
	t := s.T()
	if err := (docker.Client{}).Available(t.Context()); err != nil {
		t.Skip("docker is unavailable:", err)
	}
	kind := kindcmd.New(command.Default)
	if err := kind.Available(t.Context()); err != nil {
		t.Skip("kind is unavailable:", err)
	}
	if err := kubectlcmd.New(command.Default).Available(t.Context()); err != nil {
		t.Skip("kubectl is unavailable:", err)
	}

	name := "kubectl-it-" + uuid.NewString()[:8]
	s.kubeconfig = filepath.Join(t.TempDir(), "kubeconfig")
	t.Cleanup(func() {
		assert.NoError(t, kind.Delete(context.WithoutCancel(t.Context()),
			kindcmd.DeleteSpec{Name: name, Kubeconfig: s.kubeconfig}, io.Discard))
	})
	out, err := exec.CommandContext(t.Context(), "kind", "create", "cluster",
		"--name", name, "--kubeconfig", s.kubeconfig, "--wait", "5m").CombinedOutput()
	s.Require().NoError(err, "create the cluster: %s", out)
}

// TestEnsureReconcilesTheDeclaredObject proves that Ensure creates the
// declared object, changes nothing when nothing changed, updates the same
// object when the manifest changes, creates it again once it is gone, and
// that a setup Down removes it without touching an object that the manifest
// does not declare.
func (s *KubectlSuite) TestEnsureReconcilesTheDeclaredObject() {
	t := s.T()
	env := plugin.Env{ProjectDir: t.TempDir(), Scope: plugin.ScopeSetup}
	with, err := json.Marshal(config{Kubeconfig: s.kubeconfig, Path: "declared.yaml"})
	s.Require().NoError(err)
	declare := func(value string) {
		manifest := fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: declared\n  namespace: %s\ndata:\n  value: %s\n", namespace, value)
		s.Require().NoError(os.WriteFile(filepath.Join(env.ProjectDir, "declared.yaml"), []byte(manifest), 0o600))
	}
	step := Step{cli: kubectlcmd.New(command.Default)}
	ensure := func() {
		_, ensureErr := ensurer(t, step).Ensure(t.Context(), &plugin.UpRequest{Step: "app", Env: env, Config: with}, &capture{})
		s.Require().NoError(ensureErr)
	}

	declare("one")
	ensure()
	created := s.configMap("declared")
	s.Equal("one", created.Data["value"])

	s.kubectl("create", "configmap", "unrelated", "--from-literal=value=mine")
	unrelated := s.configMap("unrelated")

	ensure()
	s.Equal(created, s.configMap("declared"), "an unchanged manifest must leave the object as it was")

	declare("two")
	ensure()
	updated := s.configMap("declared")
	s.Equal("two", updated.Data["value"])
	s.Equal(created.Metadata.UID, updated.Metadata.UID, "apply must update the object, not replace it")
	s.Equal(unrelated, s.configMap("unrelated"))

	s.kubectl("delete", "configmap", "declared")
	ensure()
	s.Equal("two", s.configMap("declared").Data["value"], "Ensure must create a missing object again")

	down := func() {
		s.Require().NoError(typed(step).Down(t.Context(), &plugin.DownRequest{Step: "app", Env: env, Config: with}, &capture{}))
	}
	down()
	s.Empty(s.kubectl("get", "configmap", "declared", "--ignore-not-found", "-o", "name"))
	s.Equal(unrelated, s.configMap("unrelated"), "Down must remove only what the manifest declares")
	down()
}

// configMap is the part of a ConfigMap that shows whether it changed.
type configMap struct {
	Metadata struct {
		UID             string `json:"uid"`
		ResourceVersion string `json:"resourceVersion"` //nolint:tagliatelle // the Kubernetes API names the field
	} `json:"metadata"`
	Data map[string]string `json:"data"`
}

func (s *KubectlSuite) configMap(name string) configMap {
	var cm configMap
	s.Require().NoError(json.Unmarshal([]byte(s.kubectl("get", "configmap", name, "-o", "json")), &cm))
	s.Require().NotEmpty(cm.Metadata.UID)
	return cm
}

// kubectl runs kubectl in the suite namespace and returns its standard output.
func (s *KubectlSuite) kubectl(args ...string) string {
	args = append([]string{"--kubeconfig", s.kubeconfig, "-n", namespace}, args...)
	out, err := exec.CommandContext(s.T().Context(), "kubectl", args...).Output()
	s.Require().NoError(err, "kubectl %v", args)
	return string(out)
}
