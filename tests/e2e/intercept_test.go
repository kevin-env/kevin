//go:build e2e

package e2e

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
)

// interceptCUE mirrors examples/intercept/kevin.cue: fake_s3 (MiniStack)
// stands in for the real AWS S3 endpoints, s3_intercept registers both the
// bare and wildcard regional hostnames as intercept: true routes, and probe
// runs the real, unmodified aws-cli against those hostnames.
const interceptCUE = `project: "%s"

env: {
	fake_s3: {
		uses:  "builtin:container"
		label: "Fake S3 (MiniStack)"
		with: {
			image:  "ministackorg/ministack"
			expose: s3: {port: 4566}
		}
	}
	fake_s3_ready: {
		uses:  "builtin:wait"
		label: "S3 Ready"
		needs: ["fake_s3"]
		with: {
			timeout: "2m"
			http: url: "http://${needs.fake_s3.out.host_4566}/"
		}
	}
	s3_intercept: {
		uses:  "builtin:route"
		label: "Intercept S3"
		needs: ["fake_s3", "fake_s3_ready"]
		with: routes: [
			{host: "s3.us-east-1.amazonaws.com", address: "${needs.fake_s3.out.host_4566}", intercept: true},
			{host: "*.s3.us-east-1.amazonaws.com", address: "${needs.fake_s3.out.host_4566}", intercept: true},
		]
	}
	probe: {
		uses:  "builtin:container"
		label: "Probe (through proxy)"
		needs: ["fake_s3", "s3_intercept"]
		with: {
			image:      "amazon/aws-cli"
			entrypoint: ["sh", "-c"]
			volumes: [RESULT_VOLUME]
			env: {
				AWS_ACCESS_KEY_ID:     "test"
				AWS_SECRET_ACCESS_KEY: "test"
				AWS_DEFAULT_REGION:    "us-east-1"
				AWS_CA_BUNDLE:         "/usr/local/share/ca-certificates/kevin.crt"
			}
			cmd: ["""
				set -e
				echo hello from kevin > /tmp/hello.txt
				echo '--- aws s3 mb: create the bucket ---'
				aws s3 mb s3://kevin-example
				echo '--- aws s3 cp: upload a file ---'
				aws s3 cp /tmp/hello.txt s3://kevin-example/hello.txt
				echo '--- aws s3 ls: list the bucket ---'
				aws s3 ls s3://kevin-example
				echo '--- aws s3 cp: read the file back ---'
				aws s3 cp s3://kevin-example/hello.txt /result/hello.tmp
				mv /result/hello.tmp /result/hello.txt
				sleep 3600
				"""]
		}
	}
}
`

// InterceptSuite covers a user faking a real hostname with builtin:route and
// intercept: true.
//
// Tier: e2e.
type InterceptSuite struct {
	e2eSuite
}

func TestInterceptSuite(t *testing.T) {
	suite.Run(t, new(InterceptSuite))
}

func (s *InterceptSuite) TestIntercept() {
	s.requireDocker()

	project := s.name("kevin-e2e-intercept")
	resultDir := s.T().TempDir()
	cue := strings.Replace(interceptCUE, "RESULT_VOLUME", strconv.Quote(resultDir+":/result"), 1)
	dir := s.project(project, cue)

	p := s.startKevin(dir, "-C", dir, "run")
	s.waitFor(p, stepLine("probe", "ready"), 3*defaultTimeout)
	out := p.buf.String()

	m := addrRE.FindAllStringSubmatch(out, -1)
	var proxyAddr string
	for _, row := range m {
		if row[1] == "proxy" {
			proxyAddr = row[2]
		}
	}
	s.Require().NotEmpty(proxyAddr, "output:\n%s", out)

	s.T().Cleanup(func() {
		require := s.Require()
		require.NoError(p.interrupt())
		s.waitExit(p, defaultTimeout)
	})

	var result []byte
	s.Require().Eventually(func() bool {
		var err error
		result, err = os.ReadFile(filepath.Join(resultDir, "hello.txt"))
		return err == nil
	}, defaultTimeout, 100*time.Millisecond, "probe did not complete the S3 operations")
	s.Equal("hello from kevin\n", string(result))

	// From the host: the interception isn't container-only.
	pem, err := os.ReadFile(filepath.Join(dir, ".kevin", "root.crt"))
	s.Require().NoError(err)
	client := proxyHTTPClient(proxyAddr, newCertPool(pem))

	resp := httpGet(s.T(), client, "https://s3.us-east-1.amazonaws.com/")
	defer resp.Body.Close() //nolint:errcheck // read-only response body
	s.NotEqual(http.StatusForbidden, resp.StatusCode, "the host-side request must also land on the fake, not get egress-denied")
}
