package server

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chelmertz/elly/internal/types"
)

// owedReply is one of the user's own PRs with threads to answer, opened then.
func owedReply(n string, threads int, now, opened time.Time) types.ViewPr {
	return types.ViewPr{
		Url: "https://github.com/o/r/pull/" + n, Title: "pr " + n, Author: "me", RepoOwner: "o", RepoName: "r",
		LastUpdated: now, ReviewedBy: []string{"x"}, ThreadsActionable: threads,
		RawJsonResponse: fmt.Appendf(nil, `{"createdAt":%q}`, opened.Format(time.RFC3339)),
	}
}

func waitingRows(t *testing.T, data NextData) []nextRow {
	t.Helper()
	for _, g := range data.Groups {
		if g.Slug == "waiting" {
			return g.Rows
		}
	}
	t.Fatal("no waiting group")
	return nil
}

func numbers(rows []nextRow) string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Number)
	}
	return strings.Join(out, " ")
}

// On 2026-12-23 ten rows said only "Reply": not how much each held, nor that
// all were opened that day.
func TestRepliesInOneRepoMakeAPile(t *testing.T) {
	now := time.Date(2026, 12, 23, 17, 0, 0, 0, time.Local)
	today := now.Add(-10 * time.Hour)
	prs := []types.ViewPr{owedReply("1", 14, now, today), owedReply("2", 2, now, today), owedReply("3", 5, now, today), owedReply("4", 3, now, today)}
	rows := waitingRows(t, buildNext(prs, "me", now, nil))
	if got := numbers(rows); got != "2 4 3 1" {
		t.Errorf("order %q, want the fewest threads first", got)
	}
	head := rows[0].Pile
	if head == nil {
		t.Fatal("four replies in one repo made no pile")
	}
	if head.Count != 4 || head.Verb != "Reply" || !slices.Equal(head.Facts, []string{"24 threads", "all opened today"}) {
		t.Errorf("pile %+v", *head)
	}
	for i, r := range rows {
		if r.PileId != head.Id || (i > 0 && r.Pile != nil) {
			t.Errorf("row %s: pile id %q, own line %v", r.Number, r.PileId, r.Pile != nil)
		}
	}
	page := renderNext(t, buildNext(prs, "me", now, nil))
	for _, want := range []string{`id="` + head.Id + `"`, "Reply · 4 PRs", ">Reply · 14</a>", `data-pile="` + head.Id + `" hidden`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

func TestPileLeavesOut(t *testing.T) {
	now := time.Date(2026, 12, 23, 17, 0, 0, 0, time.Local)
	four := func() []types.ViewPr {
		return []types.ViewPr{owedReply("1", 1, now, now), owedReply("2", 1, now, now), owedReply("3", 1, now, now), owedReply("4", 1, now, now)}
	}
	cases := []struct {
		name string
		edit func([]types.ViewPr) []types.ViewPr
	}{
		{"three rows", func(p []types.ViewPr) []types.ViewPr { return p[:3] }},
		{"another author", func(p []types.ViewPr) []types.ViewPr { p[3].Author = "a"; return p }},
		{"another repo", func(p []types.ViewPr) []types.ViewPr {
			p[3].RepoName, p[3].Url = "s", "https://github.com/o/s/pull/4"
			return p
		}},
		{"another owner's repo of the same name", func(p []types.ViewPr) []types.ViewPr {
			p[3].RepoOwner, p[3].Url = "q", "https://github.com/q/r/pull/4"
			return p
		}},
		{"a tool's question", func(p []types.ViewPr) []types.ViewPr {
			p[3].Annotations = []types.Annotation{{Source: "x", State: types.AnnotationNeedsYou, Note: "which one?"}}
			return p
		}},
		{"rows one click from done", func(p []types.ViewPr) []types.ViewPr {
			for i := range p {
				p[i].ThreadsActionable, p[i].ReviewStatus = 0, "APPROVED"
			}
			return p
		}},
	}
	for _, c := range cases {
		for _, g := range buildNext(c.edit(four()), "me", now, nil).Groups {
			for _, r := range g.Rows {
				if r.Pile != nil || r.PileId != "" {
					t.Errorf("%s: #%s is in a pile", c.name, r.Number)
				}
			}
		}
	}
}

func TestPileFacts(t *testing.T) {
	now := time.Date(2026, 12, 23, 17, 0, 0, 0, time.Local)
	old := time.Date(2026, 12, 3, 9, 0, 0, 0, time.Local)
	busy := []types.Annotation{{Source: "claude-session", State: types.AnnotationInfo, Note: "busy"}}
	cases := []struct {
		name string
		edit func([]types.ViewPr)
		want []string
	}{
		{"some opened today", func(p []types.ViewPr) { p[0] = owedReply("1", 1, now, old) }, []string{"4 threads", "3 opened today"}},
		{"none opened today", func(p []types.ViewPr) {
			for i := range p {
				p[i] = owedReply(fmt.Sprint(i+1), 1, now, old.AddDate(0, 0, i))
			}
		}, []string{"4 threads", "oldest opened Dec 3"}},
		{"an unknown opening time says nothing about age", func(p []types.ViewPr) { p[0].RawJsonResponse = nil }, []string{"4 threads"}},
		{"every row's session is busy", func(p []types.ViewPr) {
			for i := range p {
				p[i].Annotations = busy
			}
		}, []string{"4 threads", "all opened today", "claude-session busy"}},
		{"only one row's session is busy", func(p []types.ViewPr) { p[0].Annotations = busy }, []string{"4 threads", "all opened today"}},
	}
	for _, c := range cases {
		prs := []types.ViewPr{owedReply("1", 1, now, now), owedReply("2", 1, now, now), owedReply("3", 1, now, now), owedReply("4", 1, now, now)}
		c.edit(prs)
		head := waitingRows(t, buildNext(prs, "me", now, nil))[0].Pile
		if head == nil || !slices.Equal(head.Facts, c.want) {
			t.Errorf("%s: %+v, want %v", c.name, head, c.want)
		}
	}
}

// An info annotation's note shows on the row; it changes no turn, and gives
// way to an annotation that does.
func TestInfoNoteIsTheTagOnlyWhenNothingDecides(t *testing.T) {
	info := types.Annotation{Source: "claude-session", State: types.AnnotationInfo, Note: "busy"}
	if got := rowTag(nil, []types.Annotation{{Source: "x", State: types.AnnotationInfo}, info}); got == nil || *got != (nextTag{"claude-session", "busy", "info"}) {
		t.Errorf("got %+v", got)
	}
	running := types.Annotation{Source: "claude-review", State: types.AnnotationRunning}
	if got := rowTag(&running, []types.Annotation{info, running}); got == nil || got.Source != "claude-review" {
		t.Errorf("got %+v, want the deciding annotation", got)
	}
}

// Folding is page script: testdata/pile.mjs drives it in chromium.
func TestPagePile(t *testing.T) {
	now := time.Now()
	runPageScriptOn(t, "testdata/pile.mjs", nil, []types.ViewPr{
		owedReply("1", 14, now, now), owedReply("2", 2, now, now), owedReply("3", 5, now, now), owedReply("4", 3, now, now),
		{Url: "https://github.com/o/s/pull/9", Title: "alone", Author: "me", RepoOwner: "o", RepoName: "s", LastUpdated: now, ThreadsActionable: 1},
	})
}

// Rows with nothing to answer, such as PRs to re-request, say no "0 threads".
func TestPileWithoutThreadsSaysNoCount(t *testing.T) {
	now := time.Date(2026, 12, 23, 17, 0, 0, 0, time.Local)
	var prs []types.ViewPr
	for i := range 4 {
		pr := owedReply(fmt.Sprint(i+1), 0, now, now)
		pr.RereviewFrom = []string{"x"}
		prs = append(prs, pr)
	}
	for _, g := range buildNext(prs, "me", now, nil).Groups {
		if g.Slug != "unblock" {
			continue
		}
		if len(g.Rows) != 4 || g.Rows[0].Pile == nil {
			t.Fatalf("no pile among %d rows", len(g.Rows))
		}
		if head := g.Rows[0].Pile; head.Verb != "Re-request" || !slices.Equal(head.Facts, []string{"all opened today"}) {
			t.Errorf("pile %+v", *head)
		}
	}
}

func TestIdPartKeepsLettersAndDigitsOnly(t *testing.T) {
	// ` { / : are the neighbours of a, z, 0 and 9
	if got, want := idPart("azAZ09`{/: ·"), "azaz09------"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestPlural(t *testing.T) {
	if one, two := plural(1, "thread"), plural(2, "thread"); one != "1 thread" || two != "2 threads" {
		t.Errorf("%q, %q", one, two)
	}
}
