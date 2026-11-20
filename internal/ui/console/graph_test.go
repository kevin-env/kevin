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
				gap := max(a.X-b.X, b.X-a.X) - graphNodeW
				assert.GreaterOrEqual(t, gap, graphColGap, "%s and %s", a.Step.Name, b.Step.Name)
			}
		}
	})

	t.Run("the drawing holds every box and edge", func(t *testing.T) {
		g := layoutGraph(diamond(), nil)

		for _, n := range g.Nodes {
			assert.GreaterOrEqual(t, n.X, graphPad)
			assert.LessOrEqual(t, n.X+graphNodeW+graphPad, g.Width)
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
				inside := p[0] > float64(n.X) && p[0] < float64(n.X+graphNodeW) &&
					p[1] > float64(n.Y) && p[1] < float64(n.Y+graphNodeH)
				assert.False(t, inside, "a -> e passes through %s at %v", n.Step.Name, p)
			}
		}
	})

	t.Run("an edge runs from the bottom of its source to the top of its target", func(t *testing.T) {
		g := layoutGraph(diamond(), nil)

		a, b := node(t, g, "a"), node(t, g, "b")
		pts := pathPoints(t, edge(t, g, "a", "b").Path)
		assert.Equal(t, [2]float64{float64(a.X + graphNodeW/2), float64(a.Y + graphNodeH)}, pts[0])
		assert.Equal(t, [2]float64{float64(b.X + graphNodeW/2), float64(b.Y)}, pts[len(pts)-1])
	})

	t.Run("a collapsed group stands in for its members", func(t *testing.T) {
		g := layoutGraph(grouped(), nil)

		assert.Equal(t, []string{"net", "db", "web"}, nodeNames(g))
		assert.Equal(t, []string{"net>db", "db>web"}, edgeNames(g))
		assert.Equal(t, "1/2 ready", node(t, g, "db").Sub)
		assert.Empty(t, node(t, g, "net").Sub, "a plain step's kind shows as its icon, so its second line is empty")
		assert.Empty(t, g.Open)
	})

	t.Run("a collapsed group carries a member's own need from outside it", func(t *testing.T) {
		steps := grouped()
		steps = append(steps, session.Step{Name: "dns", Label: "DNS"})
		steps[3].Needs = append(steps[3].Needs, config.Need{Step: "dns"})

		g := layoutGraph(steps, nil)

		assert.Contains(t, edgeNames(g), "dns>db")
		assert.NotContains(t, nodeNames(g), "db.replica")
	})

	t.Run("an expanded group shows its members in its place", func(t *testing.T) {
		g := layoutGraph(grouped(), map[string]bool{"db": true})

		assert.Equal(t, []string{"net", "db.primary", "db.replica", "web"}, nodeNames(g))
		assert.ElementsMatch(t, []string{"net>db.primary", "db.primary>db.replica", "db.replica>web"}, edgeNames(g),
			"the group's own need reaches the member no sibling waits on, and a step needing the group waits on the member nothing else in it waits on")
		assert.Equal(t, "in Database", node(t, g, "db.primary").Sub)
		require.Len(t, g.Open, 1)
		assert.Equal(t, "db", g.Open[0].Name)
	})

	t.Run("setup needs and unknown names draw no edge", func(t *testing.T) {
		g := layoutGraph([]session.Step{
			{Name: "a"},
			{Name: "b", Needs: []config.Need{{Step: "a"}, {Setup: true, Step: "cluster"}, {Step: "gone"}}},
		}, map[string]bool{"gone": true})

		assert.Equal(t, []string{"a>b"}, edgeNames(g))
		assert.Empty(t, g.Open, "an open name that is not a group is ignored")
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
		{Name: "a", Label: "a"},
		{Name: "b", Label: "b", Needs: []config.Need{{Step: "a"}}},
		{Name: "c", Label: "c", Needs: []config.Need{{Step: "a"}}},
		{Name: "d", Label: "d", Needs: []config.Need{{Step: "b"}, {Step: "c"}}},
		{Name: "e", Label: "e", Needs: []config.Need{{Step: "a"}, {Step: "d"}}},
	}
}

// grouped is the shape the engine registers for a group: the group's own
// needs on its row, a member's sibling needs qualified by group name.
func grouped() []session.Step {
	return []session.Step{
		{Name: "net", Label: "Network", State: session.Ready},
		{Name: "db", Label: "Database", IsGroup: true, Needs: []config.Need{{Step: "net"}}},
		{Name: "db.primary", Label: "Primary", Group: "db", State: session.Ready},
		{Name: "db.replica", Label: "Replica", Group: "db", Needs: []config.Need{{Step: "db.primary"}}},
		{Name: "web", Label: "Web", Needs: []config.Need{{Step: "db"}}},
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
		if e.From == from && e.To == to {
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
		out[i] = e.From + ">" + e.To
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

func TestGraphName(t *testing.T) {
	long := "abcdefghijklmnopqrstuvwxyz"
	tests := []struct {
		name       string
		step       session.Step
		wantIcon   bool
		wantX      int
		wantLength int
	}{
		{name: "builtin, no kind", step: session.Step{Label: long, Provider: "builtin"}, wantX: 12, wantLength: 18},
		{name: "builtin with a kind", step: session.Step{Label: long, Provider: "builtin", Kind: "probe"}, wantX: 30, wantLength: 15},
		{name: "plugin with an icon", step: session.Step{Label: long, Provider: "acme", Icon: []byte("png")}, wantIcon: true, wantX: 30, wantLength: 15},
		{name: "plugin without an icon gets the default", step: session.Step{Label: long, Provider: "acme"}, wantIcon: true, wantX: 30, wantLength: 15},
		{name: "plugin with a kind", step: session.Step{Label: long, Provider: "acme", Kind: "resource"}, wantIcon: true, wantX: 48, wantLength: 13},
		{name: "group", step: session.Step{Label: long, IsGroup: true}, wantX: 12, wantLength: 18},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantIcon, hasPluginIcon(tt.step))
			assert.Equal(t, tt.wantX, graphNameX(tt.step))
			got := []rune(graphName(tt.step))
			assert.Len(t, got, tt.wantLength)
			assert.LessOrEqual(t, float64(graphNameX(tt.step))+float64(len(got))*graphCharW, float64(graphNodeW),
				"the label must end inside the box")
		})
	}
}

func TestGraphText(t *testing.T) {
	assert.Equal(t, "short", graphText("short", 6))
	assert.Equal(t, "abcde", graphText("abcde", 5))
	assert.Equal(t, "abcd…", graphText("abcdef", 5))
}
