package console

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/run/session"
)

func TestLayoutGraph(t *testing.T) {
	t.Run("rows follow the longest chain of needs", func(t *testing.T) {
		g := layoutGraph(diamond(), nil)

		row := func(name string) int { return (node(t, g, name).Y - graphPad) / (graphNodeH + graphRowGap) }
		assert.Equal(t, 0, row("a"))
		assert.Equal(t, 1, row("b"))
		assert.Equal(t, 1, row("c"), "b and c both need only a, so they share a row")
		assert.Equal(t, 2, row("d"))
		assert.Equal(t, 3, row("e"), "e needs a and d, so it sits below d, not below a")
	})

	t.Run("boxes in one row never overlap", func(t *testing.T) {
		g := layoutGraph(diamond(), nil)

		for i, a := range g.Nodes {
			for _, b := range g.Nodes[i+1:] {
				if a.Y != b.Y {
					continue
				}
				gap := max(a.X-(b.X+b.W), b.X-(a.X+a.W))
				assert.GreaterOrEqual(t, gap, graphColGap, "%s and %s", a.Step.Name, b.Step.Name)
			}
		}
	})

	t.Run("the drawing holds every box and edge", func(t *testing.T) {
		g := layoutGraph(diamond(), nil)

		for _, n := range g.Nodes {
			assert.GreaterOrEqual(t, n.X, graphPad)
			assert.LessOrEqual(t, n.X+n.W+graphPad, g.Width)
			assert.LessOrEqual(t, n.Y+graphNodeH+graphPad, g.Height)
		}
		for _, e := range g.Edges {
			for _, p := range pathPoints(t, e.Path) {
				assert.True(t, p[0] >= 0 && p[0] <= float64(g.Width) && p[1] >= 0 && p[1] <= float64(g.Height),
					"%s -> %s leaves the %dx%d drawing at %v", e.From, e.To, g.Width, g.Height, p)
			}
		}
	})

	t.Run("an edge that skips a row goes around the box in it", func(t *testing.T) {
		g := layoutGraph(diamond(), nil)

		b, c := node(t, g, "b"), node(t, g, "c")
		for _, p := range pathPoints(t, edge(t, g, "a", "e").Path) {
			for _, n := range []graphNode{b, c, node(t, g, "d")} {
				inside := p[0] > float64(n.X) && p[0] < float64(n.X+n.W) &&
					p[1] > float64(n.Y) && p[1] < float64(n.Y+graphNodeH)
				assert.False(t, inside, "a -> e passes through %s at %v", n.Step.Name, p)
			}
		}
	})

	t.Run("an edge runs from the bottom of its source to the top of its target", func(t *testing.T) {
		g := layoutGraph(diamond(), nil)

		a, b := node(t, g, "a"), node(t, g, "b")
		pts := pathPoints(t, edge(t, g, "a", "b").Path)
		assert.Greater(t, a.W, graphNodeW, "b's long label widens every box")
		assert.Equal(t, a.W, b.W)
		assert.Len(t, b.Lines, graphLines)
		assert.Equal(t, [2]float64{float64(a.X) + float64(a.W)/2, float64(a.Y + graphNodeH)}, pts[0])
		assert.Equal(t, [2]float64{float64(b.X) + float64(b.W)/2, float64(b.Y)}, pts[len(pts)-1])
	})

	t.Run("a collapsed group stands in for its members", func(t *testing.T) {
		g := layoutGraph(grouped(), nil)

		assert.Equal(t, []string{"net", "db", "web"}, nodeNames(g))
		assert.Equal(t, []string{"net>db", "db>web"}, edgeNames(g))
		assert.Equal(t, "env | 1/2 ready", node(t, g, "db").Sub)
		assert.Equal(t, "env", node(t, g, "net").Sub, "a plain step's second line is its scope")
		assert.Empty(t, g.Open)
	})

	t.Run("a collapsed group carries a member's own need from outside it", func(t *testing.T) {
		steps := grouped()
		steps = append(steps, session.Step{Scope: config.ScopeEnv, Name: "dns", Label: "DNS"})
		steps[3].Needs = append(steps[3].Needs, config.Need{Step: "dns"})

		g := layoutGraph(steps, nil)

		assert.Contains(t, edgeNames(g), "dns>db")
		assert.NotContains(t, nodeNames(g), "db.replica")
	})

	t.Run("an expanded group shows its members in its place", func(t *testing.T) {
		g := layoutGraph(grouped(), map[string]bool{"env.db": true})

		assert.Equal(t, []string{"net", "db.primary", "db.replica", "web"}, nodeNames(g))
		assert.ElementsMatch(t, []string{"net>db.primary", "db.primary>db.replica", "db.replica>web"}, edgeNames(g),
			"the group's own need reaches the member no sibling waits on, and a step needing the group waits on the member nothing else in it waits on")
		assert.Equal(t, "env | in Database", node(t, g, "db.primary").Sub)
		require.Len(t, g.Open, 1)
		assert.Equal(t, "db", g.Open[0].Name)
	})

	t.Run("a setup need draws an edge from the setup step, an unknown name none", func(t *testing.T) {
		g := layoutGraph([]session.Step{
			{Scope: config.ScopeSetup, Name: "cluster"},
			{Scope: config.ScopeEnv, Name: "a"},
			{Scope: config.ScopeEnv, Name: "b", Needs: []config.Need{{Step: "a"}, {Setup: true, Step: "cluster"}, {Step: "gone"}}},
		}, map[string]bool{"env.gone": true})

		assert.ElementsMatch(t, []string{"a>b", "setup.cluster>b"}, edgeNames(g))
		assert.Empty(t, g.Open, "an open name that is not a group is ignored")
	})

	t.Run("equal names in the two scopes get a box and edges each", func(t *testing.T) {
		g := layoutGraph([]session.Step{
			{Scope: config.ScopeSetup, Name: "db"},
			{Scope: config.ScopeSetup, Name: "web", Needs: []config.Need{{Step: "db"}}},
			{Scope: config.ScopeEnv, Name: "db"},
			{Scope: config.ScopeEnv, Name: "web", Needs: []config.Need{{Step: "db"}}},
		}, nil)

		require.Len(t, g.Nodes, 4)
		require.Len(t, g.Edges, 2)
		assert.Equal(t, [2]string{"setup.db", "setup.web"}, [2]string{g.Edges[0].From, g.Edges[0].To})
		assert.Equal(t, [2]string{"env.db", "env.web"}, [2]string{g.Edges[1].From, g.Edges[1].To})
	})

	t.Run("no steps is an empty drawing", func(t *testing.T) {
		g := layoutGraph(nil, nil)

		assert.Empty(t, g.Nodes)
		assert.Empty(t, g.Edges)
	})
}

// diamond is a fan-out and fan-in from a to d, plus an edge from a to e
// that skips the rows of b, c, and d.
func diamond() []session.Step {
	return []session.Step{
		{Scope: config.ScopeEnv, Name: "a", Label: "a"},
		{Scope: config.ScopeEnv, Name: "b", Label: strings.Repeat("b", 80), Needs: []config.Need{{Step: "a"}}},
		{Scope: config.ScopeEnv, Name: "c", Label: "c", Needs: []config.Need{{Step: "a"}}},
		{Scope: config.ScopeEnv, Name: "d", Label: "d", Needs: []config.Need{{Step: "b"}, {Step: "c"}}},
		{Scope: config.ScopeEnv, Name: "e", Label: "e", Needs: []config.Need{{Step: "a"}, {Step: "d"}}},
	}
}

// grouped is the shape the engine registers for a group: the group's own
// needs on its row, a member's sibling needs qualified by group name.
func grouped() []session.Step {
	return []session.Step{
		{Scope: config.ScopeEnv, Name: "net", Label: "Network", State: session.Ready},
		{Scope: config.ScopeEnv, Name: "db", Label: "Database", IsGroup: true, Needs: []config.Need{{Step: "net"}}},
		{Scope: config.ScopeEnv, Name: "db.primary", Label: "Primary", Group: "db", State: session.Ready},
		{Scope: config.ScopeEnv, Name: "db.replica", Label: "Replica", Group: "db", Needs: []config.Need{{Step: "db.primary"}}},
		{Scope: config.ScopeEnv, Name: "web", Label: "Web", Needs: []config.Need{{Step: "db"}}},
	}
}

func node(t *testing.T, g graphLayout, name string) graphNode {
	t.Helper()
	for _, n := range g.Nodes {
		if n.Step.Name == name {
			return n
		}
	}
	require.Failf(t, "no node", "%q", name)
	return graphNode{}
}

func edge(t *testing.T, g graphLayout, from, to string) graphEdge {
	t.Helper()
	for _, e := range g.Edges {
		if e.From == "env."+from && e.To == "env."+to {
			return e
		}
	}
	require.Failf(t, "no edge", "%s -> %s", from, to)
	return graphEdge{}
}

func nodeNames(g graphLayout) []string {
	out := make([]string, len(g.Nodes))
	for i, n := range g.Nodes {
		out[i] = n.Step.Name
	}
	return out
}

func edgeNames(g graphLayout) []string {
	out := make([]string, len(g.Edges))
	for i, e := range g.Edges {
		out[i] = strings.TrimPrefix(e.From, "env.") + ">" + strings.TrimPrefix(e.To, "env.")
	}
	return out
}

// pathPoints returns every coordinate pair in SVG path data, control
// points included.
func pathPoints(t *testing.T, d string) [][2]float64 {
	t.Helper()
	fields := strings.Fields(strings.NewReplacer("M", " ", "L", " ", "Q", " ").Replace(d))
	require.Zero(t, len(fields)%2, d)
	pts := make([][2]float64, 0, len(fields)/2)
	for i := 0; i < len(fields); i += 2 {
		x, err := strconv.ParseFloat(fields[i], 64)
		require.NoError(t, err)
		y, err := strconv.ParseFloat(fields[i+1], 64)
		require.NoError(t, err)
		pts = append(pts, [2]float64{x, y})
	}
	return pts
}

func TestGraphEdgeClass(t *testing.T) {
	tests := []struct {
		name     string
		from, to session.State
		want     string
	}{
		{name: "waiting", from: session.Ready, to: session.Pending, want: "graph-edge"},
		{name: "source running", from: session.Running, to: session.Pending, want: "graph-edge graph-edge-running"},
		{name: "source failed", from: session.Failed, to: session.Pending, want: "graph-edge graph-edge-blocked"},
		{name: "target skipped", from: session.Ready, to: session.Skipped, want: "graph-edge graph-edge-blocked"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, graphEdgeClass(graphEdge{FromState: tt.from, ToState: tt.to}))
		})
	}
}

func TestRoundedPath(t *testing.T) {
	t.Run("a straight line has no curve", func(t *testing.T) {
		assert.Equal(t, "M10 0 L10 100", roundedPath([][2]float64{{10, 0}, {10, 50}, {10, 100}}))
	})

	t.Run("a turn is rounded, and the radius shrinks to fit a short segment", func(t *testing.T) {
		assert.Equal(t, "M0 0 L0 15 Q0 20 5 20 L100 20", roundedPath([][2]float64{{0, 0}, {0, 20}, {100, 20}}))
		assert.Equal(t, "M0 0 L0 3 Q0 4 1 4 L1 4 Q2 4 2 5 L2 8", roundedPath([][2]float64{{0, 0}, {0, 4}, {2, 4}, {2, 8}}),
			"two turns 2 apart each get a radius of half that segment")
	})
}

func TestBoxWidth(t *testing.T) {
	long := strings.Repeat("n", 60)
	tests := []struct {
		name     string
		step     session.Step
		sub      string
		wantIcon bool
		wantX    int
		want     int
	}{
		{name: "short label", step: session.Step{Label: "db", Provider: "builtin"}, wantX: 12, want: graphNodeW},
		{name: "builtin, no kind", step: session.Step{Label: long, Provider: "builtin"}, wantX: 12, want: 236},
		{name: "builtin with a kind", step: session.Step{Label: long, Provider: "builtin", Kind: "probe"}, wantX: 30, want: 260},
		{name: "plugin with an icon", step: session.Step{Label: long, Provider: "acme", Icon: []byte("png")}, wantIcon: true, wantX: 30, want: 260},
		{name: "plugin without an icon gets the default", step: session.Step{Label: long, Provider: "acme"}, wantIcon: true, wantX: 30, want: 260},
		{name: "plugin with a kind", step: session.Step{Label: long, Provider: "acme", Kind: "resource"}, wantIcon: true, wantX: 48, want: 276},
		{name: "group", step: session.Step{Label: long, IsGroup: true}, wantX: 12, want: 236},
		{name: "long text beside the state", step: session.Step{Label: "db", IsGroup: true}, sub: strings.Repeat("s", 26), wantX: 12, want: 245},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantIcon, hasPluginIcon(tt.step))
			assert.Equal(t, tt.wantX, graphNameX(tt.step))
			assert.Equal(t, tt.want, boxWidth(tt.step, tt.sub))
		})
	}
}

func TestBoxWidthIsStable(t *testing.T) {
	steps := grouped()
	steps[2].Label = strings.Repeat("p", 80)

	closed, open := layoutGraph(steps, nil), layoutGraph(steps, map[string]bool{"env.db": true})

	assert.Equal(t, node(t, open, "net").W, node(t, closed, "net").W, "expanding a group must not resize the boxes")
}

func TestWrapLabel(t *testing.T) {
	tests := []struct {
		name  string
		label string
		want  []string
	}{
		{name: "fits", label: "database", want: []string{"database"}},
		{name: "breaks at a space and drops it", label: "seeded database", want: []string{"seeded", "database"}},
		{name: "breaks after a separator and keeps it", label: "payments-gateway", want: []string{"payments-", "gateway"}},
		{name: "breaks mid-word with nowhere better", label: "abcdefghijklm", want: []string{"abcdefghij", "klm"}},
		{name: "skips a separator that would force a third line", label: "db xxxxxxxxxxxxxxx", want: []string{"db xxxxxxx", "xxxxxxxx"}},
		{name: "more than two lines", label: "abcdefghijklmnopqrstuvwxy", want: []string{"abcdefghij", "klmnopqrst", "uvwxy"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, wrapLabel(tt.label, 10))
		})
	}
}
