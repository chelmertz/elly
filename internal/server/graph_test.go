package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chelmertz/elly/internal/storage"
	"github.com/chelmertz/elly/internal/types"
)

const sampleGraph = `"boxes":[` +
	`{"name":"idle","title":"idle","x":30,"y":30,"w":200,"h":28,"pseudo":false,"kinds":[]},` +
	`{"name":"the round's result","title":"decide","x":360,"y":30,"w":200,"h":28,"pseudo":true,"kinds":[]},` +
	`{"name":"awaiting","title":"awaiting","x":690,"y":30,"w":200,"h":60,"pseudo":false,"kinds":[` +
	`{"name":"question","key":"awaiting{question}","x":708,"y":68},{"name":"approve","key":"awaiting{approve}","x":708,"y":84}]}],` +
	`"arrows":[{"path":"M 230 44 C 310 44 280 44 360 44","label":"owed, click","lx":295,"ly":40}]`

// syncBuffer is a log the server's goroutines write while the test reads.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func graphBody(inner string, expires time.Time) string {
	return `{` + inner + `,"expiresAt":"` + rfc(expires) + `"}`
}

func TestValidateGraph(t *testing.T) {
	in := testNow.Add(time.Hour)
	exp := []string{"claude-review"}
	big := strings.Replace(sampleGraph, `"x":30,"y":30,"w":200`, `"x":3900,"y":30,"w":200`, 1)
	cases := []struct {
		name, source, body string
		ok                 bool
	}{
		{"valid", "claude-review", graphBody(sampleGraph, in), true},
		{"unexpected source", "other", graphBody(sampleGraph, in), false},
		{"unknown field", "claude-review", graphBody(sampleGraph+`,"extra":1`, in), false},
		{"box past the canvas", "claude-review", graphBody(big, in), false},
		{"negative path number", "claude-review", graphBody(strings.Replace(sampleGraph, "M 230 44", "M -5 44", 1), in), false},
		{"path with another command", "claude-review", graphBody(strings.Replace(sampleGraph, "M 230 44 C", "M 230 44 L", 1), in), false},
		{"path with a float", "claude-review", graphBody(strings.Replace(sampleGraph, "M 230 44", "M 230.5 44", 1), in), false},
		{"duplicate key", "claude-review", graphBody(strings.Replace(sampleGraph, `"awaiting{approve}"`, `"awaiting{question}"`, 1), in), false},
		{"key clashing with a bare box", "claude-review", graphBody(strings.Replace(sampleGraph, `"awaiting{approve}"`, `"idle"`, 1), in), false},
		{"control character in a label", "claude-review", graphBody(strings.Replace(sampleGraph, "owed, click", `owed\u0007`, 1), in), false},
		{"label at 200", "claude-review", graphBody(strings.Replace(sampleGraph, "owed, click", strings.Repeat("l", 200), 1), in), true},
		{"label over 200", "claude-review", graphBody(strings.Replace(sampleGraph, "owed, click", strings.Repeat("l", 201), 1), in), false},
		{"pseudo with kinds", "claude-review", graphBody(strings.Replace(sampleGraph, `"pseudo":true,"kinds":[]`, `"pseudo":true,"kinds":[{"name":"x","key":"x","x":1,"y":1}]`, 1), in), false},
		{"expiry past a day", "claude-review", graphBody(sampleGraph, testNow.Add(25*time.Hour)), false},
		{"no boxes", "claude-review", graphBody(`"boxes":[],"arrows":[]`, in), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := validateGraph(c.source, strings.NewReader(c.body), exp, testNow)
			if (err == nil) != c.ok {
				t.Errorf("err %v, want ok %v", err, c.ok)
			}
		})
	}
}

// The panel lights the deciding annotation's key in its own source's
// graph: exactly one node for a known key, none for an unknown one, and no
// graph at all for an unkeyed row or another source's key.
func TestStateGraphInThePanel(t *testing.T) {
	store := storage.NewStorage(slog.New(slog.NewTextHandler(io.Discard, nil)), filepath.Join(t.TempDir(), "elly.db"))
	var logs syncBuffer
	cfg := HttpServerConfig{Store: store, AnnotationToken: "secret", Logger: slog.New(slog.NewTextHandler(&logs, nil)), HealthSources: []string{"claude-review"}, Started: time.Now()}
	srv := httptest.NewServer(routes(cfg))
	defer srv.Close()
	put := func(path, body string) int {
		req, _ := http.NewRequest("PUT", srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if c := put("/api/v0/sources/claude-review/graph", graphBody(sampleGraph, time.Now().Add(time.Hour))); c != http.StatusNoContent {
		t.Fatalf("graph PUT: %d", c)
	}
	now := time.Now()
	var prs []types.ViewPr
	for n := 1; n <= 4; n++ {
		prs = append(prs, types.ViewPr{Url: "https://github.com/o/r/pull/" + string(rune('0'+n)), Title: "t", LastUpdated: now, RawJsonResponse: []byte("{}")})
	}
	if err := store.StoreRepoPrs(storage.PollTokens{}, prs); err != nil {
		t.Fatal(err)
	}
	ann := func(n int, source, key string) {
		u := "/api/v0/prs/" + base64.StdEncoding.EncodeToString([]byte(prs[n-1].Url)) + "/annotations/" + source
		b := `{"state":"needs_you","note":"look","links":[],"stateKey":"` + key + `","expiresAt":"` + rfc(time.Now().Add(time.Hour)) + `"}`
		if c := put(u, b); c != http.StatusNoContent {
			t.Fatalf("annotation %d: %d", n, c)
		}
	}
	ann(1, "claude-review", "awaiting{question}")
	ann(2, "claude-review", "no{such}") // stored all the same: a display field never refuses a row
	ann(3, "claude-review", "")
	ann(4, "other-tool", "awaiting{question}")
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	page := string(b)
	if strings.Contains(logs.String(), "could not read source") {
		t.Errorf("a page that read its health and graphs warned:\n%s", logs.String())
	}
	panel := func(n int) string {
		start := strings.Index(page, `id="`+types.Anchor(prs[n-1].Url)+`"`)
		if start < 0 {
			t.Fatalf("row %d not on the page", n)
		}
		rest := page[start+1:]
		end := strings.Index(rest, `<li class="pr"`)
		if end < 0 {
			end = strings.Index(rest, "</ol>")
		}
		return rest[:end]
	}
	if p := panel(1); strings.Count(p, `class="node lit"`) != 1 || strings.Count(p, `class="kind lit"`) != 1 || !strings.Contains(p, `id="`+types.Anchor(prs[0].Url)+`-arrow"`) {
		t.Errorf("known key: one lit node and kind, a row-unique marker id:\n%s", p)
	}
	if p := panel(2); !strings.Contains(p, "<svg") || strings.Contains(p, "node lit") || strings.Contains(p, "kind lit") || !strings.Contains(p, "(not in its graph)") {
		t.Errorf("unknown key: the graph, nothing lit, said so")
	}
	if p := panel(3); strings.Contains(p, "<svg") {
		t.Errorf("unkeyed row drew a graph")
	}
	if p := panel(4); strings.Contains(p, "<svg") {
		t.Errorf("another source's key drew claude-review's graph")
	}
	resp, err = http.Get(srv.URL + "/api/v0/prs")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(string(b), "the round's result") {
		t.Error("the graph leaked into /api/v0/prs")
	}
}

// An expired graph, or one whose source left -health-sources, draws
// nothing.
func TestParseGraphsDropsExpiredAndRetired(t *testing.T) {
	store := storage.NewStorage(slog.New(slog.NewTextHandler(io.Discard, nil)), filepath.Join(t.TempDir(), "elly.db"))
	now := time.Now()
	g, _, err := validateGraph("claude-review", strings.NewReader(graphBody(sampleGraph, now.Add(time.Hour))), []string{"claude-review"}, now)
	if err != nil {
		t.Fatal(err)
	}
	_ = g
	if err := store.PutSourceGraph("claude-review", `{"boxes":[]}`, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.PutSourceGraph("retired", `{"boxes":[]}`, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	bodies, err := store.SourceGraphs(now.Add(2 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if got := parseGraphs(bodies, []string{"claude-review"}); len(got) != 0 {
		t.Errorf("expired or retired graphs kept: %v", got)
	}
}

// elly draws claude-review's real graph: a copy of its golden
// (testdata/state-graph.json in dotfiles' claude-review). The copy guards
// this renderer only; claude-review's own tests guard the model.
func TestClaudeReviewGoldenGraphValidates(t *testing.T) {
	b, err := os.ReadFile("testdata/claude-review-state-graph.json")
	if err != nil {
		t.Fatal(err)
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(string(b)), "{"), "}")
	g, _, err := validateGraph("claude-review", strings.NewReader(graphBody(inner, testNow.Add(time.Hour))), []string{"claude-review"}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	v := viewOf("claude-review", g, "awaiting{question}", "row")
	if !v.Lit {
		t.Error("awaiting{question} is not lit in claude-review's graph")
	}
}

// Each limit admits its own value and refuses one past it.
func TestValidateGraphLimits(t *testing.T) {
	box := func(name string, x, y, w, h int) GraphBox {
		return GraphBox{Name: name, Title: name, X: x, Y: y, W: w, H: h}
	}
	boxes := func(n int) []GraphBox {
		var bs []GraphBox
		for i := range n {
			bs = append(bs, box(fmt.Sprintf("b%d", i), 0, 0, 1, 1))
		}
		return bs
	}
	arrows := func(n int) []GraphArrow {
		return slices.Repeat([]GraphArrow{{Path: "M 0 0 C 0 0 0 0 0 0"}}, n)
	}
	kinds := func(n int) []GraphBox {
		b := box("k", 0, 0, 1, 1)
		for i := range n {
			b.Kinds = append(b.Kinds, GraphKind{Name: "k", Key: fmt.Sprintf("k%d", i)})
		}
		return []GraphBox{b}
	}
	in := testNow.Add(time.Hour)
	cases := []struct {
		name    string
		g       Graph
		expires time.Time
		ok      bool
	}{
		{"a 1x1 box at the origin", Graph{Boxes: boxes(1)}, in, true},
		{"a box of no width", Graph{Boxes: []GraphBox{box("a", 0, 0, 0, 1)}}, in, false},
		{"a box of no height", Graph{Boxes: []GraphBox{box("a", 0, 0, 1, 0)}}, in, false},
		{"a box to the edge", Graph{Boxes: []GraphBox{box("a", 3999, 3999, 1, 1)}}, in, true},
		{"a box past the edge", Graph{Boxes: []GraphBox{box("a", 3999, 0, 2, 1)}}, in, false},
		{"32 boxes", Graph{Boxes: boxes(32)}, in, true},
		{"33 boxes", Graph{Boxes: boxes(33)}, in, false},
		{"128 arrows", Graph{Boxes: boxes(1), Arrows: arrows(128)}, in, true},
		{"129 arrows", Graph{Boxes: boxes(1), Arrows: arrows(129)}, in, false},
		{"16 kinds", Graph{Boxes: kinds(16)}, in, true},
		{"17 kinds", Graph{Boxes: kinds(17)}, in, false},
		{"expiry at the minimum", Graph{Boxes: boxes(1)}, testNow.Add(minAnnotationTTL), true},
		{"expiry under the minimum", Graph{Boxes: boxes(1)}, testNow.Add(minAnnotationTTL - time.Second), false},
		{"expiry at a day", Graph{Boxes: boxes(1)}, testNow.Add(24 * time.Hour), true},
		{"expiry past a day", Graph{Boxes: boxes(1)}, testNow.Add(24*time.Hour + time.Second), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, err := json.Marshal(c.g)
			if err != nil {
				t.Fatal(err)
			}
			body := strings.TrimSuffix(string(b), "}") + `,"expiresAt":"` + rfc(c.expires) + `"}`
			_, _, err = validateGraph("claude-review", strings.NewReader(body), []string{"claude-review"}, testNow)
			if (err == nil) != c.ok {
				t.Errorf("err %v, want ok %v", err, c.ok)
			}
		})
	}
}

// The canvas reaches the farthest box, path point or label, plus a margin;
// a bare box is lit by its own name, a pseudo box never.
func TestViewOf(t *testing.T) {
	g, _, err := validateGraph("claude-review", strings.NewReader(graphBody(sampleGraph, testNow.Add(time.Hour))), []string{"claude-review"}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	v := viewOf("claude-review", g, "idle", "row")
	if v.W != 890+20 || v.H != 90+20 {
		t.Errorf("canvas %dx%d, want the awaiting box's corner 890x90 plus 20", v.W, v.H)
	}
	if !v.Lit || !v.Boxes[0].Lit || v.Boxes[1].Lit || v.Boxes[2].Lit {
		t.Errorf("idle lights only the idle box: %+v", v.Boxes)
	}
	if v := viewOf("claude-review", g, "the round's result", "row"); v.Lit {
		t.Error("a pseudo box was lit by its name")
	}
	label := Graph{Boxes: []GraphBox{{Name: "a", W: 10, H: 10}}, Arrows: []GraphArrow{{Path: "M 0 0 C 1 1 2 2 3 3", LX: 100, LY: 100}}}
	if v := viewOf("x", label, "a", "row"); v.W != 100+120+20 || v.H != 100+8+20 {
		t.Errorf("canvas %dx%d, want the label's 220x108 plus 20", v.W, v.H)
	}
	path := Graph{Boxes: []GraphBox{{Name: "a", W: 10, H: 10}}, Arrows: []GraphArrow{{Path: "M 0 0 C 500 0 0 0 0 700"}}}
	if v := viewOf("x", path, "a", "row"); v.W != 500+20 || v.H != 700+20 {
		t.Errorf("canvas %dx%d, want the path's 500x700 plus 20", v.W, v.H)
	}
}
