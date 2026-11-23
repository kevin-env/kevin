//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/suite"
)

// PackageSuite covers selecting a CUE package mode with --tag and supplying
// local package settings.
//
// Tier: e2e.
type PackageSuite struct {
	e2eSuite
}

func TestPackageSuite(t *testing.T) {
	suite.Run(t, new(PackageSuite))
}

// TestLocalSettings covers a local CUE file supplying a package value.
func (s *PackageSuite) TestLocalSettings() {
	dir := s.T().TempDir()
	s.writeCUE(dir, fmt.Sprintf(`package kevin
%s
project: %q
note: string
plugins: echo: cmd: %s
env: a: {uses: "echo:echo", with: message: "local setting: \(note)"}
`, proxyBlock(s.T()), s.name("kevin-e2e-local"), strconv.Quote(s.echoPluginBin())))
	s.writeCUEFile(dir, "kevin.local.cue", "package kevin\nnote: \"from-local\"\n")
	out, code := s.runUntil(dir, stepLine("a", "ready"), "-C", dir, "run")
	s.Require().Equal(0, code, "output:\n%s", out)
	out, code = s.runToCompletion(dir, "-C", dir, "logs", "a")
	s.Require().Equal(0, code, "output:\n%s", out)
	s.Contains(out, "local setting: from-local")
}

// TestTagFlipsMode covers --tag: a bare -t airgap flips an @tag-gated field,
// bridged into a schema-defaulted field via the "if airgap {...}" pattern
// docs/guides/proxy-and-egress.md documents, and spliced into a step's
// message via CUE's own string interpolation so the durable log proves it
// landed.
func (s *PackageSuite) TestTagFlipsMode() {
	dir := s.T().TempDir()
	project := s.name("kevin-e2e-tag-flip")
	echoBin := strconv.Quote(s.echoPluginBin())

	s.writeCUE(dir, fmt.Sprintf(`package kevin

`+proxyBlock(s.T())+`
project: %s
airgap: bool | *false @tag(airgap,type=bool)
note: *"normal" | string
if airgap {
	note: "airgap-mode"
}
plugins: echo: cmd: %s
env: a: {uses: "echo:echo", with: message: "note is \(note)"}
`, strconv.Quote(project), echoBin))

	out, code := s.runUntil(dir, stepLine("a", "ready"), "-C", dir, "run")
	s.Equal(0, code, "output:\n%s", out)
	logs, err := os.ReadFile(filepath.Join(dir, ".kevin", "logs.ndjson"))
	s.Require().NoError(err)
	s.Contains(string(logs), "note is normal", "airgap defaults false, so note must keep its own default")

	out, code = s.runUntil(dir, stepLine("a", "ready"), "-C", dir, "-t", "airgap", "run")
	s.Equal(0, code, "output:\n%s", out)
	logs, err = os.ReadFile(filepath.Join(dir, ".kevin", "logs.ndjson"))
	s.Require().NoError(err)
	s.Contains(string(logs), "note is airgap-mode", "a bare -t airgap must behave like -t airgap=true")
}
