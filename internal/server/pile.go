package server

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chelmertz/elly/internal/points"
	"github.com/chelmertz/elly/internal/types"
)

// pileMin is how many rows asking for the same thing make a pile. Three rows
// are read faster than a line that sums them up.
const pileMin = 4

// nextPile is the line over rows of one author in one repository that need
// the same verb: it says how much there is and how new it is, and folds them.
type nextPile struct {
	Id    string
	Verb  string
	Count int
	Repo  string
	// Author is whose PRs they are.
	Author string
	Facts  []string
}

// pileKey is what the rows of a pile share. The zero key never piles.
type pileKey struct{ repo, author, verb string }

// pileKeyOf leaves out a row that asks something of its own (a tool's
// question, a tool's offered button) and every group but the two where the
// same chore repeats: "one click from done" is worth seeing row by row.
func pileKeyOf(pr types.ViewPr, turn points.Turn, row nextRow) pileKey {
	if turn.Group != points.GroupWaiting && turn.Group != points.GroupUnblock {
		return pileKey{}
	}
	if row.Ask != "" || row.Verb != turn.Verb || turn.VerbUrl != "" {
		return pileKey{}
	}
	return pileKey{pr.RepoOwner + "/" + pr.RepoName, pr.Author, turn.Verb}
}

// pileUp gathers the rows of each pile where its first row stood, fewest
// threads first, so the quickest one is on top. The others keep their order.
func pileUp(slug string, rows []nextRow, now time.Time) []nextRow {
	members := map[pileKey][]nextRow{}
	for _, r := range rows {
		if r.pile != (pileKey{}) {
			members[r.pile] = append(members[r.pile], r)
		}
	}
	out := make([]nextRow, 0, len(rows))
	for _, r := range rows {
		m := members[r.pile]
		if len(m) < pileMin {
			out = append(out, r)
			continue
		}
		if r.Anchor != m[0].Anchor {
			continue
		}
		piled := slices.Clone(m)
		slices.SortStableFunc(piled, func(a, b nextRow) int { return a.Threads - b.Threads })
		head := newPile(slug, r.pile, piled, now)
		for i := range piled {
			piled[i].PileId = head.Id
		}
		piled[0].Pile = &head
		out = append(out, piled...)
	}
	return out
}

func newPile(slug string, key pileKey, rows []nextRow, now time.Time) nextPile {
	p := nextPile{
		Id:     "pile-" + idPart(slug+"-"+key.repo+"-"+key.author+"-"+key.verb),
		Verb:   key.verb,
		Count:  len(rows),
		Repo:   rows[0].Repo,
		Author: key.author,
	}
	threads, today := 0, 0
	var oldest time.Time
	known, sameTag := true, true
	y, m, d := now.Local().Date()
	for _, r := range rows {
		threads += r.Threads
		sameTag = sameTag && r.Tag != nil && *r.Tag == *rows[0].Tag
		if r.opened.IsZero() {
			known = false
			continue
		}
		if ry, rm, rd := r.opened.Local().Date(); ry == y && rm == m && rd == d {
			today++
		}
		if oldest.IsZero() || r.opened.Before(oldest) {
			oldest = r.opened
		}
	}
	if threads > 0 {
		p.Facts = append(p.Facts, plural(threads, "thread"))
	}
	// With an opening time missing, a count or an "oldest" could be wrong.
	switch {
	case !known:
	case today == len(rows):
		p.Facts = append(p.Facts, "all opened today")
	case today > 0:
		p.Facts = append(p.Facts, strconv.Itoa(today)+" opened today")
	default:
		p.Facts = append(p.Facts, "oldest opened "+oldest.Local().Format("Jan 2"))
	}
	if sameTag {
		p.Facts = append(p.Facts, rows[0].Tag.Source+" "+rows[0].Tag.Word)
	}
	return p
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return strconv.Itoa(n) + " " + what + "s"
}

// idPart makes s safe in an id and in a CSS selector.
func idPart(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, strings.ToLower(s))
}

// openedAt is when the PR was opened, or the zero time when the stored
// answer lacks it (a row polled before the query asked).
func openedAt(pr types.ViewPr) time.Time {
	var raw struct{ CreatedAt time.Time }
	if len(pr.RawJsonResponse) == 0 || json.Unmarshal(pr.RawJsonResponse, &raw) != nil {
		return time.Time{}
	}
	return raw.CreatedAt
}
