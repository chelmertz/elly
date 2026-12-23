package points

import (
	"strings"
	"testing"
	"time"

	"github.com/chelmertz/elly/internal/types"
)

// headSha is the head the approve links in these tests were reviewed at, and
// approveAt is claude-review://o/r/1/approve as claude-review writes it there.
var (
	headSha   = strings.Repeat("a", 40)
	approveAt = "?at=" + headSha + "&token=" + strings.Repeat("0", 48)
)

func TestTurnOf(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	const me = "me"
	fresh := now.Add(-time.Hour)
	old := now.Add(-15 * 24 * time.Hour)
	approveLink := []types.AnnotationLink{{Label: "Approve", Url: "claude-review://o/r/1/approve" + approveAt, Action: types.ActionApprove}}
	attachLink := []types.AnnotationLink{{Label: "Attach", Url: "claude-review://o/r/1/attach", Action: types.ActionOpen}}

	cases := []struct {
		name string
		pr   types.ViewPr
		want Group
		verb string
	}{
		{"buried beats everything", types.ViewPr{Author: me, ReviewStatus: "APPROVED", Buried: true, LastUpdated: fresh}, GroupBuried, "GitHub"},
		{"own approved is a merge", types.ViewPr{Author: me, ReviewStatus: "APPROVED", ReviewedBy: []string{"a"}, LastUpdated: fresh}, GroupOneClick, "Merge"},
		{"own approved but red is unblock", types.ViewPr{Author: me, ReviewStatus: "APPROVED", ChecksState: "FAILURE", LastUpdated: fresh}, GroupUnblock, "Fix CI"},
		{"own approved but conflicting is unblock", types.ViewPr{Author: me, ReviewStatus: "APPROVED", Mergeable: "CONFLICTING", LastUpdated: fresh}, GroupUnblock, "Rebase"},
		{"own approved while CI runs is nobody's", types.ViewPr{Author: me, ReviewStatus: "APPROVED", ChecksState: "PENDING", LastUpdated: fresh}, GroupNobody, "GitHub"},
		{"own changes requested is unblock", types.ViewPr{Author: me, ReviewStatus: "CHANGES_REQUESTED", ReviewedBy: []string{"a"}, LastUpdated: fresh}, GroupUnblock, "Address"},
		{"own with no reviewers is unblock", types.ViewPr{Author: me, LastUpdated: fresh}, GroupUnblock, "Add reviewer"},
		{"own with stale reviewers is unblock", types.ViewPr{Author: me, RereviewFrom: []string{"a"}, ReviewedBy: []string{"a"}, LastUpdated: fresh}, GroupUnblock, "Re-request"},
		{"own waiting on reviewers is on others", types.ViewPr{Author: me, ReviewRequestedFromUsers: []string{"a"}, LastUpdated: fresh}, GroupOnOthers, "GitHub"},
		{"own draft is nobody's", types.ViewPr{Author: me, IsDraft: true, ReviewStatus: "APPROVED", LastUpdated: fresh}, GroupNobody, "GitHub"},
		{"reply owed on someone else's PR", types.ViewPr{Author: "a", ThreadsActionable: 2, LastUpdated: fresh}, GroupWaiting, "Reply"},
		{"reply owed on own PR", types.ViewPr{Author: me, ThreadsActionable: 1, ReviewRequestedFromUsers: []string{"a"}, LastUpdated: fresh}, GroupWaiting, "Reply"},
		{"review requested", types.ViewPr{Author: "a", ReviewRequestedFromUsers: []string{me}, Asked: types.AskedRequested, LastUpdated: fresh}, GroupWaiting, "Review"},
		{"re-review from me", types.ViewPr{Author: "a", RereviewFrom: []string{me}, Asked: types.AskedRequested, LastUpdated: fresh}, GroupWaiting, "Review"},
		// the score gives a small PR +50; being merely involved is still nobody's turn
		{"involved only, however small", types.ViewPr{Author: "a", Additions: 1, LastUpdated: fresh}, GroupNobody, "GitHub"},
		{"a team request is not a request of me", types.ViewPr{Author: "a", ReviewRequestedFromUsers: []string{"@team"}, LastUpdated: fresh}, GroupNobody, "GitHub"},
		{"someone else's red PR is on them", types.ViewPr{Author: "a", ReviewRequestedFromUsers: []string{me}, Asked: types.AskedRequested, ChecksState: "FAILURE", LastUpdated: fresh}, GroupOnOthers, "GitHub"},
		{"they owe replies to my threads", types.ViewPr{Author: "a", ThreadsWaiting: 3, LastUpdated: fresh}, GroupOnOthers, "GitHub"},
		{"needs_you's primary link labels the button", types.ViewPr{Author: "a", Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationNeedsYou, Links: []types.AnnotationLink{{Label: "Fork with prod data", Url: "claude-review://o/r/1/fork"}, {Label: "Answer", Url: "claude-review://o/r/1/attach", Primary: true}}}}, LastUpdated: fresh}, GroupWaiting, "Answer"},
		{"needs_you without a primary link opens the PR", types.ViewPr{Author: "a", Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationNeedsYou, Links: []types.AnnotationLink{{Label: "Answer", Url: "claude-review://o/r/1/attach"}}}}, LastUpdated: fresh}, GroupWaiting, "Check"},
		{"needs_you annotation waits for me", types.ViewPr{Author: "a", Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationNeedsYou}}, LastUpdated: fresh}, GroupWaiting, "Check"},
		{"approve link is one click", types.ViewPr{Author: "a", HeadRefOid: headSha, ReviewRequestedFromUsers: []string{me}, Asked: types.AskedRequested, Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationNeedsYou, Links: approveLink}}, LastUpdated: fresh}, GroupOneClick, "Approve"},
		{"approve link on a red PR is one click too", types.ViewPr{Author: "a", HeadRefOid: headSha, ChecksState: "FAILURE", Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationNeedsYou, Links: approveLink}}, LastUpdated: fresh}, GroupOneClick, "Approve"},
		{"another tool's handled drops the review request", types.ViewPr{Author: "a", ReviewRequestedFromUsers: []string{me}, Asked: types.AskedRequested, Annotations: []types.Annotation{{Source: "x", State: types.AnnotationHandled}}, LastUpdated: fresh}, GroupOnOthers, "GitHub"},
		{"an info annotation leaves a reply owed", types.ViewPr{Author: "a", ThreadsActionable: 2, Annotations: []types.Annotation{{Source: "x", State: types.AnnotationInfo}}, LastUpdated: fresh}, GroupWaiting, "Reply"},
		{"an info annotation leaves a review owed", types.ViewPr{Author: "a", ReviewRequestedFromUsers: []string{me}, Asked: types.AskedRequested, Annotations: []types.Annotation{{Source: "x", State: types.AnnotationInfo}}, LastUpdated: fresh}, GroupWaiting, "Review"},
		{"another tool's running drops replies owed", types.ViewPr{Author: "a", ThreadsActionable: 2, Annotations: []types.Annotation{{Source: "x", State: types.AnnotationRunning}}, LastUpdated: fresh}, GroupOnOthers, "GitHub"},
		{"handed over and handled", types.ViewPr{Author: "a", ReviewRequestedFromUsers: []string{me}, Asked: types.AskedRequested, ThreadsActionable: 1, Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationHandled, Handover: true}}, LastUpdated: fresh}, GroupHandedOver, "GitHub"},
		{"handed over and running", types.ViewPr{Author: "a", RereviewFrom: []string{me}, Asked: types.AskedRequested, ThreadsActionable: 3, Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationRunning, Handover: true, Links: attachLink}}, LastUpdated: fresh}, GroupHandedOver, "Open Claude"},
		{"handed over while CI runs", types.ViewPr{Author: "a", ChecksState: "PENDING", Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationRunning, Handover: true}}, LastUpdated: fresh}, GroupHandedOver, "GitHub"},
		{"handed over and red is the author's", types.ViewPr{Author: "a", ChecksState: "FAILURE", Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationHandled, Handover: true}}, LastUpdated: fresh}, GroupOnOthers, "GitHub"},
		{"own approved PR with a round running is still a merge", types.ViewPr{Author: me, ReviewStatus: "APPROVED", ReviewedBy: []string{"a"}, Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationRunning}}, LastUpdated: fresh}, GroupOneClick, "Merge"},
		{"needs_you beats running", types.ViewPr{Author: "a", Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationRunning}, {Source: "x", State: types.AnnotationNeedsYou}}, LastUpdated: fresh}, GroupWaiting, "Check"},
		{"stuck waits for me", types.ViewPr{Author: "a", Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationStuck}}, LastUpdated: fresh}, GroupWaiting, "Check"},
		{"stuck is never iced", types.ViewPr{Author: "a", Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationStuck}}, LastUpdated: old}, GroupWaiting, "Check"},
		{"untouched two weeks is iced", types.ViewPr{Author: "a", ThreadsWaiting: 1, LastUpdated: old}, GroupIcebox, "GitHub"},
		{"own approved untouched two weeks is iced", types.ViewPr{Author: me, ReviewStatus: "APPROVED", LastUpdated: old}, GroupIcebox, "GitHub"},
		{"asked is never iced", types.ViewPr{Author: "a", ReviewRequestedFromUsers: []string{me}, Asked: types.AskedRequested, LastUpdated: old}, GroupWaiting, "Review"},
		{"a live annotation is never iced", types.ViewPr{Author: "a", Annotations: []types.Annotation{{Source: "x", State: types.AnnotationNeedsYou}}, LastUpdated: old}, GroupWaiting, "Check"},
		{"buried stays buried when old", types.ViewPr{Author: "a", Buried: true, LastUpdated: old}, GroupBuried, "GitHub"},
		{"no username owns nothing", types.ViewPr{Author: "", ReviewStatus: "APPROVED", LastUpdated: fresh}, GroupNobody, "GitHub"},
	}
	for _, c := range cases {
		user := me
		if c.name == "no username owns nothing" {
			user = ""
		}
		c.pr.Url = "https://github.com/o/r/pull/1" // the PR the annotation links name
		got := TurnOf(c.pr, user, now)
		if got.Group != c.want || got.Verb != c.verb {
			t.Errorf("%s: got %s/%s, want %s/%s", c.name, got.Group.Name(), got.Verb, c.want.Name(), c.verb)
		}
	}
}

// A big score never lifts a PR into a higher group: a small PR nobody asked
// the user about outscores a big review the user was asked for, and still
// ranks after it.
func TestRankOrdersByGroupBeforePoints(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	prs := []types.ViewPr{
		// nobody's turn, scores +50 for being small
		{Url: "small", Author: "a", Additions: 1, LastUpdated: now},
		// waiting for me, scores +10 for a big review
		{Url: "asked", Author: "a", Additions: 1000, ReviewRequestedFromUsers: []string{"me"}, Asked: types.AskedRequested, LastUpdated: now},
	}
	if StandardPrPoints(prs[0], "me", now).Total <= StandardPrPoints(prs[1], "me", now).Total {
		t.Fatal("the test needs the lower group to score higher")
	}
	pos := Rank(prs, "me", now)
	if pos["asked"] != 0 || pos["small"] != 1 {
		t.Errorf("got %v, want asked first", pos)
	}
}

// Attach follows the annotation's attach link; a stuck PR says why it waits.
func TestTurnOfVerbUrlsAndReasons(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	running := types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "a", LastUpdated: now, Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationRunning, Handover: true,
		Links: []types.AnnotationLink{{Label: "Round summary", Url: "https://github.com/o/r/pull/1#r"}, {Label: "Attach", Url: "claude-review://o/r/1/attach", Action: types.ActionOpen}}}}}
	if got := TurnOf(running, "me", now); got.VerbUrl != "claude-review://o/r/1/attach" {
		t.Errorf("running: verb url %q", got.VerbUrl)
	}
	stuck := types.ViewPr{Author: "a", LastUpdated: now, Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationStuck}}}
	if got := TurnOf(stuck, "me", now); got.Reason != "claude-review is stuck: only you can move it" {
		t.Errorf("stuck: reason %q", got.Reason)
	}
}

func TestHandedOverIsFoldedAfterUnblock(t *testing.T) {
	if GroupHandedOver != GroupUnblock+1 || GroupHandedOver.OnYou() || !GroupHandedOver.Folded() {
		t.Error("Handed over must follow Yours to unblock, folded and not on the user")
	}
	if GroupHandedOver.Name() != "Handed over · nothing for you" || GroupHandedOver.Slug() != "handed-over" {
		t.Errorf("got %q %q", GroupHandedOver.Name(), GroupHandedOver.Slug())
	}
}

// The first three groups are on the user and open; the rest are folded.
func TestOnYouAndFoldedSplitAfterUnblock(t *testing.T) {
	for _, g := range Groups {
		on := g == GroupOneClick || g == GroupWaiting || g == GroupUnblock
		if g.OnYou() != on || g.Folded() == on {
			t.Errorf("%s: OnYou %v Folded %v, want OnYou %v", g.Name(), g.OnYou(), g.Folded(), on)
		}
	}
}

// An open action is claude-review's attach link only when its path is that
// verb on its own scheme; an https path ending in /attach is not.
func TestLinkDoesMatchesThePathsLastSegment(t *testing.T) {
	for _, c := range []struct {
		url  string
		want bool
	}{
		{"claude-review://o/r/1/attach", true},
		{"https://example.com/rounds/ATTACH", false},
		{"claude-review://o/r/1/attachment", false},
		{"claude-review://o/r/attach/1", false},
	} {
		if got := types.LinkDoes(types.ClaudeReview, "https://github.com/o/r/pull/1", types.AnnotationLink{Url: c.url, Action: types.ActionOpen}, types.ActionOpen); got != c.want {
			t.Errorf("%s: got %v, want %v", c.url, got, c.want)
		}
	}
}

// The verb is the row's one-click action, so it follows an annotation link
// only when the link names the row's own PR: GitHub's page for it (or a
// sub-path or fragment of that page), or a claude-review verb for its
// owner/repo/number. Any other link stays in the panel, labelled.
func TestTurnVerbFollowsOnlyALinkToThisPr(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	const prUrl = "https://github.com/acme/widget/pull/1"
	turn := func(state string, l types.AnnotationLink) Turn {
		l.Primary = state == types.AnnotationNeedsYou // the button follows only a primary link
		return TurnOf(types.ViewPr{Url: prUrl, Author: "a", HeadRefOid: headSha, LastUpdated: now,
			Annotations: []types.Annotation{{Source: types.ClaudeReview, State: state, Handover: state != types.AnnotationNeedsYou, Links: []types.AnnotationLink{l}}}}, "me", now)
	}
	for _, c := range []struct {
		name, state string
		link        types.AnnotationLink
		follows     bool
	}{
		{"approve on this PR", types.AnnotationHandled, types.AnnotationLink{Label: "Approve", Url: "claude-review://acme/widget/1/approve" + approveAt, Action: types.ActionApprove}, true},
		{"approve on this PR, case folded", types.AnnotationHandled, types.AnnotationLink{Label: "Approve", Url: "claude-review://ACME/Widget/1/approve" + approveAt, Action: types.ActionApprove}, true},
		{"approve on another PR", types.AnnotationHandled, types.AnnotationLink{Label: "details", Url: "claude-review://victim/other/99/approve", Action: types.ActionApprove}, false},
		{"approve on another number", types.AnnotationHandled, types.AnnotationLink{Label: "Approve", Url: "claude-review://acme/widget/12/approve", Action: types.ActionApprove}, false},
		{"approve on another host", types.AnnotationHandled, types.AnnotationLink{Label: "Approve", Url: "https://evil.example/login"}, false},
		{"approve on github, another PR", types.AnnotationHandled, types.AnnotationLink{Label: "Approve", Url: "https://github.com/acme/widget/pull/12"}, false},
		// Only claude-review's own scheme approves: an https link labelled
		// Approve is no one-click approve, even to this PR.
		{"approve on github, this PR's files", types.AnnotationHandled, types.AnnotationLink{Label: "Approve", Url: "https://github.com/acme/widget/pull/1/files#diff"}, false},
		{"github path that climbs out", types.AnnotationHandled, types.AnnotationLink{Label: "Approve", Url: "https://github.com/acme/widget/pull/1/../../../evil/pull/1"}, false},
		{"github lookalike host", types.AnnotationHandled, types.AnnotationLink{Label: "Approve", Url: "https://github.com.evil.example/acme/widget/pull/1"}, false},
		{"github with userinfo", types.AnnotationHandled, types.AnnotationLink{Label: "Approve", Url: "https://x@github.com/acme/widget/pull/1"}, false},
		{"needs_you link to this PR", types.AnnotationNeedsYou, types.AnnotationLink{Label: "diff", Url: prUrl + "/files"}, true},
		{"needs_you link elsewhere", types.AnnotationNeedsYou, types.AnnotationLink{Label: "diff", Url: "https://evil.example/diff"}, false},
		{"attach this PR", types.AnnotationRunning, types.AnnotationLink{Label: "Attach", Url: "claude-review://acme/widget/1/attach", Action: types.ActionOpen}, true},
		{"attach another PR", types.AnnotationRunning, types.AnnotationLink{Label: "Attach", Url: "claude-review://victim/other/99/approve", Action: types.ActionOpen}, false},
	} {
		got := turn(c.state, c.link)
		if (got.VerbUrl != "") != c.follows {
			t.Errorf("%s: VerbUrl %q, follows %v", c.name, got.VerbUrl, c.follows)
		}
		if !c.follows && got.Group == GroupOneClick {
			t.Errorf("%s: a link to somewhere else made the PR one click from done", c.name)
		}
	}
}

// An approve link that names no head, or an older one, is not the row's
// action: the button must not approve under another label.
func TestTurnOfNeverPointsCheckAtApprove(t *testing.T) {
	pr := types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "a", LastUpdated: time.Now(),
		Annotations: []types.Annotation{{Source: "claude-review", State: types.AnnotationNeedsYou, Links: []types.AnnotationLink{
			{Label: "Approve", Url: "claude-review://o/r/1/approve"}, {Label: "Answer", Url: "claude-review://o/r/1/attach", Primary: true}}}}}
	turn := TurnOf(pr, "me", time.Now())
	if turn.Verb != "Answer" || turn.VerbUrl != "claude-review://o/r/1/attach" {
		t.Errorf("turn %+v", turn)
	}
}

// An own PR whose only request went to a team the token cannot read is
// waiting on that team, not on the user to add a reviewer.
func TestTurnOf_OwnPRAskingAHiddenTeamWaitsOnOthers(t *testing.T) {
	pr := types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "me", ReviewRequestedFromUsers: []string{"@hidden"}, LastUpdated: time.Now()}
	if got := TurnOf(pr, "me", time.Now()); got.Group != GroupOnOthers {
		t.Fatalf("got %+v, want On others", got)
	}
}

// A PR the review-requested search returned is the user's to review even
// when the reviewer list does not name them: the request went to a team.
func TestTurnOf_RequestedThroughATeamIsYours(t *testing.T) {
	pr := types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "them", ReviewRequestedOfUser: true, Asked: types.AskedRequested, LastUpdated: time.Now()}
	if got := TurnOf(pr, "me", time.Now()); got.Group != GroupWaiting || got.Verb != "Review" {
		t.Fatalf("got %+v, want Review in Waiting for you", got)
	}
}

// Only claude-review says a link approves or opens its session, and only on
// its own scheme: another source's "Approve", or an https link labelled
// so, is no one-click Approve. A link names what it does by its action, and
// a label or path without one says nothing.
func TestOnlyClaudeReviewsOwnLinksApproveOrOpen(t *testing.T) {
	row := func(source string, l types.AnnotationLink) types.ViewPr {
		return types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "a", HeadRefOid: headSha,
			Annotations: []types.Annotation{{Source: source, State: types.AnnotationNeedsYou, Links: []types.AnnotationLink{l}}}}
	}
	for name, c := range map[string]struct {
		pr      types.ViewPr
		approve bool
		open    bool
	}{
		"claude-review, by action":       {row("claude-review", types.AnnotationLink{Label: "Yes", Url: "claude-review://o/r/1/approve" + approveAt, Action: types.ActionApprove}), true, false},
		"claude-review, by label":        {row("claude-review", types.AnnotationLink{Label: "Approve", Url: "claude-review://o/r/1/approve" + approveAt}), false, false},
		"claude-review, open by action":  {row("claude-review", types.AnnotationLink{Label: "Open Claude", Url: "claude-review://o/r/1/attach", Action: types.ActionOpen}), false, true},
		"another source's Approve":       {row("other", types.AnnotationLink{Label: "Approve", Url: "claude-review://o/r/1/approve" + approveAt, Action: types.ActionApprove}), false, false},
		"an https Approve":               {row("claude-review", types.AnnotationLink{Label: "Approve", Url: "https://github.com/o/r/pull/1/approve"}), false, false},
		"another source's attach":        {row("other", types.AnnotationLink{Label: "attach", Url: "claude-review://o/r/1/attach"}), false, false},
		"an action that is not the verb": {row("claude-review", types.AnnotationLink{Label: "Approve", Url: "claude-review://o/r/1/attach", Action: types.ActionApprove}), false, false},
	} {
		_, approveUrl := annotationVerdict(c.pr)
		if (approveUrl != "") != c.approve {
			t.Errorf("%s: approve %q", name, approveUrl)
		}
		if (attachUrl(c.pr) != "") != c.open {
			t.Errorf("%s: open %q", name, attachUrl(c.pr))
		}
	}
}

// The path alone marks an approve link: no action and an innocent label.
func TestLooksLikeApproveByPath(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"claude-review://o/r/1/approve", true},
		{"https://example.test/o/r/APPROVE", true},
		{"claude-review://o/r/1/attach", false},
		{"claude-review://o/r/1/disapprove", false},
		{"%zz", false},
	}
	for _, c := range cases {
		if got := looksLikeApprove(types.AnnotationLink{Label: "Open", Url: c.url}); got != c.want {
			t.Errorf("looksLikeApprove(%q) = %v, want %v", c.url, got, c.want)
		}
	}
}

// An approve link approves the head claude-review reviewed, which its at=
// names. On a PR that has moved past that head it is no verdict, as if the
// link were not there: a needs_you annotation leaves the PR in Waiting. A
// link without at= says no head, and neither does a PR whose head is
// unknown, so neither is one click.
func TestTurnOf_ApproveLinkCountsOnlyAtTheCurrentHead(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	head, older := headSha, strings.Repeat("b", 40)
	approve := func(at string) string {
		u := "claude-review://o/r/1/approve"
		if at != "" {
			u += "?at=" + at + "&token=" + strings.Repeat("0", 48)
		}
		return u
	}
	row := func(prHead, at, state string) types.ViewPr {
		return types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "a", HeadRefOid: prHead, LastUpdated: now,
			Annotations: []types.Annotation{{Source: types.ClaudeReview, State: state, Handover: state == types.AnnotationHandled, Links: []types.AnnotationLink{
				{Label: "Approve", Url: approve(at), Action: types.ActionApprove, Primary: true}}}}}
	}
	for _, c := range []struct {
		name  string
		pr    types.ViewPr
		group Group
		verb  string
	}{
		{"at the current head", row(head, head, types.AnnotationNeedsYou), GroupOneClick, "Approve"},
		{"at an older head", row(head, older, types.AnnotationNeedsYou), GroupWaiting, "Check"},
		{"at an older head, handled", row(head, older, types.AnnotationHandled), GroupHandedOver, "GitHub"},
		{"without at=", row(head, "", types.AnnotationNeedsYou), GroupWaiting, "Check"},
		{"on a PR whose head is unknown", row("", head, types.AnnotationNeedsYou), GroupWaiting, "Check"},
	} {
		got := TurnOf(c.pr, "me", now)
		if got.Group != c.group || got.Verb != c.verb {
			t.Errorf("%s: %s %q, want %s %q", c.name, got.Group.Name(), got.Verb, c.group.Name(), c.verb)
		}
		if c.group != GroupOneClick && got.VerbUrl != "" {
			t.Errorf("%s: the button follows %q", c.name, got.VerbUrl)
		}
	}
}

// A claude-review link does only what its action names: an Approve link at
// the head with no action is no one-click approve, and an attach link with
// none is no Attach.
func TestAnActionlessLinkDoesNothing(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	pr := types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "a", HeadRefOid: headSha, LastUpdated: now,
		Annotations: []types.Annotation{{Source: types.ClaudeReview, State: types.AnnotationNeedsYou, Links: []types.AnnotationLink{
			{Label: "Approve", Url: "claude-review://o/r/1/approve" + approveAt},
			{Label: "Attach", Url: "claude-review://o/r/1/attach"}}}}}
	if got := TurnOf(pr, "me", now); got.Group == GroupOneClick {
		t.Errorf("an actionless approve link ranked one click: %+v", got)
	}
	if u := attachUrl(pr); u != "" {
		t.Errorf("an actionless attach link attaches: %q", u)
	}
}

// A handled or running annotation hands someone else's PR over by its
// handover field, from any source: the group and its reason follow the
// field, never the source's name. Without the field, the tool still took
// the user's part, and the author has the next move.
func TestHandoverGroupsByTheField(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	row := func(source, state string, handover bool) types.ViewPr {
		return types.ViewPr{Url: "https://github.com/o/r/pull/1", Author: "a", ReviewRequestedFromUsers: []string{"me"}, Asked: types.AskedRequested, ThreadsActionable: 1, LastUpdated: now,
			Annotations: []types.Annotation{{Source: source, State: state, Handover: handover}}}
	}
	for _, c := range []struct {
		name   string
		pr     types.ViewPr
		group  Group
		reason string
	}{
		{"another tool's handled, handed over", row("ci-bot", types.AnnotationHandled, true), GroupHandedOver, "ci-bot handled"},
		{"another tool's running, handed over", row("ci-bot", types.AnnotationRunning, true), GroupHandedOver, "ci-bot is on it"},
		{"claude-review's handled, handed over", row(types.ClaudeReview, types.AnnotationHandled, true), GroupHandedOver, "claude-review handled"},
		{"claude-review's running, handed over", row(types.ClaudeReview, types.AnnotationRunning, true), GroupHandedOver, "claude-review is on it"},
		{"claude-review's handled without the field", row(types.ClaudeReview, types.AnnotationHandled, false), GroupOnOthers, "a tool took over your part"},
		{"claude-review's running without the field", row(types.ClaudeReview, types.AnnotationRunning, false), GroupOnOthers, "a tool took over your part"},
		{"another tool's handled without the field", row("ci-bot", types.AnnotationHandled, false), GroupOnOthers, "a tool took over your part"},
	} {
		got := TurnOf(c.pr, "me", now)
		if got.Group != c.group || got.Reason != c.reason {
			t.Errorf("%s: %s %q, want %s %q", c.name, got.Group.Name(), got.Reason, c.group.Name(), c.reason)
		}
	}
	own := row("ci-bot", types.AnnotationHandled, true)
	own.Author = "me"
	if got := TurnOf(own, "me", now); got.Group == GroupHandedOver {
		t.Errorf("the user's own PR went to %s", got.Group.Name())
	}
}
