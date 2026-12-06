package server

import (
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	cfg := HttpServerConfig{Store: store, AnnotationToken: "secret", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), HealthSources: []string{"claude-review"}, Started: time.Now()}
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
