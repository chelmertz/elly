package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A tool's state graph: a drawing it sends (PUT .../sources/{source}/graph)
// and elly draws in a row's panel, lighting the row's StateKey. elly
// understands none of it and keeps no model of the tool's states, so the
// tool's own code is the only copy; claude-review builds it from the code
// that draws `claude-review states`. Limits are literals claude-review pins
// too (TestStateGraphFitsEllysLimits there).
const (
	maxGraphBody   = 32 << 10
	maxGraphBoxes  = 32
	maxGraphKinds  = 16
	maxGraphArrows = 128
	maxGraphCoord  = 4000
	maxGraphName   = 80
	maxGraphLabel  = 200
	maxStateKey    = 64
	maxGraphTTL    = 24 * time.Hour
)

// Graph is a validated drawing, stored as JSON.
type Graph struct {
	Boxes  []GraphBox   `json:"boxes"`
	Arrows []GraphArrow `json:"arrows"`
}

// GraphBox is one state: a box of kinds. A box without kinds is lit by its
// own name; a pseudo box (a step, not a state) never is.
type GraphBox struct {
	Name   string      `json:"name"`
	Title  string      `json:"title"`
	X      int         `json:"x"`
	Y      int         `json:"y"`
	W      int         `json:"w"`
	H      int         `json:"h"`
	Pseudo bool        `json:"pseudo"`
	Kinds  []GraphKind `json:"kinds"`
}

type GraphKind struct {
	Name string `json:"name"`
	Key  string `json:"key"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
}

// GraphArrow is a cubic path "M x y C x y x y x y" and its label.
type GraphArrow struct {
	Path  string `json:"path"`
	Label string `json:"label"`
	LX    int    `json:"lx"`
	LY    int    `json:"ly"`
}

func coord(v int) bool { return v >= 0 && v <= maxGraphCoord }

// validPath: exactly "M x y C x1 y1 x2 y2 x y", every number an integer in
// range. Parsed, not matched, so no number escapes the bounds.
func validPath(p string) bool {
	f := strings.Fields(p)
	if len(f) != 10 || f[0] != "M" || f[3] != "C" {
		return false
	}
	for i, s := range f {
		if i == 0 || i == 3 {
			continue
		}
		n, err := strconv.Atoi(s)
		if err != nil || !coord(n) {
			return false
		}
	}
	return true
}

// validateGraph parses a graph PUT into the drawing elly stores and its
// expiry. Its errors go back to the writer.
func validateGraph(source string, body io.Reader, expected []string, now time.Time) (Graph, time.Time, error) {
	var req struct {
		Graph
		ExpiresAt string `json:"expiresAt"`
	}
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return Graph{}, time.Time{}, fmt.Errorf("invalid body: %w", err)
	}
	// A consistency check, not authentication (DECISIONS 2026-11-25).
	if !slices.Contains(expected, source) {
		return Graph{}, time.Time{}, errors.New("source is not named in -health-sources")
	}
	g := req.Graph
	if len(g.Boxes) == 0 || len(g.Boxes) > maxGraphBoxes || len(g.Arrows) > maxGraphArrows {
		return Graph{}, time.Time{}, fmt.Errorf("1-%d boxes and at most %d arrows", maxGraphBoxes, maxGraphArrows)
	}
	keys := map[string]bool{}
	key := func(k string) error {
		if k == "" || keys[k] {
			return fmt.Errorf("key %q is empty or not unique", k)
		}
		keys[k] = true
		return plainText(k, maxStateKey)
	}
	for i, b := range g.Boxes {
		if err := errors.Join(plainText(b.Name, maxGraphName), plainText(b.Title, maxGraphName)); err != nil || b.Name == "" {
			return Graph{}, time.Time{}, fmt.Errorf("boxes[%d]: a name and title of plain text: %w", i, err)
		}
		if !coord(b.X) || !coord(b.Y) || b.W < 1 || b.H < 1 || !coord(b.X+b.W) || !coord(b.Y+b.H) || len(b.Kinds) > maxGraphKinds {
			return Graph{}, time.Time{}, fmt.Errorf("boxes[%d]: inside 0..%d, at most %d kinds", i, maxGraphCoord, maxGraphKinds)
		}
		if b.Pseudo && len(b.Kinds) > 0 {
			return Graph{}, time.Time{}, fmt.Errorf("boxes[%d]: a pseudo box has no kinds", i)
		}
		if !b.Pseudo && len(b.Kinds) == 0 {
			if err := key(b.Name); err != nil {
				return Graph{}, time.Time{}, fmt.Errorf("boxes[%d]: %w", i, err)
			}
		}
		for j, k := range b.Kinds {
			if err := errors.Join(plainText(k.Name, maxGraphName), key(k.Key)); err != nil || !coord(k.X) || !coord(k.Y) {
				return Graph{}, time.Time{}, fmt.Errorf("boxes[%d].kinds[%d]: plain text, a unique key, inside 0..%d: %w", i, j, maxGraphCoord, err)
			}
		}
	}
	for i, a := range g.Arrows {
		if !validPath(a.Path) || !coord(a.LX) || !coord(a.LY) {
			return Graph{}, time.Time{}, fmt.Errorf("arrows[%d]: a path \"M x y C x y x y x y\" and a label position inside 0..%d", i, maxGraphCoord)
		}
		if err := plainText(a.Label, maxGraphLabel); err != nil {
			return Graph{}, time.Time{}, fmt.Errorf("arrows[%d].label: %w", i, err)
		}
	}
	expires, err := time.Parse(time.RFC3339, req.ExpiresAt)
	if err != nil {
		return Graph{}, time.Time{}, fmt.Errorf("expiresAt: %w", err)
	}
	if ttl := expires.Sub(now); ttl < minAnnotationTTL || ttl > maxGraphTTL {
		return Graph{}, time.Time{}, fmt.Errorf("expiresAt must be between %v and %v from now", minAnnotationTTL, maxGraphTTL)
	}
	return g, expires, nil
}

func registerGraphRoute(mux *http.ServeMux, cfg HttpServerConfig, authorized func(http.ResponseWriter, *http.Request) bool) {
	mux.HandleFunc("PUT /api/v0/sources/{source}/graph", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r) {
			return
		}
		source := r.PathValue("source")
		g, expires, err := validateGraph(source, http.MaxBytesReader(w, r.Body, maxGraphBody), cfg.HealthSources, time.Now())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		b, err := json.Marshal(g)
		if err == nil {
			err = cfg.Store.PutSourceGraph(source, string(b), expires)
		}
		if err != nil {
			cfg.logger().Error("could not store source graph", "error", err)
			http.Error(w, "could not store the graph", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// graphView is a graph as one row's panel draws it, its key lit. Ids is the
// row's anchor, so the SVG's marker id is unique on the page.
type graphView struct {
	Source string
	Key    string
	Lit    bool
	W, H   int
	Id     string
	Boxes  []graphViewBox
	Arrows []GraphArrow
}

type graphViewBox struct {
	GraphBox
	Lit   bool
	Kinds []graphViewKind
}

type graphViewKind struct {
	GraphKind
	Lit bool
}

// parseGraphs reads the stored graphs of the expected sources; one that no
// longer parses is left out, as an expired one is.
func parseGraphs(bodies map[string]string, expected []string) map[string]Graph {
	out := map[string]Graph{}
	for src, body := range bodies {
		var g Graph
		if !slices.Contains(expected, src) || json.Unmarshal([]byte(body), &g) != nil {
			continue
		}
		out[src] = g
	}
	return out
}

// viewOf is g drawn for a row whose deciding annotation keys key. The
// canvas is sized from the drawing itself, never from a field of it.
func viewOf(source string, g Graph, key, id string) *graphView {
	v := &graphView{Source: source, Key: key, Id: id, Arrows: g.Arrows}
	grow := func(x, y int) { v.W, v.H = max(v.W, x), max(v.H, y) }
	for _, b := range g.Boxes {
		vb := graphViewBox{GraphBox: b, Lit: !b.Pseudo && len(b.Kinds) == 0 && b.Name == key}
		grow(b.X+b.W, b.Y+b.H)
		for _, k := range b.Kinds {
			vk := graphViewKind{GraphKind: k, Lit: k.Key == key}
			vb.Lit = vb.Lit || vk.Lit
			vb.Kinds = append(vb.Kinds, vk)
		}
		v.Lit = v.Lit || vb.Lit
		v.Boxes = append(v.Boxes, vb)
	}
	for _, a := range g.Arrows {
		f := strings.Fields(a.Path) // "M x y C x1 y1 x2 y2 x y", validated
		for _, i := range []int{1, 4, 6, 8} {
			x, _ := strconv.Atoi(f[i])
			y, _ := strconv.Atoi(f[i+1])
			grow(x, y)
		}
		grow(a.LX+120, a.LY+8)
	}
	v.W, v.H = v.W+20, v.H+20
	return v
}

// attachGraphs gives each keyed row its source's graph, lit at its key.
func attachGraphs(groups []nextGroup, graphs map[string]Graph) {
	for gi := range groups {
		for ri := range groups[gi].Rows {
			r := &groups[gi].Rows[ri]
			if g, ok := graphs[r.stateSource]; ok && r.stateKey != "" {
				r.Graph = viewOf(r.stateSource, g, r.stateKey, r.Anchor)
			}
		}
	}
}
