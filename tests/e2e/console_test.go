//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/stretchr/testify/suite"
)

// ConsoleSuite covers a user opening the console, the parts checkable
// over plain HTTP: page title and step-label text, live log panels, proxy
// traffic in the traffic view, and a rerun cycling a step back to ready, all
// in one ordered TestConsole walk. A second test checks --open handing the
// console URL to the OS opener (a fake one on PATH). ConsoleBrowserSuite
// below covers the client-side parts in Chrome.
//
// Tier: e2e.
type ConsoleSuite struct {
	e2eSuite
}

func TestConsoleSuite(t *testing.T) {
	suite.Run(t, new(ConsoleSuite))
}

func (s *ConsoleSuite) TestConsole() {
	s.requireDocker()

	project := s.name("kevin-e2e-console")
	dir := s.project(project, webCUE)

	p := s.startKevin(dir, "-C", dir, "run")
	s.waitFor(p, stepLine("noproxy", "ready"), defaultTimeout)
	out := p.buf.String()

	var consoleAddr, proxyAddr string
	for _, row := range addrRE.FindAllStringSubmatch(out, -1) {
		switch row[1] {
		case "console":
			consoleAddr = row[2]
		case "proxy":
			proxyAddr = row[2]
		}
	}
	s.Require().NotEmpty(consoleAddr, "output:\n%s", out)
	s.Require().NotEmpty(proxyAddr, "output:\n%s", out)

	s.T().Cleanup(func() {
		require := s.Require()
		require.NoError(p.interrupt())
		s.waitExit(p, defaultTimeout)
	})

	body := s.getPage(consoleAddr)
	s.Contains(body, "<title>kevin: "+project+"</title>")
	s.Contains(body, "Web Server", "step cards must show the label, not the bare step name")
	s.Contains(body, "starting nginx:alpine", "the step's own log lines must be visible")

	s.generateProxyTraffic(dir, proxyAddr)
	body = s.getPage(consoleAddr)
	s.Contains(body, "<td>web.kevin.home</td>", "proxy traffic must show up in the traffic view")

	upCountBefore := strings.Count(out, stepLine("web", "up"))
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"http://"+consoleAddr+"/steps/web/rerun", strings.NewReader("cascade=false"))
	s.Require().NoError(err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	s.Require().NoError(err)
	_ = resp.Body.Close()
	s.Equal(http.StatusAccepted, resp.StatusCode)

	s.Require().Eventually(func() bool {
		return strings.Count(p.buf.String(), stepLine("web", "up")) > upCountBefore
	}, defaultTimeout, 100*time.Millisecond, "rerun must cycle the step back through up")

	s.Require().Eventually(func() bool {
		return strings.Count(p.buf.String(), stepLine("web", "ready")) >= 2
	}, defaultTimeout, 100*time.Millisecond, "rerun must reach ready again")

	rerunOut, code := s.runToCompletion(dir, "-C", dir, "rerun", "web")
	s.Equal(0, code, "output:\n%s", rerunOut)
	s.Contains(rerunOut, "web ready")
}

func (s *ConsoleSuite) getPage(consoleAddr string) string {
	resp := httpGet(s.T(), http.DefaultClient, "http://"+consoleAddr+"/")
	defer resp.Body.Close() //nolint:errcheck // read-only response body
	body := readAll(s.T(), resp.Body)
	s.Equal(http.StatusOK, resp.StatusCode)
	return body
}

// generateProxyTraffic sends one request through the proxy so it shows up
// in the console's traffic view.
func (s *ConsoleSuite) generateProxyTraffic(dir, proxyAddr string) {
	pem, err := os.ReadFile(filepath.Join(dir, ".kevin", "root.crt"))
	s.Require().NoError(err)
	client := proxyHTTPClient(proxyAddr, newCertPool(pem))

	resp := httpGet(s.T(), client, "https://web.kevin.home/")
	defer resp.Body.Close() //nolint:errcheck // read-only response body
	s.Equal(http.StatusOK, resp.StatusCode, "traffic generation request must itself succeed")
}

// ConsoleBrowserSuite covers a user working in the console in a browser: the
// rerun button, the group sidebar, and the Graph tab. It drives a real
// Chrome, and skips when there is none, to see the client-side rendering
// and live updates that the HTTP-only ConsoleSuite cannot. It runs the
// groups environment, which needs no containers.
//
// Tier: e2e.
type ConsoleBrowserSuite struct {
	e2eSuite

	p       *kevinProc
	console string
	tab     context.Context //nolint:containedctx // a chromedp tab is itself a context, shared by the suite's tests
}

func TestConsoleBrowserSuite(t *testing.T) {
	suite.Run(t, new(ConsoleBrowserSuite))
}

func (s *ConsoleBrowserSuite) SetupSuite() {
	s.requireDocker()

	dir := s.T().TempDir()
	s.writeCUE(dir, proxyBlock(s.T())+fmt.Sprintf(groupsCUE, s.name("kevin-e2e-console-browser"), strconv.Quote(s.echoPluginBin())))
	s.p = s.startKevin(dir, "-C", dir, "run")
	s.waitFor(s.p, stepLine("hold", "up"), defaultTimeout)
	for _, row := range addrRE.FindAllStringSubmatch(s.p.buf.String(), -1) {
		if row[1] == "console" {
			s.console = row[2]
		}
	}
	s.Require().NotEmpty(s.console)

	tab := s.newChromeTab()
	s.tab = tab
	s.Require().NoError(chromedp.Do(tab,
		chromedp.Navigate("http://"+s.console+"/"),
		chromedp.WaitVisible(chromedp.CSS(`#steps`))))
}

// TestGroupCollapsesAndExpands proves the sidebar's group row hides its
// members until clicked.
func (s *ConsoleBrowserSuite) TestGroupCollapsesAndExpands() {
	member := `[id="step-env.db.primary"]`
	toggle := `label[for="group-toggle-env.db"]`
	s.Require().NoError(chromedp.Do(s.tab,
		chromedp.WaitNotVisible(chromedp.CSS(member)),
		chromedp.Click(chromedp.CSS(toggle)),
		chromedp.WaitVisible(chromedp.CSS(member)),
		chromedp.Click(chromedp.CSS(toggle)),
		chromedp.WaitNotVisible(chromedp.CSS(member)),
	))
}

// TestGraphTabExpandsAGroup proves the Graph tab draws a group as one box
// that expands into its members on click or Enter, and collapses again
// from the button above the graph.
func (s *ConsoleBrowserSuite) TestGraphTabExpandsAGroup() {
	group := `#graph .graph-node[data-group="env.db"]`
	member := `#graph .graph-node[data-step="env.db.primary"]`
	s.T().Cleanup(func() { _, _ = chromedp.Run(s.tab, chromedp.Reload()) })
	s.Require().NoError(chromedp.Do(s.tab,
		chromedp.Click(chromedp.CSS(`label[for="tab-graph"]`)),
		chromedp.WaitVisible(chromedp.CSS(group)),
		chromedp.Click(chromedp.CSS(group)),
		chromedp.WaitVisible(chromedp.CSS(member)),
		chromedp.WaitNotPresent(chromedp.CSS(group)),
		chromedp.Click(chromedp.CSS(`#graph .graph-collapse[data-group="env.db"]`)),
		chromedp.WaitVisible(chromedp.CSS(group)),
		chromedp.WaitNotPresent(chromedp.CSS(member)),
		chromedp.Focus(chromedp.CSS(group)),
		chromedp.KeyEvent("\r"),
		chromedp.WaitVisible(chromedp.CSS(member)),
	))
}

// TestGraphTabCatchesUpWhenOpened proves a step change while another tab
// shows reaches the Graph tab once it opens.
func (s *ConsoleBrowserSuite) TestGraphTabCatchesUpWhenOpened() {
	const record = `window.graphRedraws = 0;
		new MutationObserver(() => { window.graphRedraws++; })
			.observe(document.getElementById('panel-graph'), {childList: true});
		true`
	redraws := func() int {
		n, err := chromedp.Run(s.tab, chromedp.Evaluate[int](`window.graphRedraws`))
		s.Require().NoError(err)
		return n
	}
	lines := func() int {
		n, err := chromedp.Run(s.tab, chromedp.Evaluate[int](`document.getElementById('log-env.web').children.length`))
		s.Require().NoError(err)
		return n
	}
	s.T().Cleanup(func() { _, _ = chromedp.Run(s.tab, chromedp.Reload()) })
	s.Require().NoError(chromedp.Do(s.tab, chromedp.WaitReady(chromedp.CSS(`[id="step-env.web"].state-ready`))))
	_, err := chromedp.Run(s.tab, chromedp.Evaluate[bool](record))
	s.Require().NoError(err)
	before := lines()

	s.hoverWebRow()
	s.Require().NoError(chromedp.Do(s.tab, chromedp.Click(chromedp.CSS(`[id="step-env.web"] .split-btn`))))
	s.Require().Eventually(func() bool { return lines() > before }, defaultTimeout, 100*time.Millisecond,
		"the rerun must reach the page")
	s.Require().NoError(chromedp.Do(s.tab, chromedp.WaitReady(chromedp.CSS(`[id="step-env.web"].state-ready`))))
	s.Zero(redraws(), "the graph waits while its tab is hidden")

	s.Require().NoError(chromedp.Do(s.tab, chromedp.Click(chromedp.CSS(`label[for="tab-graph"]`))))
	s.Require().Eventually(func() bool { return redraws() > 0 }, defaultTimeout, 100*time.Millisecond,
		"opening the Graph tab must fetch the graph the hidden tab skipped")
}

// TestGraphTabRedrawsOnARerun proves the open Graph tab draws itself again
// when a rerun changes a step, with no page reload, and keeps an expanded
// group expanded. The rerun is too quick for the redraw to catch the step
// mid-run, so this checks that a redraw happened and shows the end state.
func (s *ConsoleBrowserSuite) TestGraphTabRedrawsOnARerun() {
	const record = `window.graphRedraws = 0;
		new MutationObserver(() => { window.graphRedraws++; })
			.observe(document.getElementById('panel-graph'), {childList: true});
		true`
	s.Require().NoError(chromedp.Do(s.tab,
		chromedp.Click(chromedp.CSS(`label[for="tab-graph"]`)),
		chromedp.Click(chromedp.CSS(`#graph .graph-node[data-group="env.db"]`)),
		chromedp.WaitVisible(chromedp.CSS(`#graph .graph-node[data-step="env.db.primary"]`)),
	))
	s.T().Cleanup(func() { _, _ = chromedp.Run(s.tab, chromedp.Reload()) })
	_, err := chromedp.Run(s.tab, chromedp.Evaluate[bool](record))
	s.Require().NoError(err)

	s.hoverWebRow()
	s.Require().NoError(chromedp.Do(s.tab, chromedp.Click(chromedp.CSS(`[id="step-env.web"] .split-btn`))))
	s.Require().Eventually(func() bool {
		n, err := chromedp.Run(s.tab, chromedp.Evaluate[int](`window.graphRedraws`))
		return err == nil && n > 0
	}, defaultTimeout, 100*time.Millisecond, "the graph must redraw after the rerun")
	s.Require().NoError(chromedp.Do(s.tab,
		chromedp.WaitVisible(chromedp.CSS(`#graph .graph-node.state-ready[data-step="env.web"]`)),
		chromedp.WaitVisible(chromedp.CSS(`#graph .graph-node[data-step="env.db.primary"]`)),
	))
}

// TestGroupIsCollapsedAgainAfterReload proves an expanded group is not
// remembered across a page reload.
func (s *ConsoleBrowserSuite) TestGroupIsCollapsedAgainAfterReload() {
	member := `[id="step-env.db.primary"]`
	s.Require().NoError(chromedp.Do(s.tab,
		chromedp.Click(chromedp.CSS(`label[for="group-toggle-env.db"]`)),
		chromedp.WaitVisible(chromedp.CSS(member)),
		chromedp.Reload(),
		chromedp.WaitVisible(chromedp.CSS(`#steps`)),
		chromedp.WaitNotVisible(chromedp.CSS(member)),
	))
}

// TestStepLogsGrowWithoutAReload proves a rerun's log lines are appended to
// the step's log panel over SSE: the page is never reloaded.
func (s *ConsoleBrowserSuite) TestStepLogsGrowWithoutAReload() {
	lines := func() int {
		n, err := chromedp.Run(s.tab, chromedp.Evaluate[int](`document.getElementById('log-env.web').children.length`))
		s.Require().NoError(err)
		return n
	}
	s.Require().NoError(chromedp.Do(s.tab, chromedp.WaitReady(chromedp.CSS(`[id="step-env.web"].state-ready`))))
	_, err := chromedp.Run(s.tab, chromedp.Evaluate[bool](`window.sameDocument = true`))
	s.Require().NoError(err)
	before := lines()

	s.hoverWebRow()
	s.Require().NoError(chromedp.Do(s.tab,
		chromedp.WaitVisible(chromedp.CSS(`[id="step-env.web"] .split-btn`)),
		chromedp.Click(chromedp.CSS(`[id="step-env.web"] .split-btn`)),
	))
	s.Require().Eventually(func() bool { return lines() > before }, defaultTimeout, 100*time.Millisecond,
		"the rerun's log lines must reach the open page")

	same, err := chromedp.Run(s.tab, chromedp.Evaluate[bool](`window.sameDocument === true`))
	s.Require().NoError(err)
	s.True(same, "the page must not have reloaded")
	s.Require().NoError(chromedp.Do(s.tab, chromedp.WaitReady(chromedp.CSS(`[id="step-env.web"].state-ready`))))
}

// hoverWebRow moves the mouse to the center of the web step's sidebar row,
// the way a user reveals its rerun controls.
func (s *ConsoleBrowserSuite) hoverWebRow() {
	xy, err := chromedp.Run(s.tab, chromedp.Evaluate[[]float64](
		`(() => { const r = document.getElementById('step-env.web').getBoundingClientRect(); return [r.x + r.width / 2, r.y + r.height / 2]; })()`))
	s.Require().NoError(err)
	s.Require().Len(xy, 2)
	s.Require().NoError(chromedp.Do(s.tab, chromedp.MouseEvent(chromedp.MouseMoved, xy[0], xy[1])))
}

// TestRerunButtonCyclesTheStep proves the sidebar's rerun button posts the
// rerun, and the step's row follows it through to ready over SSE with no
// page reload.
func (s *ConsoleBrowserSuite) TestRerunButtonCyclesTheStep() {
	const record = `const cls = () => { const el = document.getElementById('step-env.web'); return el ? el.className : ''; };
		window.webStates = [cls()];
		new MutationObserver(() => {
			const c = cls();
			if (window.webStates[window.webStates.length - 1] !== c) window.webStates.push(c);
		}).observe(document.getElementById('steps'), {subtree: true, childList: true, attributes: true});
		true`
	_, err := chromedp.Run(s.tab, chromedp.Evaluate[bool](record))
	s.Require().NoError(err)

	s.hoverWebRow()
	s.Require().NoError(chromedp.Do(s.tab,
		chromedp.WaitVisible(chromedp.CSS(`[id="step-env.web"] .split-btn`)),
		chromedp.Click(chromedp.CSS(`[id="step-env.web"] .split-btn`)),
	))
	s.Require().Eventually(func() bool {
		states, err := chromedp.Run(s.tab, chromedp.Evaluate[string](`window.webStates.join('|')`))
		if err != nil {
			return false
		}
		seen := strings.Split(states, "|")
		left := slices.ContainsFunc(seen, func(c string) bool { return !strings.Contains(c, "state-ready") })
		return left && strings.Contains(seen[len(seen)-1], "state-ready")
	}, defaultTimeout, 100*time.Millisecond, "the row must leave ready and return to it, over SSE")
}

// TestOpenFlagLaunchesTheBrowserOnTheConsole proves "run --open" starts the
// OS opener on the console's own address. A fake opener on PATH records its
// argument, so no real browser launches.
func (s *ConsoleSuite) TestOpenFlagLaunchesTheBrowserOnTheConsole() {
	shim := s.T().TempDir()
	recorded := filepath.Join(shim, "opened.txt")
	script := "#!/bin/sh\nprintf '%s' \"$1\" > " + strconv.Quote(recorded) + "\n"
	for _, name := range []string{"open", "xdg-open"} {
		s.Require().NoError(os.WriteFile(filepath.Join(shim, name), []byte(script), 0o755))
	}

	dir := s.T().TempDir()
	s.writeCUE(dir, proxyBlock(s.T())+fmt.Sprintf(groupsCUE, s.name("kevin-e2e-console-open"), strconv.Quote(s.echoPluginBin())))
	p := s.startKevinWithEnv(dir, []string{"PATH=" + shim + string(os.PathListSeparator) + os.Getenv("PATH")},
		"-C", dir, "run", "--open")
	s.waitFor(p, stepLine("hold", "up"), defaultTimeout)

	var consoleAddr string
	for _, row := range addrRE.FindAllStringSubmatch(p.buf.String(), -1) {
		if row[1] == "console" {
			consoleAddr = row[2]
		}
	}
	s.Require().NotEmpty(consoleAddr)
	s.Require().Eventually(func() bool {
		got, err := os.ReadFile(recorded)
		return err == nil && strings.TrimSuffix(string(got), "/") == "http://"+consoleAddr
	}, 10*time.Second, 100*time.Millisecond, "the opener must be given the console address %q", consoleAddr)
}
