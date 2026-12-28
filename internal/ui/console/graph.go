package console

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/run/session"
)

// Graph tab geometry, in SVG user units (CSS pixels at 1x).
const (
	graphNodeW  = 180 // every box's width, unless some step's text needs more
	graphNodeH  = 54  // a step's box height: two label lines above the state
	graphLines  = 2   // the most lines a box's label takes
	graphLineH  = 14  // the distance between two label lines
	graphDummyW = 12  // the slot a long edge takes as it passes through a row
	graphColGap = 20  // horizontal space between two boxes in one row
	graphRowGap = 48  // vertical space between rows, where edges turn
	graphPad    = 16  // margin around the drawing
	graphRadius = 5   // corner radius of an edge's turns
	graphInset  = 12  // left inset of a box's text and icons, clear of its stripe
	graphIconW  = 18  // the room an icon before a box's label takes, gap included
	graphCharW  = 7.2 // the advance of one character of a box's 12px monospace label
	graphSubN   = 17  // characters that fit beside the state at graphNodeW
	graphSweeps = 4   // ordering passes, alternating down and up
)

// graphLayout is the Graph tab's drawing: every visible step placed in a
// row by its depth in the DAG, and every dependency routed between them.
type graphLayout struct {
	Width  int
	Height int
	Nodes  []graphNode
	Edges  []graphEdge
	// Open are the expanded groups, in step order.
	Open []session.Step
}

// graphNode is one box: a step, or a collapsed group standing in for its
// members. X and Y are its top-left corner, W its width.
type graphNode struct {
	Step session.Step
	// Lines is the step's label, wrapped to fit the box.
	Lines []string
	// Sub is the text beside the state: a collapsed group's ready count, an
	// expanded member's group, or "".
	Sub  string
	X, Y int
	W    int
}

// graphEdge is one dependency: From must be ready before To starts. Both are
// domKey values. Path
// is its SVG path data, top to bottom.
type graphEdge struct {
	From, To           string
	FromState, ToState session.State
	Path               string
}

// graphEdgeClass marks an edge whose source is still running (its outputs
// are on the way), or that a failure blocks.
func graphEdgeClass(e graphEdge) string {
	switch {
	case e.FromState == session.Running:
		return "graph-edge graph-edge-running"
	case e.FromState == session.Failed || e.ToState == session.Skipped:
		return "graph-edge graph-edge-blocked"
	default:
		return "graph-edge"
	}
}

// layoutGraph places steps for the Graph tab. A group is one box unless
// open holds its domKey; then its members take its place. Rows are ranked by the
// longest chain of needs above each step, so everything in one row can run
// at once. An env step's setup needs are drawn as edges from the setup steps.
func layoutGraph(steps []session.Step, open map[string]bool) graphLayout {
	g := newGraphBuilder(steps, open)
	g.collectEdges()
	g.assignRanks()
	g.addDummies()
	g.order()
	g.place()
	return g.result()
}

// graphBuilder holds the intermediate state of one layoutGraph call.
type graphBuilder struct {
	steps   []session.Step
	byKey   map[string]session.Step   // by domKey
	members map[string][]session.Step // group domKey -> its members, in order
	open    map[string]bool
	nodeW   int // every box's width

	ids   []string // visible node ids, real nodes first, then dummies
	dummy map[string]bool
	preds map[string][]string
	succs map[string][]string
	edges [][2]string // real edges, before dummies split them
	chain map[[2]string][]string

	ranks  map[string]int
	layers [][]string
	x      map[string]float64
}

func newGraphBuilder(steps []session.Step, open map[string]bool) *graphBuilder {
	g := &graphBuilder{
		steps:   steps,
		byKey:   make(map[string]session.Step, len(steps)),
		members: map[string][]session.Step{},
		open:    open,
		dummy:   map[string]bool{},
		preds:   map[string][]string{},
		succs:   map[string][]string{},
		chain:   map[[2]string][]string{},
		ranks:   map[string]int{},
		x:       map[string]float64{},
	}
	for _, s := range steps {
		g.byKey[domKey(s)] = s
		if s.Group != "" {
			g.members[groupKey(s)] = append(g.members[groupKey(s)], s)
		}
	}
	// Every step counts, drawn or not, so expanding a group does not resize
	// the boxes.
	for _, s := range steps {
		g.nodeW = max(g.nodeW, boxWidth(s, g.sub(s)))
		if g.visible(s) {
			g.ids = append(g.ids, domKey(s))
		}
	}
	return g
}

// groupKey is the domKey of the group that s is a member of.
func groupKey(s session.Step) string {
	return groupID(s).String()
}

// needKey is the domKey of the step that need n of s names: a step in the
// same scope, or in setup when n is a setup need.
func needKey(s session.Step, n config.Need) string {
	scope := s.Scope
	if n.Setup {
		scope = config.ScopeSetup
	}
	return config.StepID{Scope: scope, Name: n.Step}.String()
}

// visible reports whether s gets its own box: an expanded group's members
// do, the group itself does not, and a collapsed group's members do not.
func (g *graphBuilder) visible(s session.Step) bool {
	switch {
	case s.IsGroup:
		return !g.open[domKey(s)]
	case s.Group != "":
		_, known := g.byKey[groupKey(s)]
		return g.open[groupKey(s)] || !known
	default:
		return true
	}
}

// collectEdges turns every same-scope need into edges between visible
// boxes.
func (g *graphBuilder) collectEdges() {
	seen := map[[2]string]bool{}
	add := func(from, to string) {
		e := [2]string{from, to}
		if from == to || seen[e] {
			return
		}
		seen[e] = true
		g.edges = append(g.edges, e)
	}
	for _, id := range g.ids {
		for _, n := range g.needsOf(g.byKey[id]) {
			for _, from := range g.endpoints(n) {
				add(from, id)
			}
		}
	}
}

// needsOf returns the domKeys of the steps a visible box waits on. A
// collapsed group waits on its own needs and every member's. An expanded
// member with no sibling needs also waits on its group's needs, which the
// engine keeps on the group, not on each member.
func (g *graphBuilder) needsOf(s session.Step) []string {
	var out []string
	add := func(s session.Step) {
		for _, n := range s.Needs {
			out = append(out, needKey(s, n))
		}
	}
	add(s)
	switch {
	case s.IsGroup:
		for _, m := range g.members[domKey(s)] {
			add(m)
		}
	case s.Group != "" && !g.hasSiblingNeed(s):
		if grp, ok := g.byKey[groupKey(s)]; ok {
			add(grp)
		}
	}
	return out
}

func (g *graphBuilder) hasSiblingNeed(s session.Step) bool {
	for _, n := range s.Needs {
		if m, ok := g.byKey[needKey(s, n)]; ok && !n.Setup && m.Group == s.Group {
			return true
		}
	}
	return false
}

// endpoints returns the visible boxes that stand for step key: the step
// itself, its collapsed group, or, for an expanded group, the members no
// sibling waits on.
func (g *graphBuilder) endpoints(key string) []string {
	s, ok := g.byKey[key]
	if !ok {
		return nil
	}
	switch {
	case s.IsGroup && g.open[key]:
		var out []string
		for _, m := range g.members[key] {
			if !g.neededBySibling(m) {
				out = append(out, domKey(m))
			}
		}
		return out
	case s.Group != "" && !g.open[groupKey(s)]:
		if _, known := g.byKey[groupKey(s)]; known {
			return []string{groupKey(s)}
		}
	}
	return []string{key}
}

func (g *graphBuilder) neededBySibling(s session.Step) bool {
	for _, m := range g.members[groupKey(s)] {
		for _, n := range m.Needs {
			if !n.Setup && n.Step == s.Name {
				return true
			}
		}
	}
	return false
}

// assignRanks gives each box its row: one below the lowest of the boxes it
// waits on, 0 for a box that waits on none.
func (g *graphBuilder) assignRanks() {
	preds := map[string][]string{}
	for _, e := range g.edges {
		preds[e[1]] = append(preds[e[1]], e[0])
	}
	visiting := map[string]bool{}
	var depth func(id string) int
	depth = func(id string) int {
		if r, ok := g.ranks[id]; ok {
			return r
		}
		if visiting[id] {
			return 0 // a cycle: the engine rejects these, so never reached
		}
		visiting[id] = true
		r := 0
		for _, p := range preds[id] {
			r = max(r, depth(p)+1)
		}
		g.ranks[id] = r
		return r
	}
	for _, id := range g.ids {
		depth(id)
	}
}

// addDummies splits every edge that spans more than one row into one hop
// per row, through a narrow placeholder in each row it crosses, so the
// ordering and placement passes keep it from cutting through a box.
func (g *graphBuilder) addDummies() {
	link := func(a, b string) {
		g.succs[a] = append(g.succs[a], b)
		g.preds[b] = append(g.preds[b], a)
	}
	for _, e := range g.edges {
		from, to := e[0], e[1]
		prev := from
		for r := g.ranks[from] + 1; r < g.ranks[to]; r++ {
			id := fmt.Sprintf("\x00%s>%s#%d", from, to, r)
			g.dummy[id] = true
			g.ranks[id] = r
			g.ids = append(g.ids, id)
			g.chain[e] = append(g.chain[e], id)
			link(prev, id)
			prev = id
		}
		link(prev, to)
	}
	for _, id := range g.ids {
		r := g.ranks[id]
		for len(g.layers) <= r {
			g.layers = append(g.layers, nil)
		}
		g.layers[r] = append(g.layers[r], id)
	}
}

// order reduces edge crossings: each sweep sorts a row by the mean
// position of each box's neighbors in the row before it (downward) or
// after it (upward), keeping a box with no such neighbor where it was.
func (g *graphBuilder) order() {
	for i := range graphSweeps {
		if i%2 == 0 {
			for r := 1; r < len(g.layers); r++ {
				g.sortLayer(r, g.preds, r-1)
			}
		} else {
			for r := len(g.layers) - 2; r >= 0; r-- {
				g.sortLayer(r, g.succs, r+1)
			}
		}
	}
}

func (g *graphBuilder) sortLayer(r int, adj map[string][]string, ref int) {
	pos := map[string]float64{}
	for i, id := range g.layers[ref] {
		pos[id] = float64(i)
	}
	key := map[string]float64{}
	for i, id := range g.layers[r] {
		key[id] = float64(i)
		if ns := adj[id]; len(ns) > 0 {
			sum := 0.0
			for _, n := range ns {
				sum += pos[n]
			}
			key[id] = sum / float64(len(ns))
		}
	}
	slices.SortStableFunc(g.layers[r], func(a, b string) int {
		switch {
		case key[a] < key[b]:
			return -1
		case key[a] > key[b]:
			return 1
		default:
			return 0
		}
	})
}

// place sets each box's x: packed left to right first, then pulled toward
// the centers of its neighbors above, then below, then above again, so
// most edges run straight down.
func (g *graphBuilder) place() {
	for _, layer := range g.layers {
		x := 0.0
		for _, id := range layer {
			g.x[id] = x
			x += g.width(id) + graphColGap
		}
	}
	for i := range 3 {
		if i%2 == 0 {
			for r := 1; r < len(g.layers); r++ {
				g.alignLayer(r, g.preds)
			}
		} else {
			for r := len(g.layers) - 2; r >= 0; r-- {
				g.alignLayer(r, g.succs)
			}
		}
	}
	minX := 0.0
	for i, id := range g.ids {
		if i == 0 || g.x[id] < minX {
			minX = g.x[id]
		}
	}
	for id := range g.x {
		g.x[id] = math.Round(g.x[id] + graphPad - minX)
	}
}

func (g *graphBuilder) width(id string) float64 {
	if g.dummy[id] {
		return graphDummyW
	}
	return float64(g.nodeW)
}

// alignLayer moves each box in row r toward the mean center of its
// neighbors in adj, keeping the row's order and gaps: it packs the row
// once pushing right and once pushing left, then takes the midpoint of
// the two.
func (g *graphBuilder) alignLayer(r int, adj map[string][]string) {
	layer := g.layers[r]
	want := make([]float64, len(layer))
	for i, id := range layer {
		want[i] = g.x[id]
		if ns := adj[id]; len(ns) > 0 {
			sum := 0.0
			for _, n := range ns {
				sum += g.x[n] + g.width(n)/2
			}
			want[i] = sum/float64(len(ns)) - g.width(id)/2
		}
	}
	right := make([]float64, len(layer))
	for i := range layer {
		right[i] = want[i]
		if i > 0 {
			right[i] = max(right[i], right[i-1]+g.width(layer[i-1])+graphColGap)
		}
	}
	left := make([]float64, len(layer))
	for i := len(layer) - 1; i >= 0; i-- {
		left[i] = want[i]
		if i < len(layer)-1 {
			left[i] = min(left[i], left[i+1]-g.width(layer[i])-graphColGap)
		}
	}
	for i, id := range layer {
		g.x[id] = (left[i] + right[i]) / 2
	}
}

// result builds the drawing from the placed boxes. Its size covers the
// placeholders too: a long edge can run to the right of every box.
func (g *graphBuilder) result() graphLayout {
	var out graphLayout
	for _, s := range g.steps {
		if s.IsGroup && g.open[domKey(s)] {
			out.Open = append(out.Open, s)
		}
	}
	for _, id := range g.ids {
		out.Width = max(out.Width, int(g.x[id]+g.width(id))+graphPad)
		out.Height = max(out.Height, int(g.y(id))+graphNodeH+graphPad)
		if g.dummy[id] {
			continue
		}
		s := g.byKey[id]
		out.Nodes = append(out.Nodes, graphNode{
			Step: s, Lines: wrapLabel(s.Label, labelChars(s, g.nodeW)), Sub: g.sub(s),
			X: int(g.x[id]), Y: int(g.y(id)), W: g.nodeW,
		})
	}
	for _, e := range g.edges {
		out.Edges = append(out.Edges, graphEdge{
			From: e[0], To: e[1],
			FromState: g.byKey[e[0]].State, ToState: g.byKey[e[1]].State,
			Path: g.path(e),
		})
	}
	return out
}

func (g *graphBuilder) y(id string) float64 {
	return float64(graphPad + g.ranks[id]*(graphNodeH+graphRowGap))
}

// sub is the text beside a box's state: the step's scope, then a collapsed
// group's ready count or the label of an expanded member's group.
func (g *graphBuilder) sub(s session.Step) string {
	scope := s.Scope.String()
	if grp, ok := g.byKey[groupKey(s)]; ok && s.Group != "" {
		return scope + " | in " + grp.Label
	}
	if s.IsGroup {
		ready := 0
		for _, m := range g.members[domKey(s)] {
			if m.State == session.Ready {
				ready++
			}
		}
		return fmt.Sprintf("%s | %d/%d ready", scope, ready, len(g.members[domKey(s)]))
	}
	return scope
}

// hasPluginIcon reports whether a step's box shows a plugin icon: by the
// sidebar's rule (any plugin but builtin), and never for a group, which
// has no plugin behind it.
func hasPluginIcon(s session.Step) bool {
	return !s.IsGroup && (len(s.Icon) > 0 || s.Provider != "builtin")
}

// graphNameX is where a box's label starts: after whichever of its kind
// icon and plugin icon it shows, in that order. The plugin icon, when
// shown, sits in the slot just before it.
func graphNameX(s session.Step) int {
	x := graphInset
	if hasKindIcon(s.Kind) {
		x += graphIconW
	}
	if hasPluginIcon(s) {
		x += graphIconW
	}
	return x
}

// boxWidth is the width s's box needs: graphNodeW, widened until sub fits
// beside the state and the label fits on graphLines lines.
func boxWidth(s session.Step, sub string) int {
	extra := float64(utf8.RuneCountInString(sub)-graphSubN) * graphCharW
	w := max(graphNodeW, graphNodeW+int(math.Ceil(extra)))
	for len(wrapLabel(s.Label, labelChars(s, w))) > graphLines {
		w += int(math.Ceil(graphCharW))
	}
	return w
}

// labelChars is how many characters of s's label fit on one line of a box
// of width w.
func labelChars(s session.Step, w int) int {
	return int(float64(w-graphNameX(s)-8) / graphCharW)
}

// wrapLabel breaks label into lines of at most n characters, after a space
// or a separator where one leaves a remainder that fits the next line, and
// mid-word where none does.
func wrapLabel(label string, n int) []string {
	var lines []string
	r := []rune(strings.TrimSpace(label))
	for len(r) > n {
		cut, next := n, n
		for i := n; i > 0; i-- {
			if r[i] == ' ' && len(r)-i-1 <= n {
				cut, next = i, i+1
				break
			}
			if strings.ContainsRune("-_./", r[i-1]) && len(r)-i <= n {
				cut, next = i, i
				break
			}
		}
		lines = append(lines, string(r[:cut]))
		r = r[next:]
	}
	return append(lines, string(r))
}

// hasKindIcon reports whether kind has an icon of its own, which then
// stands in for the kind's name.
func hasKindIcon(kind string) bool {
	switch kind {
	case "resource", "action", "probe":
		return true
	default:
		return false
	}
}

// path routes edge e from the bottom of its source to the top of its
// target: straight down to the middle of each row gap, across to the next
// hop, then down again, through each dummy it passes.
func (g *graphBuilder) path(e [2]string) string {
	cx := func(id string) float64 { return g.x[id] + g.width(id)/2 }
	hops := append(append([]string{e[0]}, g.chain[e]...), e[1])
	pts := [][2]float64{{cx(e[0]), g.y(e[0]) + graphNodeH}}
	for _, id := range hops[1:] {
		last := pts[len(pts)-1]
		mid := last[1] + graphRowGap/2
		pts = append(pts, [2]float64{last[0], mid}, [2]float64{cx(id), mid}, [2]float64{cx(id), g.y(id)})
		if g.dummy[id] {
			pts = append(pts, [2]float64{cx(id), g.y(id) + graphNodeH})
		}
	}
	return roundedPath(pts)
}

// roundedPath draws an orthogonal polyline through pts, rounding each turn
// with a radius that shrinks to fit a short segment.
func roundedPath(pts [][2]float64) string {
	pts = slices.CompactFunc(pts, func(a, b [2]float64) bool { return a == b })
	var b strings.Builder
	fmt.Fprintf(&b, "M%g %g", pts[0][0], pts[0][1])
	for i := 1; i < len(pts)-1; i++ {
		p, c, n := pts[i-1], pts[i], pts[i+1]
		in, out := segLen(p, c), segLen(c, n)
		if collinear(p, c, n) {
			continue
		}
		r := min(graphRadius, in/2, out/2)
		a := toward(c, p, r)
		z := toward(c, n, r)
		fmt.Fprintf(&b, " L%g %g Q%g %g %g %g", a[0], a[1], c[0], c[1], z[0], z[1])
	}
	last := pts[len(pts)-1]
	fmt.Fprintf(&b, " L%g %g", last[0], last[1])
	return b.String()
}

func segLen(a, b [2]float64) float64 {
	return max(a[0]-b[0], b[0]-a[0]) + max(a[1]-b[1], b[1]-a[1])
}

func collinear(a, b, c [2]float64) bool {
	return (a[0] == b[0] && b[0] == c[0]) || (a[1] == b[1] && b[1] == c[1])
}

// toward returns the point d along the axis-aligned segment from c to t.
func toward(c, t [2]float64, d float64) [2]float64 {
	l := segLen(c, t)
	if l == 0 {
		return c
	}
	return [2]float64{c[0] + (t[0]-c[0])*d/l, c[1] + (t[1]-c[1])*d/l}
}
