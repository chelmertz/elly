package server

import (
	"context"
	"html"
	"io"
	"log/slog"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/chelmertz/elly/internal/points"
	"github.com/chelmertz/elly/internal/storage"
	"github.com/chelmertz/elly/internal/types"
)

// One PR per group, so the page has to render every group and every row.
func nextFixture(now time.Time) []types.ViewPr {
	fresh := now.Add(-time.Hour)
	pr := func(n, author string) types.ViewPr {
		return types.ViewPr{Url: "https://github.com/o/r/pull/" + n, Title: "pr " + n, Author: author, RepoOwner: "o", RepoName: "r", LastUpdated: fresh, ReviewedBy: []string{"x"}}
	}
	merge := pr("1", "me")
	merge.ReviewStatus = "APPROVED"
	review := pr("2", "a")
	review.ReviewRequestedFromUsers = []string{"me"}
	review.Asked = types.AskedRequested
	red := pr("3", "me")
	red.ChecksState = "FAILURE"
	waiting := pr("4", "me")
	waiting.ReviewRequestedFromUsers = []string{"a"}
	involved := pr("5", "a")
	iced := pr("6", "a")
	iced.LastUpdated = now.Add(-30 * 24 * time.Hour)
	buried := pr("7", "a")
	buried.Buried = true
	handedOver := pr("8", "a")
	handedOver.ReviewRequestedFromUsers = []string{"me"}
	handedOver.Asked = types.AskedRequested
	handedOver.Annotations = []types.Annotation{{Source: "claude-review", State: types.AnnotationRunning, Handover: true, Note: "started by tick"}}
	return []types.ViewPr{buried, iced, involved, waiting, red, review, merge, handedOver}
}

func renderNext(t *testing.T, data NextData) string {
	t.Helper()
	temp, err := parseNext()
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := temp.Execute(&out, data); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestNextRendersEachGroupAndRowAnchor(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	data := buildNext(nextFixture(now), "me", now, nil)
	for _, g := range data.Groups {
		if len(g.Rows) != 1 {
			t.Errorf("group %s has %d rows, want 1", g.Name, len(g.Rows))
		}
	}
	page := renderNext(t, data)
	for _, g := range points.Groups {
		heading := `<h2 class="group-head">` + g.Name()
		if g.Folded() {
			heading = `<span class="fold-name">` + g.Name() + `</span><span class="fold-count">1</span>`
		}
		if g != points.GroupOneClick && !strings.Contains(html.UnescapeString(page), heading) {
			t.Errorf("page lacks the heading %q", heading)
		}
		if !strings.Contains(page, `id="`+g.Slug()+`"`) {
			t.Errorf("page lacks the group anchor %q", g.Slug())
		}
	}
	for n := 1; n <= 8; n++ {
		id := types.Anchor("https://github.com/o/r/pull/" + string(rune('0'+n)))
		if !strings.Contains(page, `<li class="pr" id="`+id+`"`) {
			t.Errorf("page lacks the row anchor %q", id)
		}
	}
	// the first group has no heading
	if strings.Contains(page, `<h2 class="group-head">One click`) {
		t.Error("the first group rendered a heading")
	}
	if strings.Index(page, `id="one-click"`) > strings.Index(page, `id="waiting"`) {
		t.Error("groups are out of order")
	}
	if !strings.Contains(page, "3 on you") || !strings.Contains(page, "1 on others") {
		t.Errorf("stats line wrong: %s", page[strings.Index(page, `class="stats"`):][:120])
	}
}

func TestNextEscapesPrFields(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	payload := `<img src=x onerror=alert(1)>`
	pr := types.ViewPr{
		Url:         "https://github.com/o/r/pull/1",
		Title:       payload,
		Author:      payload,
		RepoOwner:   payload,
		RepoName:    payload,
		LastUpdated: now,
		Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationNeedsYou, Note: payload,
			Links: []types.AnnotationLink{{Label: payload, Url: "javascript:alert(1)"}}}},
	}
	page := renderNext(t, buildNext([]types.ViewPr{pr}, "me", now, nil))
	if strings.Contains(page, payload) {
		t.Error("next.html renders a PR field unescaped")
	}
	if !strings.Contains(page, `<span class="title" title="&lt;img src=x onerror=alert(1)&gt;">&lt;img src=x onerror=alert(1)&gt;</span>`) {
		t.Error("escaped PR title missing from the page")
	}
	if strings.Contains(page, "javascript:") {
		t.Error("an annotation link outside the allowlist reached the page")
	}
}

func TestNextVerbFollowsAnAllowedAnnotationLink(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	pr := types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "a", HeadRefOid: strings.Repeat("a", 40), LastUpdated: now,
		Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationNeedsYou,
			Links: []types.AnnotationLink{{Label: "Approve", Url: "claude-review://o/r/1/approve?at=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa&token=000000000000000000000000000000000000000000000000", Action: types.ActionApprove}}}}}
	page := renderNext(t, buildNext([]types.ViewPr{pr}, "me", now, []string{"claude-review"}))
	// The link as claude-review writes it, with its sha and token: elly
	// refused the query until 2026-11-16, and Approve was never the button.
	if !strings.Contains(page, `href="claude-review://o/r/1/approve?at=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa&amp;token=000000000000000000000000000000000000000000000000" data-latch="claude-review">Approve</a>`) {
		t.Error("the Approve verb does not follow the annotation link")
	}
	// the verb is on hover: the label is the tool's, the hover says what the
	// click runs
	if !strings.Contains(page, `title="claude-review · approve">Approve</a>`) || strings.Contains(page, `class="scheme"`) {
		t.Error("the link's verb is not on hover, or still shown beside its label")
	}
	page = renderNext(t, buildNext([]types.ViewPr{pr}, "me", now, nil))
	if strings.Contains(page, "claude-review://") {
		t.Error("a link whose scheme is no longer allowed still renders")
	}
}

func TestReasonsByWeight(t *testing.T) {
	got := reasonsByWeight([]string{"+10: small", "-100: approved", "+80: asked"})
	if strings.Join(got, "|") != "approved|asked|small" {
		t.Errorf("got %v", got)
	}
}

func TestRepoNameGetsItsOwnerOnlyWhenAmbiguous(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	prs := []types.ViewPr{
		{Url: "https://github.com/a/api/pull/1", RepoOwner: "a", RepoName: "api", LastUpdated: now},
		{Url: "https://github.com/b/api/pull/2", RepoOwner: "b", RepoName: "api", LastUpdated: now},
		{Url: "https://github.com/a/web/pull/3", RepoOwner: "a", RepoName: "web", LastUpdated: now},
	}
	repos := map[string]bool{}
	for _, g := range buildNext(prs, "me", now, nil).Groups {
		for _, r := range g.Rows {
			repos[r.Repo] = true
		}
	}
	if !repos["a/api"] || !repos["b/api"] || !repos["web"] {
		t.Errorf("got %v", repos)
	}
}

func TestWaitCountsFromTheLastActivityBySomeoneElse(t *testing.T) {
	updated := time.Date(2026, 11, 3, 11, 0, 0, 0, time.UTC)
	pr := types.ViewPr{LastUpdated: updated, RawJsonResponse: []byte(`{
		"reviews": {"edges": [{"node": {"author": {"login": "a"}, "state": "APPROVED", "submittedAt": "2026-10-30T10:00:00Z"}}]},
		"comments": {"edges": [{"node": {"author": {"login": "me"}, "updatedAt": "2026-11-02T10:00:00Z"}}]}
	}`)}
	events := prEvents(pr)
	if len(events) != 2 || events[0].What != "a approved" {
		t.Fatalf("events: %+v", events)
	}
	if got := waitSince(pr, events, "me"); !got.Equal(time.Date(2026, 10, 30, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("waitSince = %v, want the review by a, not the user's own comment", got)
	}
	if got := waitSince(types.ViewPr{LastUpdated: updated}, nil, "me"); !got.Equal(updated) {
		t.Errorf("without events: %v, want LastUpdated", got)
	}
}

// A note that needs the user is readable without opening the row, and a
// stuck PR stands out by its edge and its tag. The note is the session's own
// text, which may echo the PR, so it is escaped like any PR field.
func TestNextShowsWhatNeedsTheUserUnderTheRow(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	hostile := `the round has a question for you: <script>alert("x")</script> & "quotes"`
	row := func(n, state, note string) types.ViewPr {
		return types.ViewPr{Url: "https://github.com/o/r/pull/" + n, Author: "a", LastUpdated: now,
			Annotations: []types.Annotation{{Source: "claude-review", State: state, Note: note}}}
	}
	prs := []types.ViewPr{
		row("1", types.AnnotationNeedsYou, hostile),
		row("2", types.AnnotationStuck, "a post was refused over the limit"),
		row("3", types.AnnotationRunning, "started by a click"),
		row("4", types.AnnotationHandled, "round posted its review"),
	}
	page := renderNext(t, buildNext(prs, "me", now, nil))
	if strings.Contains(page, "<script>alert") {
		t.Fatal("an annotation note reached the page unescaped")
	}
	for _, want := range []string{
		`<div class="ask">the round has a question for you: &lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt; &amp; &#34;quotes&#34;</div>`,
		`<div class="ask">a post was refused over the limit</div>`,
		`<span class="tag stuck">claude-review stuck</span>`,
		`<div class="note">started by a click</div>`,
		`<div class="note">round posted its review</div>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	// The tag says stuck; an unexplained edge on the row did not.
	if strings.Contains(page, `class="pr stuck"`) {
		t.Error("a stuck row still has its own edge")
	}
}

func TestNextAttachVerbFollowsTheAnnotationLink(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	pr := types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "a", LastUpdated: now, ReviewRequestedFromUsers: []string{"me"}, Asked: types.AskedRequested,
		Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationRunning, Handover: true,
			Links: []types.AnnotationLink{{Label: "Attach", Url: "claude-review://o/r/1/attach", Action: types.ActionOpen}}}}}
	data := buildNext([]types.ViewPr{pr}, "me", now, []string{"claude-review"})
	if data.OnYou != 0 {
		t.Errorf("a handed-over PR counts as on the user: %d", data.OnYou)
	}
	if page := renderNext(t, data); !strings.Contains(page, `href="claude-review://o/r/1/attach" data-latch="claude-review">Open Claude</a>`) {
		t.Error("the Open Claude verb does not follow the annotation link")
	}
}

// An empty group takes no room in the list; the menu keeps its name with a
// dimmed zero that links nowhere.
func TestNextLeavesEmptyGroupsOut(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	prs := nextFixture(now)[1:] // without the buried PR
	page := renderNext(t, buildNext(prs, "me", now, nil))
	if strings.Contains(page, `id="buried"`) || strings.Contains(page, `id="buried-list"`) {
		t.Error("the empty Buried group rendered in the list")
	}
	if !strings.Contains(page, `<span class="zero"><span>Buried</span><span>0</span></span>`) {
		t.Error("the menu lacks a dimmed Buried 0")
	}
	if strings.Contains(page, `href="#buried"`) {
		t.Error("the menu links to a group that is not on the page")
	}
}

// Each folded group is one full-width toggle, and the first of them opens
// the folded block apart from the rows on the user.
func TestNextFoldedGroupsAreOneToggleRowEach(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	page := renderNext(t, buildNext(nextFixture(now), "me", now, nil))
	want := `<button type="button" class="fold" aria-expanded="false" aria-controls="handed-over-list"><span class="fold-name">Handed over · nothing for you</span><span class="fold-count">1</span></button>`
	if !strings.Contains(page, want) {
		t.Errorf("page lacks %s", want)
	}
	if strings.Count(page, `class="group folded first-folded"`) != 1 || !strings.Contains(page, `<section class="group folded first-folded" id="handed-over"`) {
		t.Error("Handed over does not open the folded block, or more than one group does")
	}
	if strings.Contains(page, ">show ") {
		t.Error("a folded heading still says show N")
	}
}

// The page follows the system theme: a light palette on :root, a dark one
// under prefers-color-scheme, each defining every colour the other does.
func TestNextHasALightAndADarkPalette(t *testing.T) {
	b, err := index.ReadFile("next.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(b)
	if !strings.Contains(page, `<meta name="color-scheme" content="light dark">`) {
		t.Error(`next.html does not declare color-scheme "light dark"`)
	}
	light, dark := colourTokens(page, ":root {"), colourTokens(page, "@media (prefers-color-scheme: dark) {")
	if len(light) == 0 || len(dark) == 0 {
		t.Fatalf("light tokens %v, dark tokens %v: want both palettes", light, dark)
	}
	for tok := range light {
		if !dark[tok] {
			t.Errorf("%s has a light colour and no dark one", tok)
		}
	}
	for tok := range dark {
		if !light[tok] {
			t.Errorf("%s has a dark colour and no light one", tok)
		}
	}
}

// colourTokens are the custom properties set to a hex colour in the block
// that starts at the first occurrence of opener.
func colourTokens(page, opener string) map[string]bool {
	i := strings.Index(page, opener)
	if i < 0 {
		return nil
	}
	block, depth := page[i:], 0
	for j, c := range block {
		if c == '{' {
			depth++
		} else if c == '}' {
			if depth--; depth == 0 {
				block = block[:j]
				break
			}
		}
	}
	toks := map[string]bool{}
	for _, m := range regexp.MustCompile(`(--[a-z0-9-]+):\s*#`).FindAllStringSubmatch(block, -1) {
		toks[m[1]] = true
	}
	return toks
}

// An add-on offers the row's action with a primary link: it replaces the
// verb, on an info row as on a needs_you one, and its target shows on hover,
// so the label cannot pass off one action as another. elly itself offers no
// Start: without the add-on, or without its scheme allowed, or with a link
// to another PR, the row keeps its own verb.
func TestNextPrimaryLinkBecomesTheVerb(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	asked := func(url string) types.ViewPr {
		return types.ViewPr{Url: url, Author: "a", LastUpdated: now, ReviewRequestedFromUsers: []string{"me"}, Asked: types.AskedRequested}
	}
	offered := asked("https://github.com/o/r/pull/1")
	offered.Annotations = []types.Annotation{{Source: "claude-review", State: types.AnnotationInfo, Links: []types.AnnotationLink{
		{Label: "Start", Url: "claude-review://o/r/1?from=elly", Primary: true},
	}}}
	plain := asked("https://github.com/o/r/pull/2")
	plain.Annotations = []types.Annotation{{Source: "claude-review", State: types.AnnotationInfo, Links: []types.AnnotationLink{
		{Label: "Session", Url: "claude-review://o/r/2/attach"},
	}}}
	elsewhere := asked("https://github.com/o/r/pull/4")
	elsewhere.Annotations = []types.Annotation{{Source: "claude-review", State: types.AnnotationInfo, Links: []types.AnnotationLink{
		{Label: "Start", Url: "claude-review://o/r/99?from=elly", Primary: true},
	}}}
	needsYou := asked("https://github.com/o/r/pull/5")
	needsYou.Annotations = []types.Annotation{{Source: "claude-review", State: types.AnnotationNeedsYou, Links: []types.AnnotationLink{
		{Label: "Start", Url: "claude-review://o/r/5?from=elly", Primary: true},
	}}}
	prs := []types.ViewPr{offered, plain, asked("https://github.com/o/r/pull/3"), elsewhere, needsYou}
	page := renderNext(t, buildNext(prs, "me", now, []string{"claude-review"}))
	if want := `href="claude-review://o/r/1?from=elly" title="claude-review · claude-review://o/r/1?from=elly" data-latch="claude-review">Start</a>`; !strings.Contains(page, want) {
		t.Errorf("page lacks %s", want)
	}
	if n := strings.Count(page, ">Start</a>"); n != 2 {
		t.Errorf("%d Start verbs, want 2: the offered row and the needs_you one, not a link to another PR", n)
	}
	if page := renderNext(t, buildNext(prs, "me", now, nil)); strings.Contains(page, ">Start</a>") {
		t.Error("Start renders although the claude-review scheme is not allowed")
	}
}

// The keyboard is page script, so it runs in a real browser: testdata/keys.mjs
// drives headless chromium over the DevTools protocol. Skipped where node or
// chromium is missing.
func TestPageKeys(t *testing.T) {
	runPageScript(t, "testdata/keys.mjs", nil)
}

// The page swaps in a change from the stream without reloading.
func TestPageLive(t *testing.T) {
	runPageScript(t, "testdata/live.mjs", NewChanges())
}

// runPageScript serves the fixture page and runs script against it in
// headless chromium; changes, when set, wires the change stream.
func runPageScript(t *testing.T, script string, changes *Changes) {
	t.Helper()
	runPageScriptOn(t, script, changes, nextFixture(time.Now()))
}

// runPageScriptOn is runPageScript on PRs of the test's own.
func runPageScriptOn(t *testing.T, script string, changes *Changes, prs []types.ViewPr) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH")
	}
	var browser string
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome"} {
		if browser, err = exec.LookPath(name); err == nil {
			break
		}
	}
	if err != nil {
		t.Skip("no chromium on PATH")
	}
	// Served by the real handler behind guard, so the page runs under its
	// CSP: a script the header does not allow fails every check.
	w := newRoutes(t, "")
	var store storage.Storage = w.store
	if changes != nil {
		store = storage.Notifying(w.store, changes.Changed)
		w.mux = routes(HttpServerConfig{Store: store, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Tracker: w.tracker, Changes: changes, AnnotationSchemes: []string{"claude-review"}})
	}
	if err := store.StorePAT("ghp_x", "me", time.Time{}); err != nil {
		t.Fatal(err)
	}
	for i := range prs {
		if prs[i].RawJsonResponse == nil {
			prs[i].RawJsonResponse = []byte("{}")
		}
	}
	if err := store.StoreRepoPrs(storage.PollTokens{Main: "ghp_x"}, prs); err != nil {
		t.Fatal(err)
	}
	for _, pr := range prs {
		for _, a := range pr.Annotations {
			a.Links = []types.AnnotationLink{}
			if err := store.PutAnnotation(pr.Url, a, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if changes != nil {
		// claude-review's offer on #6, for the page's "starting…"
		offer := types.Annotation{Source: "claude-review", State: types.AnnotationInfo, Links: []types.AnnotationLink{
			{Label: "Start", Url: "claude-review://o/r/6?from=elly", Primary: true},
		}}
		if err := store.PutAnnotation("https://github.com/o/r/pull/6", offer, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = guard(srv.Listener.Addr().String(), nil, w.mux)
	srv.Start()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute) // past cdp.mjs's own 120s, so its message wins
	defer cancel()
	out, err := exec.CommandContext(ctx, node, script, browser, srv.URL+"/").CombinedOutput()
	if err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

// Inside a group the rows follow the points order, whatever order the PRs
// came in.
func TestNextOrdersRowsByPointsInsideAGroup(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	asked := func(n string, loc int) types.ViewPr {
		return types.ViewPr{Url: "https://github.com/o/r/pull/" + n, Author: "a", Additions: loc, LastUpdated: now, ReviewRequestedFromUsers: []string{"me"}, Asked: types.AskedRequested}
	}
	data := buildNext([]types.ViewPr{asked("1", 400), asked("2", 200), asked("3", 100), asked("4", 10)}, "me", now, nil)
	var got []string
	for _, g := range data.Groups {
		for _, r := range g.Rows {
			got = append(got, r.Number)
		}
	}
	if strings.Join(got, ",") != "4,3,2,1" {
		t.Errorf("rows %v, want smallest first: 4,3,2,1", got)
	}
}

// The verb opens the PR unless an annotation names another link, and only the
// one-click group's verb is the primary button.
func TestNextVerbHrefAndPrimary(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	for _, g := range buildNext(nextFixture(now), "me", now, nil).Groups {
		for _, r := range g.Rows {
			if string(r.VerbHref) != r.Url {
				t.Errorf("%s: verb opens %q, want the PR", r.Url, r.VerbHref)
			}
			if r.VerbPrimary != (g.Slug == points.GroupOneClick.Slug()) {
				t.Errorf("%s in %s: VerbPrimary %v", r.Url, g.Slug, r.VerbPrimary)
			}
		}
	}
}

// The header counts what is on the user and on others, and how long the
// oldest wait on the user is; nothing on the user shows no wait at all.
func TestNextCountsAndOldestWait(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	prs := nextFixture(now)
	prs[5].LastUpdated = now.Add(-3 * 24 * time.Hour) // a review asked of the user
	data := buildNext(prs, "me", now, nil)
	if data.OnYou != 3 || data.OnOthers != 1 || data.OldestOnYou != "3 d" {
		t.Errorf("OnYou %d OnOthers %d OldestOnYou %q, want 3, 1, \"3 d\"", data.OnYou, data.OnOthers, data.OldestOnYou)
	}
	data = buildNext([]types.ViewPr{prs[3]}, "me", now, nil) // the user's PR, waiting on a reviewer
	if data.OnYou != 0 || data.OnOthers != 1 || data.OldestOnYou != "" {
		t.Errorf("nothing on the user: OnYou %d OnOthers %d OldestOnYou %q", data.OnYou, data.OnOthers, data.OldestOnYou)
	}
}

// The fold toggle opens on the first folded group that has rows.
func TestNextFirstFoldedSkipsEmptyGroups(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	waiting := nextFixture(now)[3]
	var first []string
	for _, g := range buildNext([]types.ViewPr{waiting}, "me", now, nil).Groups {
		if g.FirstFolded {
			first = append(first, g.Slug)
		}
	}
	if strings.Join(first, ",") != points.GroupOnOthers.Slug() {
		t.Errorf("FirstFolded on %v, want only %s", first, points.GroupOnOthers.Slug())
	}
}

func TestStateFacts(t *testing.T) {
	for _, c := range []struct {
		name string
		pr   types.ViewPr
		want string
	}{
		{"bare PR of someone else", types.ViewPr{Author: "a"}, "no checks"},
		{"everything at once", types.ViewPr{Author: "a", ReviewRequestedFromUsers: []string{"me"}, Asked: types.AskedRequested, RereviewFrom: []string{"b"}, ReviewedBy: []string{"c"},
			ChecksState: "SUCCESS", MergeStateStatus: "BEHIND", ThreadsActionable: 2, ThreadsWaiting: 1, IsDraft: true, LastPrCommenter: "d",
			Annotations: []types.Annotation{{Source: "t", State: types.AnnotationNeedsYou, Note: "look"}, {Source: "u", State: types.AnnotationHandled}}},
			"review requested: me|reviewed before the latest change: b|reviewed by c|CI green|behind the base branch|" +
				"2 threads waiting on you|1 threads waiting on others|draft|last comment by d|t: needs you|u: handled"},
		{"conflict wins over behind", types.ViewPr{Author: "me", ChecksState: "PENDING", Mergeable: "CONFLICTING", MergeStateStatus: "BEHIND"},
			"no reviewer requested|CI running|conflicts with the base branch"},
	} {
		if got := strings.Join(stateFacts(c.pr, "me"), "|"); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

// The PR's own URL is a link only when it is a GitHub PR URL: elly lists what
// the search returns, and the verb, Open and the "o" key would otherwise
// follow whatever a stored row says.
func TestNextLinksThePrOnlyWhenItIsAGithubPrUrl(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		url  string
		link bool
	}{
		{"https://github.com/o/r/pull/1", true},
		{"https://evil.example/o/r/pull/1", false},
		{"http://github.com/o/r/pull/1", false},
		{"https://github.com/o/r/pull/1/../../x", false},
	} {
		pr := types.ViewPr{Url: c.url, Author: "a", LastUpdated: now}
		data := buildNext([]types.ViewPr{pr}, "me", now, nil)
		var row nextRow
		for _, g := range data.Groups {
			for _, r := range g.Rows {
				row = r
			}
		}
		if got := row.VerbHref != "" && row.PrHref != ""; got != c.link {
			t.Errorf("%s: verb %q, open %q, want a link %v", c.url, row.VerbHref, row.PrHref, c.link)
		}
		page := renderNext(t, data)
		if !c.link && strings.Contains(page, `href="`+html.EscapeString(c.url)) {
			t.Errorf("%s: the page links it", c.url)
		}
	}
}

// A needs_you row's button is its primary link naming the PR, wherever it
// sits, under that link's own label, and the panel does not repeat it: a
// row offering Check and Open session that did the same thing read as two
// choices.
func TestNextNeedsYouButtonIsItsPrimaryLink(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	pr := types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "a", LastUpdated: now,
		Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationNeedsYou, Note: "the round has a question for you: rows?",
			Links: []types.AnnotationLink{{Label: "Fork with prod data", Url: "claude-review://o/r/1/fork"}, {Label: "Answer", Url: "claude-review://o/r/1/attach", Primary: true}, {Label: "Ignore", Url: "claude-review://o/r/1/ignore"}}}}}
	page := renderNext(t, buildNext([]types.ViewPr{pr}, "me", now, []string{"claude-review"}))
	if !strings.Contains(page, `href="claude-review://o/r/1/attach" title="claude-review · claude-review://o/r/1/attach" data-latch="claude-review">Answer</a>`) {
		t.Error("the button is not the Answer link, with its target on hover")
	}
	if strings.Count(page, "claude-review://o/r/1/attach") != 2 {
		t.Error("the panel repeats the button's link")
	}
	if !strings.Contains(page, `>Fork with prod data</a>`) || !strings.Contains(page, `>Ignore</a>`) {
		t.Error("the other links left the panel")
	}
}

// The row's number is the link to the PR on GitHub; the panel has no
// separate Open link.
func TestNextNumberLinksThePr(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	pr := types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "a", LastUpdated: now}
	page := renderNext(t, buildNext([]types.ViewPr{pr}, "me", now, nil))
	if !strings.Contains(page, `<a class="num" href="https://github.com/o/r/pull/1">#1</a>`) {
		t.Error("the number does not link the PR")
	}
	if strings.Contains(page, `<a href="https://github.com/o/r/pull/1">Open</a>`) {
		t.Error("the panel still has an Open link")
	}
}

// A title cut short on a narrow window is whole on hover.
func TestNextTitleShowsWholeOnHover(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	pr := types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "a", LastUpdated: now, Title: `long "quoted" title & more`}
	page := renderNext(t, buildNext([]types.ViewPr{pr}, "me", now, nil))
	if want := `<span class="title" title="long &#34;quoted&#34; title &amp; more">`; !strings.Contains(page, want) {
		t.Errorf("page lacks %s", want)
	}
}

// A tool's `?` link sits on the row, not in the panel; one naming another
// PR shows nowhere special.
func TestNextHelpLinkIsOnTheRow(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	pr := types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "a", LastUpdated: now,
		Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationHandled, Note: "round posted its review",
			Links: []types.AnnotationLink{{Label: "?", Url: "claude-review://o/r/1/states"}}}}}
	other := types.ViewPr{Url: "https://github.com/o/r/pull/2", Author: "a", LastUpdated: now,
		Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationHandled,
			Links: []types.AnnotationLink{{Label: "?", Url: "claude-review://o/r/9/states"}}}}}
	page := renderNext(t, buildNext([]types.ViewPr{pr, other}, "me", now, []string{"claude-review"}))
	if !strings.Contains(page, `<a class="help" href="claude-review://o/r/1/states"`) {
		t.Error("no ? on the row")
	}
	if strings.Count(page, "claude-review://o/r/1/states") != 2 { // href and its title
		t.Error("the panel repeats the ? link")
	}
	if strings.Contains(page, `class="help" href="claude-review://o/r/9/states"`) {
		t.Error("a ? naming another PR sits on the row")
	}
}

// The page carries its own icon as a data URI, which the CSP admits, so a
// browser never asks for /favicon.ico.
func TestThePageHasAnInlineIcon(t *testing.T) {
	page := renderNext(t, NextData{})
	if !strings.Contains(page, `<link rel="icon" href="data:image/svg+xml,`) {
		t.Error("the page has no inline icon")
	}
	if !strings.Contains(contentSecurityPolicy, "; img-src data:;") {
		t.Errorf("the CSP does not admit a data: icon: %s", contentSecurityPolicy)
	}
}

func TestAnnotationSourceOfNamesTheSourceHoldingTheLink(t *testing.T) {
	pr := types.ViewPr{Annotations: []types.Annotation{
		{Source: "other", Links: []types.AnnotationLink{{Url: "https://a.test/1"}}},
		{Source: "claude-review", Links: []types.AnnotationLink{{Url: "claude-review://o/r/1/approve"}}},
	}}
	if got := annotationSourceOf(pr, "claude-review://o/r/1/approve"); got != "claude-review" {
		t.Errorf("source %q, want claude-review", got)
	}
	if got := annotationSourceOf(pr, "https://none.test"); got != "" {
		t.Errorf("source %q for a link nobody holds, want none", got)
	}
}

// The row's tag and note come from the annotation that decided its group,
// whatever its source: a needs-you row never wears another tool's
// "handled", and a PR handed over to any tool shows that tool's state and
// note.
func TestNextTagComesFromTheDecidingAnnotation(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	row := func(n string, as ...types.Annotation) types.ViewPr {
		return types.ViewPr{Url: "https://github.com/o/r/pull/" + n, Author: "a", LastUpdated: now, Annotations: as}
	}
	for _, c := range []struct {
		name     string
		pr       types.ViewPr
		tag      string
		note     string
		notNotes []string
	}{
		{"claude-review needs you beside another source's handled",
			row("1", types.Annotation{Source: "a-bot", State: types.AnnotationHandled, Note: "a-bot is done"}, types.Annotation{Source: types.ClaudeReview, State: types.AnnotationNeedsYou, Note: "answer me"}),
			`<span class="tag needs-you">claude-review needs you</span>`, `<div class="ask">answer me</div>`, []string{"a-bot is done"}},
		{"another source needs you beside claude-review's handled",
			row("2", types.Annotation{Source: types.ClaudeReview, State: types.AnnotationHandled, Handover: true, Note: "Claude posted its review"}, types.Annotation{Source: "x-bot", State: types.AnnotationNeedsYou, Note: "look at this"}),
			`<span class="tag needs-you">x-bot needs you</span>`, `<div class="ask">look at this</div>`, []string{"Claude posted its review"}},
		{"handed over to another tool",
			row("3", types.Annotation{Source: "ci-bot", State: types.AnnotationRunning, Handover: true, Note: "fixing the build"}),
			`<span class="tag running">ci-bot running</span>`, `<div class="note">fixing the build</div>`, nil},
		{"the handover beats a handled without it",
			row("4", types.Annotation{Source: "a-bot", State: types.AnnotationHandled, Note: "a-bot is done"}, types.Annotation{Source: types.ClaudeReview, State: types.AnnotationRunning, Handover: true, Note: "started by tick"}),
			`<span class="tag running">claude-review running</span>`, `<div class="note">started by tick</div>`, []string{"a-bot is done"}},
	} {
		page := renderNext(t, buildNext([]types.ViewPr{c.pr}, "me", now, nil))
		if !strings.Contains(page, c.tag) || !strings.Contains(page, c.note) {
			t.Errorf("%s: page lacks %s or %s", c.name, c.tag, c.note)
		}
		if strings.Count(page, `class="tag `) != 1 {
			t.Errorf("%s: want one tag", c.name)
		}
		for _, n := range c.notNotes {
			if strings.Contains(page, n) {
				t.Errorf("%s: shows the note %q of an annotation that decided nothing", c.name, n)
			}
		}
	}
}

// Only a verb that is a claude-review link carries the page's latch; the
// PR's own GitHub link does not.
func TestNextLatchMarksOnlyClaudeReviewVerbs(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	offer := types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "a", LastUpdated: now,
		Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationInfo, Links: []types.AnnotationLink{{Label: "Start", Url: "claude-review://o/r/1?from=elly", Primary: true, Action: types.ActionStart}}}}}
	plain := types.ViewPr{Url: "https://github.com/o/r/pull/2", Author: "a", LastUpdated: now}
	data := buildNext([]types.ViewPr{offer, plain}, "me", now, []string{"claude-review"})
	for _, g := range data.Groups {
		for _, r := range g.Rows {
			want := map[string]string{offer.Url: types.ClaudeReview, plain.Url: ""}[r.Url]
			if r.Latch != want {
				t.Errorf("%s: latch %q, want %q", r.Url, r.Latch, want)
			}
		}
	}
}
