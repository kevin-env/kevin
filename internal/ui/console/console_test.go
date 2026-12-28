package console

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/run/api"
	"github.com/kevin-env/kevin/internal/run/session"
	"github.com/kevin-env/kevin/internal/version"
)

func TestSSEMessage(t *testing.T) {
	t.Run("gives every line its own data field", func(t *testing.T) {
		// A raw newline inside a data field ends the event. Every line must
		// carry its own prefix, or the browser sees a truncated fragment.
		got := string(sseMessage("<div>\n  <span>hi</span>\n</div>"))

		assert.Equal(t, "data: <div>\ndata:   <span>hi</span>\ndata: </div>\n\n", got)
	})

	t.Run("ends with a blank line", func(t *testing.T) {
		got := string(sseMessage("one line"))

		assert.Equal(t, "data: one line\n\n", got)
		assert.True(t, strings.HasSuffix(got, "\n\n"), "an event ends on a blank line")
	})
}

func TestStatusClass(t *testing.T) {
	tests := []struct {
		status int
		want   string
	}{
		{status: 0, want: "status-0"},
		{status: 200, want: "status-2"},
		{status: 301, want: "status-3"},
		{status: 404, want: "status-4"},
		{status: 500, want: "status-5"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			assert.Equal(t, tt.want, statusClass(tt.status))
		})
	}
}

func TestRoutedClass(t *testing.T) {
	assert.Equal(t, "routed", routedClass(true))
	assert.Equal(t, "direct", routedClass(false))
}

func TestPage(t *testing.T) {
	t.Run("renders every region and the connection", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.SetProxyAddr("127.0.0.1:8080")
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "web"})
		store.SetStep(envID("web"), session.Ready, "")
		store.AddStepDetail(envID("web"), session.Detail{Value: "web.kevin.test", Href: "https://web.kevin.test"})
		store.Log(envID("web"), "stdout", "hello")
		store.Record(session.Request{Method: "GET", Host: "web.kevin.test", Path: "/", Status: 200, Routed: true})

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		require.Equal(t, 200, rec.Code)
		body := rec.Body.String()

		assert.Contains(t, body, `hx-sse:connect="/events"`, "the page must open the stream")
		assert.Contains(t, body, `id="steps"`)
		assert.Contains(t, body, `id="log-all"`)
		assert.Contains(t, body, `id="log-env.web"`, "a step gets its own log panel")
		assert.Contains(t, body, `id="traffic"`)
		assert.Contains(t, body, `id="cards"`)
		assert.Contains(t, body, `<li id="step-env.web"`)
		assert.Contains(t, body, `id="card-env.web"`)
		assert.Contains(t, body, "web.kevin.test")
		assert.Contains(t, body, "hello")
		assert.Contains(t, body, "/static/htmx.min.js")
		assert.Contains(t, body, "demo")
	})

	t.Run("gives a running step's progress bar a stable id, hidden until an estimate exists", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "web"})
		store.SetStep(envID("web"), session.Running, "")

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		assert.Contains(t, body, `id="bar-env.web"`,
			"the bar must exist before the first progress tick, since a later tick only patches it, never creates it")
		assert.Contains(t, body, `class="bar bar-hidden"`, "no estimate yet, so the bar stays hidden rather than showing 0%")
	})

	t.Run("emits the running-step pulse animation", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		assert.Contains(t, body, "step-pulse", "a running step's state dot must carry the pulse animation")
	})

	t.Run("a sensitive detail is masked but stays copyable", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "db"})
		store.SetStep(envID("db"), session.Ready, "")
		store.AddStepDetail(envID("db"), session.Detail{
			Label: "admin password", Value: "hunter2", Href: "https://admin.kevin.test", Copyable: true, Sensitive: true,
		})

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		require.Equal(t, 200, rec.Code)
		body := rec.Body.String()

		assert.Contains(t, body, "admin password", "the label is not secret and still shows")
		assert.Contains(t, body, `data-copy="hunter2"`, "the copy button still carries the real value, so copy-to-clipboard keeps working")
		assert.NotContains(t, body, "https://admin.kevin.test", "a sensitive detail must not render as a link")
		assert.NotContains(t, body, `title="hunter2"`, "a sensitive value must not leak into a tooltip")
		assert.NotContains(t, body, ">hunter2<", "a sensitive value must not render as visible text")
	})

	t.Run("a cross-scope need gets a badge", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "a"})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "b", Needs: []config.Need{{Step: "a"}, {Setup: true, Step: "cluster"}}})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "p", Kind: "probe", Needs: []config.Need{{Setup: true, Step: "cluster"}}, Compact: true})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "g", Kind: "group", Needs: []config.Need{{Setup: true, Step: "cluster"}}, IsGroup: true})

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		assert.NotContains(t, body, "setup.cluster", "the badge names the setup step by its own name, not its DAG name")
		assert.Equal(t, 3, strings.Count(body, `class="badge-cross-scope" title="reads setup: cluster"`),
			"a full step, a compact step, and a group must each get one badge naming the setup step they read")
	})

	t.Run("a group nests its members, collapsed by default", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "db", Kind: "group", Needs: []config.Need{{Step: "net"}}, IsGroup: true})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "db.primary", Provider: "echo", Group: "db"})

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		assert.Contains(t, body, `<li id="step-env.db" class="group"`, "the group gets its own collapsible row")
		assert.Contains(t, body, `id="group-header-env.db"`)
		assert.Contains(t, body, `<li id="step-env.db.primary"`, "a member nests inside its group's row")
		assert.Contains(t, body, `<input type="checkbox" id="group-toggle-env.db" class="group-toggle">`,
			"collapsed by default: the toggle carries no checked attribute")
		assert.Equal(t, 1, strings.Count(body, `id="step-env.db.primary"`), "a member never appears a second time at the top level")
		assert.NotContains(t, body, `id="detail-env.db"`, "a group's own row has no plugin behind it, so it gets no detail dialog")
		assert.Contains(t, body, `id="detail-env.db.primary"`, "a group member is a real step and still gets its own detail dialog")
	})

	t.Run("a denied request renders differently from an allowed one", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.Record(session.Request{Method: "GET", Host: "api.kevin.test", Path: "/", Status: 200, Routed: true})
		store.Record(session.Request{Method: "GET", Host: "evil.test", Path: "/", Status: 403, Denied: true})

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		require.Equal(t, 200, rec.Code)
		body := rec.Body.String()

		assert.Contains(t, body, `class="status-2 routed"`,
			"an allowed request must not carry the denied class")
		assert.Contains(t, body, `class="status-4 direct denied"`,
			"a denied request must carry its own class so the row stands out")
	})

	t.Run("shows setup guidance targeted at the requesting browser", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.SetProxyAddr("127.0.0.1:8080")

		tests := []struct {
			name string
			ua   string
			want string
		}{
			{
				name: "Firefox",
				ua:   "Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:128.0) Gecko/20100101 Firefox/128.0",
				want: "Firefox keeps its own proxy settings",
			},
			{
				name: "Chrome",
				ua:   "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36",
				want: "Chrome follows the OS's network proxy settings",
			},
			{
				name: "Safari",
				ua:   "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Safari/605.1.15",
				want: "Safari follows macOS's network proxy settings",
			},
			{
				name: "unknown",
				ua:   "curl/8.7.1",
				want: "Point your browser's proxy settings",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				req := httptest.NewRequestWithContext(t.Context(), "GET", "/", nil)
				req.Header.Set("User-Agent", tt.ua)

				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, req)

				body := rec.Body.String()
				assert.Contains(t, body, "127.0.0.1:8080/proxy.pac", "the PAC URL is always shown")
				assert.Contains(t, body, "export HTTP_PROXY=http://127.0.0.1:8080", "the shell export line is always shown")
				assert.Contains(t, body, tt.want)
			})
		}
	})

	t.Run("static assets are embedded", func(t *testing.T) {
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: session.NewStore()})

		for _, name := range []string{"htmx.min.js", "hx-sse.min.js", "logo.svg"} {
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/static/"+name, nil))

			assert.Equal(t, 200, rec.Code, "%s must ship in the binary", name)
			assert.NotEmpty(t, rec.Body.Bytes())
		}
	})
}

func TestStepDetailDialog(t *testing.T) {
	t.Run("a step gets a detail dialog with its details, inputs, and outputs", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "db"})
		store.SetStep(envID("db"), session.Ready, "")
		store.AddStepDetail(envID("db"), session.Detail{Label: "address", Value: "localhost:55432"})
		store.SetStepInputs(envID("db"), []session.Detail{{Label: "image", Value: "postgres:16"}})
		store.SetStepOutputs(envID("db"), []session.Detail{{Label: "endpoint", Value: "localhost:55432"}})

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		assert.Contains(t, body, `<dialog id="detail-env.db"`)
		assert.Contains(t, body, `data-step="env.db"`, "the sidebar row and card header must carry the step name openDetail() reads")
		assert.Contains(t, body, ">address<")
		assert.Contains(t, body, ">image<", "the Inputs tab must show the step's resolved with fields")
		assert.Contains(t, body, ">endpoint<", "the Outputs tab must show the step's published outputs")
	})

	t.Run("a sensitive input or output is masked", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "db"})
		store.SetStepInputs(envID("db"), []session.Detail{{Label: "password", Value: "hunter2", Sensitive: true}})
		store.SetStepOutputs(envID("db"), []session.Detail{{Label: "dsn", Value: "postgres://x:hunter2@db", Sensitive: true}})

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		assert.Contains(t, body, "password", "the label is not secret and still shows")
		assert.Contains(t, body, "dsn")
		assert.NotContains(t, body, "hunter2", "a sensitive input's value must not leak into the page")
		assert.NotContains(t, body, "postgres://x:hunter2@db", "a sensitive output's value must not leak into the page")
	})
}

func TestStepItem(t *testing.T) {
	t.Run("a step is one row: state dot, kind mark, name, state text", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "web", Kind: "resource", Provider: "acme"})
		store.SetStep(envID("web"), session.Ready, "")

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		sidebarItem := body[strings.Index(body, `<li id="step-env.web"`):strings.Index(body, `</li>`)]
		assert.Contains(t, sidebarItem, `class="row state-ready"`)
		assert.Contains(t, sidebarItem, `class="state-dot"`)
		kind := strings.Index(sidebarItem, `class="kind-mark kind-resource" title="resource"`)
		name := strings.Index(sidebarItem, `class="name"`)
		require.NotEqual(t, -1, kind)
		assert.Less(t, kind, name, "the kind mark comes before the name, so a long name never cuts it off")
		plugin := strings.Index(sidebarItem, "plugin-icon")
		require.NotEqual(t, -1, plugin)
		assert.Less(t, plugin, name, "the plugin icon comes before the name")
		assert.Contains(t, sidebarItem, `class="status-text"`)
		assert.NotContains(t, sidebarItem, `class="pill`,
			"the sidebar uses plain text for state - the Services tab's own card still uses .pill")
	})

	t.Run("a step with no plugin icon keeps an empty slot", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "web", Provider: "builtin"})

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		item := body[strings.Index(body, `<li id="step-env.web"`):strings.Index(body, `</li>`)]
		slot := strings.Index(item, `class="plugin-slot"`)
		require.NotEqual(t, -1, slot, "without it the name shifts into the plugin column")
		assert.Less(t, slot, strings.Index(item, `class="name"`))
		assert.NotContains(t, item, "plugin-icon")
	})
}

func TestGraph(t *testing.T) {
	store := session.NewStore()
	s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
	store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "db", Label: "Database", Kind: "group", IsGroup: true})
	store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "db.primary", Label: "Primary", Group: "db"})
	store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "web", Kind: "resource", Provider: "builtin", Needs: []config.Need{{Step: "db"}}})
	store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "cache", Provider: "acme", Icon: []byte("\x89PNG\r\n\x1a\n")})
	get := func(t *testing.T, target string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", target, nil))
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Body.String()
	}

	t.Run("the page has a Graph tab with groups collapsed", func(t *testing.T) {
		body := get(t, "/")
		assert.Contains(t, body, `<label for="tab-graph">Graph</label>`)
		_, graph, found := strings.Cut(body, `<div id="graph"`)
		require.True(t, found)
		assert.Contains(t, graph, `data-group="env.db" onclick="toggleGraphGroup(this)"`)
		assert.NotContains(t, graph, `data-step="env.db.primary"`, "a collapsed group's member gets no box of its own")
		assert.Contains(t, graph, `class="graph-kind kind-resource"`, "a step's kind shows as its icon")
		assert.NotContains(t, graph, ">resource<", "the icon stands in for the kind's name")
	})

	t.Run("a plugin's icon sits before its box's label, builtin gets none", func(t *testing.T) {
		body := get(t, "/graph")
		_, cache, found := strings.Cut(body, `data-step="env.cache"`)
		require.True(t, found)
		cache, _, _ = strings.Cut(cache, "</g>")
		assert.Contains(t, cache, `<image class="graph-plugin" href="data:image/png;base64,`)
		assert.Contains(t, cache, `x="12" y="6"`, "with no kind icon, the plugin icon takes the first slot")
		assert.Contains(t, cache, `<text class="graph-name" x="30"`)
		assert.Contains(t, cache, "<title>acme</title>")

		_, web, found := strings.Cut(body, `data-step="env.web"`)
		require.True(t, found)
		web, _, _ = strings.Cut(web, "</g>")
		assert.NotContains(t, web, "graph-plugin")
	})

	t.Run("a long label wraps to two lines and widens its box", func(t *testing.T) {
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "long", Label: strings.Repeat("n", 80), Provider: "builtin"})

		_, long, found := strings.Cut(get(t, "/graph"), `data-step="env.long"`)
		require.True(t, found)
		long, _, _ = strings.Cut(long, "</g>")
		assert.Contains(t, long, `<rect class="graph-box" width="308"`)
		assert.Contains(t, long, `<text class="graph-state" x="300"`)
		assert.Contains(t, long, `y="17">`+strings.Repeat("n", 40)+"</text>")
		assert.Contains(t, long, `y="31">`+strings.Repeat("n", 40)+"</text>")
	})

	t.Run("open expands the named groups", func(t *testing.T) {
		body := get(t, "/graph?open=env.db")
		assert.Contains(t, body, `data-step="env.db.primary" onclick="openDetail(this)"`)
		assert.Contains(t, body, `class="graph-collapse" data-group="env.db"`)
		assert.Contains(t, body, "<span>Database</span>")
	})

	t.Run("an unknown name in open is ignored", func(t *testing.T) {
		body := get(t, "/graph?open=nope,,env.db")
		assert.Contains(t, body, `data-step="env.db.primary"`)
		assert.NotContains(t, body, `data-group="nope"`)
	})
}

func TestRerunActions(t *testing.T) {
	t.Run("a ready step gets a split button with a cascade menu", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "web"})
		store.SetStep(envID("web"), session.Ready, "")

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		assert.Contains(t, body, `id="rerun-menu-env.web" class="rerun-menu-toggle"`)
		assert.Contains(t, body, `class="rerun-menu"`)
		assert.Contains(t, body, "+ idempotent deps", "the cascade option lives in the menu, not a second visible button")
	})

	t.Run("a failed step gets one inline cascade button, no menu", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "web"})
		store.SetStep(envID("web"), session.Failed, "boom")

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		assert.Contains(t, body, `class="rerun-failed"`)
		assert.Contains(t, body, `hx-vals="{&#34;cascade&#34;:&#34;true&#34;}"`, "a failed step's only rerun always cascades")
		assert.NotContains(t, body, "rerun-menu-env.web", "a failed step has nothing of its own to choose between, so no caret")
	})
}

func TestLogsPanel(t *testing.T) {
	t.Run("lists steps as a vertical list, marking a running one", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "web"})
		store.SetStep(envID("web"), session.Ready, "")
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "db"})
		store.SetStep(envID("db"), session.Running, "")

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		assert.Contains(t, body, `class="log-steps"`)
		assert.Contains(t, body, `class="log-panels"`)
		webIdx := strings.Index(body, `for="logtab-env.web"`)
		dbIdx := strings.Index(body, `for="logtab-env.db"`)
		require.GreaterOrEqual(t, webIdx, 0)
		require.GreaterOrEqual(t, dbIdx, 0)
		assert.NotContains(t, body[webIdx:dbIdx], "log-live-dot", "a ready step's log label carries no live-stream dot")
		assert.Contains(t, body[dbIdx:], "log-live-dot", "a running step's log label marks that it's still streaming")
	})
}

func TestHeader(t *testing.T) {
	t.Run("names the project beside copyable address chips, apart from the brand heading", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.SetProxyAddr("127.0.0.1:8080")

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		assert.Contains(t, body, `<h1>kevin</h1>`)
		assert.Contains(t, body, `<span class="proj">demo</span>`)
		assert.Contains(t, body, `<a class="logo" href="https://kevin-env.dev/"`)
		assert.Contains(t, body, `<img src="/static/logo.svg"`)
		assert.Contains(t, body, `data-copy="127.0.0.1:8080"`, "the proxy chip stays copyable")
		assert.Equal(t, 3, strings.Count(body, `class="chip"`), "proxy, mcp, and network each get one chip")
	})

	t.Run("shows the version being served in a footer", func(t *testing.T) {
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: session.NewStore()})

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		assert.Contains(t, rec.Body.String(), "<footer>kevin "+version.Full()+"</footer>")
	})

	t.Run("links the favicon and draws a brand focus ring", func(t *testing.T) {
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: session.NewStore()})

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		assert.Contains(t, body, `<link rel="icon" href="/static/logo.svg"`)
		assert.Contains(t, body, ":focus-visible { outline: 2px solid var(--brand)")
	})

	t.Run("draws every copy button and the banner with SVG icons", func(t *testing.T) {
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: session.NewStore()})

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		buttons := strings.Count(body, `class="copy-btn"`)
		require.Positive(t, buttons)
		assert.Equal(t, buttons, strings.Count(body, `class="icon-check"`), "each copy button carries its confirmation icon")
		assert.Equal(t, buttons, strings.Count(body, `<span class="sr-only" role="status"></span>`), "each copy button has a status span the script fills in")
		assert.Contains(t, body, `class="icon-warn"`)
		assert.NotContains(t, body, "⧉")
		assert.NotContains(t, body, "⚠")
		assert.NotContains(t, body, `aria-label="copy"`, "a copy button names what it copies")
	})
}

func TestServicesTab(t *testing.T) {
	t.Run("carries an empty-state hint, shown only while no card is exposed", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "web"})
		store.SetStep(envID("web"), session.Ready, "")

		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		body := rec.Body.String()
		assert.Contains(t, body, `<p class="empty">`,
			"the hint always renders - :not(:has(.card.exposed)) in CSS decides whether it shows, no OOB update touches it")
	})
}

func TestEvents(t *testing.T) {
	t.Run("sends a snapshot at once", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "web"})
		store.SetStep(envID("web"), session.Ready, "")
		store.Log(envID("web"), "stdout", "already here")

		frame := readFrame(t, s)

		// A browser that reconnects would otherwise hold stale rows until the
		// next change, which may never come.
		assert.Contains(t, frame, `<li id="step-env.web"`)
		assert.Contains(t, frame, "already here")
		assert.Contains(t, frame, `hx-target="#log-all"`)
		assert.Contains(t, frame, `hx-target="[id=&#34;log-env.web&#34;]"`, "a step's own panel is also repainted")
		assert.Contains(t, frame, `hx-target="#traffic"`)
	})

	t.Run("streams a later change", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		rec := &syncRecorder{}
		req := httptest.NewRequestWithContext(ctx, "GET", "/events", nil)

		done := make(chan struct{})
		go func() {
			defer close(done)
			s.Handler().ServeHTTP(rec, req)
		}()

		// Wait for the subscription, then change something.
		require.Eventually(t, func() bool {
			s.clientsMu.Lock()
			defer s.clientsMu.Unlock()
			return len(s.clients) == 1
		}, time.Second, 5*time.Millisecond)

		store.SetStep(envID("api"), session.Running, "")
		store.Record(session.Request{Method: "GET", Host: "api.test", Path: "/x", Status: 201, Routed: true})

		require.Eventually(t, func() bool {
			return strings.Contains(rec.String(), "step-env.api") &&
				strings.Contains(rec.String(), "201")
		}, 2*time.Second, 10*time.Millisecond)

		cancel()
		<-done

		body := rec.String()
		assert.Contains(t, body, `hx-swap-oob="true"`, "a step row replaces itself out of band")
		assert.Contains(t, body, `hx-swap="afterbegin"`, "a request goes to the top of the table")
	})

	t.Run("a group's state change swaps only its header, not the whole row", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "db", Kind: "group", IsGroup: true})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		rec := &syncRecorder{}
		req := httptest.NewRequestWithContext(ctx, "GET", "/events", nil)

		done := make(chan struct{})
		go func() {
			defer close(done)
			s.Handler().ServeHTTP(rec, req)
		}()

		require.Eventually(t, func() bool {
			s.clientsMu.Lock()
			defer s.clientsMu.Unlock()
			return len(s.clients) == 1
		}, time.Second, 5*time.Millisecond)

		store.SetStep(envID("db"), session.Ready, "")

		require.Eventually(t, func() bool {
			return strings.Contains(rec.String(), "group-header-env.db")
		}, 2*time.Second, 10*time.Millisecond)

		cancel()
		<-done

		body := rec.String()
		assert.Contains(t, body, `id="group-header-env.db" hx-swap-oob="true"`,
			"only the header swaps, so an already-expanded group's checkbox is never replaced")
		assert.NotContains(t, body, `<li id="step-env.db"`,
			"the group's outer row must never be replaced whole - that would reset its expand/collapse state")
	})

	t.Run("a progress tick patches only the bar, not the whole row", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "web"})
		store.SetStep(envID("web"), session.Running, "")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		rec := &syncRecorder{}
		req := httptest.NewRequestWithContext(ctx, "GET", "/events", nil)

		done := make(chan struct{})
		go func() {
			defer close(done)
			s.Handler().ServeHTTP(rec, req)
		}()

		require.Eventually(t, func() bool {
			s.clientsMu.Lock()
			defer s.clientsMu.Unlock()
			return len(s.clients) == 1
		}, time.Second, 5*time.Millisecond)

		require.Eventually(t, func() bool {
			return strings.Contains(rec.String(), `<li id="step-env.web"`)
		}, time.Second, 5*time.Millisecond, "the opening snapshot lands first")

		before := len(rec.String())
		store.SetStepProgress(envID("web"), 0.5)

		require.Eventually(t, func() bool {
			return strings.Contains(rec.String()[before:], `id="bar-env.web"`)
		}, 2*time.Second, 10*time.Millisecond)

		cancel()
		<-done

		tick := rec.String()[before:]
		assert.Contains(t, tick, `hx-target="[id=&#34;bar-env.web&#34;]"`, "a progress tick targets just the bar")
		assert.NotContains(t, tick, `<li id="step-env.web"`,
			"the step's own row must never be replaced by a progress tick - that would defeat any CSS animation running on it")
	})

	t.Run("a log line routes to both the all panel and the step's own panel", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		rec := &syncRecorder{}
		req := httptest.NewRequestWithContext(ctx, "GET", "/events", nil)

		done := make(chan struct{})
		go func() {
			defer close(done)
			s.Handler().ServeHTTP(rec, req)
		}()

		require.Eventually(t, func() bool {
			s.clientsMu.Lock()
			defer s.clientsMu.Unlock()
			return len(s.clients) == 1
		}, time.Second, 5*time.Millisecond)

		store.Log(envID("web"), "stdout", "building the image")

		require.Eventually(t, func() bool {
			return strings.Contains(rec.String(), "building the image")
		}, 2*time.Second, 10*time.Millisecond)

		cancel()
		<-done

		body := rec.String()
		assert.Contains(t, body, `hx-target="#log-all"`, "the line reaches the All panel")
		assert.Contains(t, body, `hx-target="[id=&#34;log-env.web&#34;]"`, "the same line also reaches the step's own panel")
	})

	t.Run("publish drops a client that falls behind", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Network: "kevin-demo", Store: store})
		ch := s.subscribe()

		// Fill the buffer and then some. The supervisor must never block on a
		// browser that stopped reading.
		for range clientBuffer + 10 {
			store.SetStep(envID("web"), session.Running, "")
		}

		s.clientsMu.Lock()
		remaining := len(s.clients)
		s.clientsMu.Unlock()

		assert.Equal(t, 0, remaining, "a client that cannot keep up is dropped")

		// The channel is closed, thus a reader sees the end rather than a hang.
		require.Eventually(t, func() bool {
			for range ch {
				continue
			}
			return true
		}, time.Second, 10*time.Millisecond)
	})
}

// readFrame opens the stream, reads the first event, and closes it.
func readFrame(t *testing.T, s *Server) string {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	rec := &syncRecorder{}
	req := httptest.NewRequestWithContext(ctx, "GET", "/events", nil)

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Handler().ServeHTTP(rec, req)
	}()

	require.Eventually(t, func() bool {
		return strings.Contains(rec.String(), "data: ")
	}, 2*time.Second, 10*time.Millisecond)

	cancel()
	<-done

	// Strip the data prefixes, which is what the browser does.
	var b strings.Builder
	scanner := bufio.NewScanner(strings.NewReader(rec.String()))
	for scanner.Scan() {
		b.WriteString(strings.TrimPrefix(scanner.Text(), "data: "))
	}
	return b.String()
}

// syncRecorder collects a streaming response. httptest.ResponseRecorder is not
// safe for concurrent use, and a test of a stream reads while the handler
// writes.
type syncRecorder struct {
	mu     sync.Mutex
	buf    strings.Builder
	header http.Header
}

func (r *syncRecorder) Header() http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.header == nil {
		r.header = http.Header{}
	}
	return r.header
}

func (r *syncRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}

func (r *syncRecorder) WriteHeader(int) {}

func (r *syncRecorder) Flush() {}

func (r *syncRecorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

func TestIconDataURI(t *testing.T) {
	assert.Empty(t, iconDataURI(nil))
	assert.Equal(t, "data:image/png;base64,cG5n", iconDataURI([]byte("png")))
}

func TestRerun(t *testing.T) {
	post := func(s *Server, target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, target, nil))
		return rec
	}
	withRerun := func(fn func(context.Context, api.RerunRequest) (api.RerunResult, error)) *Server {
		return New(Config{Project: "demo", Store: session.NewStore(), Rerun: fn})
	}

	t.Run("is unavailable without a rerun func", func(t *testing.T) {
		s := New(Config{Project: "demo", Store: session.NewStore()})

		assert.Equal(t, http.StatusServiceUnavailable, post(s, "/steps/web/rerun").Code)
	})

	t.Run("passes the step and the cascade flag to the rerun func", func(t *testing.T) {
		var got api.RerunRequest
		s := withRerun(func(_ context.Context, req api.RerunRequest) (api.RerunResult, error) {
			got = req
			return api.RerunResult{}, nil
		})

		rec := post(s, "/steps/web/rerun?cascade=true")

		assert.Equal(t, http.StatusAccepted, rec.Code)
		assert.Equal(t, api.RerunRequest{Step: "web", Cascade: true}, got)
	})

	t.Run("reports shutdown", func(t *testing.T) {
		s := withRerun(func(context.Context, api.RerunRequest) (api.RerunResult, error) {
			return api.RerunResult{}, session.ErrShuttingDown
		})

		assert.Equal(t, http.StatusServiceUnavailable, post(s, "/steps/web/rerun").Code)
	})

	t.Run("reports a step that is already running", func(t *testing.T) {
		s := withRerun(func(context.Context, api.RerunRequest) (api.RerunResult, error) {
			return api.RerunResult{}, session.ErrStepBusy
		})

		assert.Equal(t, http.StatusConflict, post(s, "/steps/web/rerun").Code)
	})

	t.Run("reports a dependency without outputs", func(t *testing.T) {
		s := withRerun(func(context.Context, api.RerunRequest) (api.RerunResult, error) {
			return api.RerunResult{}, session.ErrMissingDependency
		})

		assert.Equal(t, http.StatusConflict, post(s, "/steps/web/rerun").Code)
	})

	t.Run("reports a step that does not exist", func(t *testing.T) {
		s := withRerun(func(context.Context, api.RerunRequest) (api.RerunResult, error) {
			return api.RerunResult{}, session.ErrUnknownStep
		})

		assert.Equal(t, http.StatusNotFound, post(s, "/steps/nope/rerun").Code)
	})

	t.Run("accepts a rerun that failed, since the stream already reported it", func(t *testing.T) {
		s := withRerun(func(context.Context, api.RerunRequest) (api.RerunResult, error) {
			return api.RerunResult{}, errors.New("boom")
		})

		assert.Equal(t, http.StatusAccepted, post(s, "/steps/web/rerun").Code)
	})
}

// failingWriter accepts failAfter writes, then fails every later one.
type failingWriter struct {
	*httptest.ResponseRecorder

	failAfter int
	writes    int
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.writes >= f.failAfter {
		return 0, errors.New("connection closed")
	}
	f.writes++
	return f.ResponseRecorder.Write(p)
}

// plainWriter is a ResponseWriter that cannot flush.
type plainWriter struct {
	header http.Header
	code   int
}

func (p *plainWriter) Header() http.Header         { return p.header }
func (p *plainWriter) Write(b []byte) (int, error) { return len(b), nil }
func (p *plainWriter) WriteHeader(code int)        { p.code = code }

func TestEventsWriteFailures(t *testing.T) {
	t.Run("is unavailable when the writer cannot flush", func(t *testing.T) {
		s := New(Config{Project: "demo", Store: session.NewStore()})
		w := &plainWriter{header: http.Header{}}

		s.events(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/events", nil))

		assert.Equal(t, http.StatusInternalServerError, w.code)
	})

	t.Run("stops when the opening snapshot cannot be written", func(t *testing.T) {
		s := New(Config{Project: "demo", Store: session.NewStore()})
		w := &failingWriter{ResponseRecorder: httptest.NewRecorder(), failAfter: 0}

		s.events(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/events", nil))

		assert.Zero(t, w.writes)
	})

	t.Run("stops when a later event cannot be written", func(t *testing.T) {
		store := session.NewStore()
		s := New(Config{Project: "demo", Store: store})
		store.AddStep(session.Step{Scope: config.ScopeEnv, Name: "web"})
		w := &failingWriter{ResponseRecorder: httptest.NewRecorder(), failAfter: 1}

		done := make(chan struct{})
		go func() {
			defer close(done)
			s.events(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/events", nil))
		}()
		require.Eventually(t, func() bool {
			s.clientsMu.Lock()
			defer s.clientsMu.Unlock()
			return len(s.clients) == 1
		}, time.Second, 5*time.Millisecond)

		store.SetStep(envID("web"), session.Ready, "")

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("the handler kept running after a failed write")
		}
	})
}

func TestPageWriteFailure(t *testing.T) {
	t.Run("a broken connection does not fail the handler", func(t *testing.T) {
		s := New(Config{Project: "demo", Store: session.NewStore()})
		w := &failingWriter{ResponseRecorder: httptest.NewRecorder(), failAfter: 0}

		s.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))

		assert.Zero(t, w.writes)
	})
}

func TestRender(t *testing.T) {
	t.Run("a component that fails renders nothing", func(t *testing.T) {
		failing := templ.ComponentFunc(func(context.Context, io.Writer) error { return errors.New("boom") })

		assert.Nil(t, render(failing))
	})

	t.Run("publish skips a component that fails", func(t *testing.T) {
		s := New(Config{Project: "demo", Store: session.NewStore()})
		ch := s.subscribe()
		failing := templ.ComponentFunc(func(context.Context, io.Writer) error { return errors.New("boom") })

		s.publish(failing)

		assert.Empty(t, ch)
	})
}

// envID is the identity of the env step name.
func envID(name string) config.StepID {
	return config.StepID{Scope: config.ScopeEnv, Name: name}
}
