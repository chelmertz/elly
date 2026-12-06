package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/chelmertz/elly/internal/types"
)

// Limits on what another tool may write; elly renders all of it, escaped.
const (
	maxAnnotationBody = 4 << 10
	// maxAnnotationNote fits claude-review's longest note, a question of up
	// to 200 characters behind its prefix (maxQuestionNote in its outcome.go).
	maxAnnotationNote  = 300
	maxAnnotationLinks = 4
	maxLinkLabel       = 40
	maxLinkUrl         = 2048
	minAnnotationTTL   = time.Minute
	maxAnnotationTTL   = 24 * time.Hour
)

var annotationSource = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

// WriteAnnotationToken creates a fresh bearer token for annotation writes and
// stores it in a file only the user can read. It rotates on every start, so a
// leaked token dies with the process.
func WriteAnnotationToken(path string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("could not generate annotation token: %w", err)
	}
	token := hex.EncodeToString(b)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("could not create annotation token dir: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(token), 0o600); err != nil {
		return "", fmt.Errorf("could not write annotation token: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", fmt.Errorf("could not write annotation token: %w", err)
	}
	return token, nil
}

// validateAnnotation parses a PUT body and checks it against the limits. It
// returns the annotation as stored and the parsed expiry. Its errors go back
// to the writer and never quote a link: one may carry a live token.
func validateAnnotation(source, prUrl string, body io.Reader, schemes []string, now time.Time) (types.Annotation, time.Time, error) {
	var req struct {
		State string `json:"state"`
		Note  string `json:"note"`
		Links []struct {
			Label   string `json:"label"`
			Url     string `json:"url"`
			Primary bool   `json:"primary"`
			Action  string `json:"action"`
		} `json:"links"`
		ExpiresAt string `json:"expiresAt"`
		// Handover is optional, and false when left out.
		Handover bool `json:"handover"`
		// StateKey is optional; only its form is checked, never against
		// the source's graph, so a display field cannot refuse a row.
		StateKey string `json:"stateKey"`
	}
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return types.Annotation{}, time.Time{}, fmt.Errorf("invalid body: %w", err)
	}

	if !annotationSource.MatchString(source) {
		return types.Annotation{}, time.Time{}, errors.New("source must be 1-40 characters of [a-z0-9-]")
	}
	if !slices.Contains([]string{types.AnnotationHandled, types.AnnotationNeedsYou, types.AnnotationRunning, types.AnnotationStuck, types.AnnotationInfo}, req.State) {
		return types.Annotation{}, time.Time{}, errors.New("state must be handled, needs_you, running, stuck or info")
	}
	if req.Handover && req.State != types.AnnotationHandled && req.State != types.AnnotationRunning {
		return types.Annotation{}, time.Time{}, errors.New("handover only on a handled or running annotation")
	}
	if err := plainText(req.Note, maxAnnotationNote); err != nil {
		return types.Annotation{}, time.Time{}, fmt.Errorf("note: %w", err)
	}
	if err := plainText(req.StateKey, maxStateKey); err != nil {
		return types.Annotation{}, time.Time{}, fmt.Errorf("stateKey: %w", err)
	}
	if len(req.Links) > maxAnnotationLinks {
		return types.Annotation{}, time.Time{}, fmt.Errorf("at most %d links", maxAnnotationLinks)
	}
	a := types.Annotation{Source: source, State: req.State, Note: req.Note, ExpiresAt: req.ExpiresAt, Handover: req.Handover, StateKey: req.StateKey, Links: []types.AnnotationLink{}}
	primaries := 0
	for i, l := range req.Links {
		if l.Primary {
			if primaries++; primaries > 1 {
				return types.Annotation{}, time.Time{}, errors.New("at most one primary link")
			}
		}
		if err := plainText(l.Label, maxLinkLabel); err != nil {
			return types.Annotation{}, time.Time{}, fmt.Errorf("links[%d].label: %w", i, err)
		}
		if !allowedLink(l.Url, schemes) {
			return types.Annotation{}, time.Time{}, fmt.Errorf("links[%d]: https, or a scheme named in -annotation-schemes, at most %d characters", i, maxLinkUrl)
		}
		verb, ours := types.ClaudeReviewVerb(prUrl, l.Url)
		if l.Action != "" {
			want, known := types.ActionVerbs[l.Action]
			if source != types.ClaudeReview || !known || !ours || verb != want {
				return types.Annotation{}, time.Time{}, fmt.Errorf("links[%d]: an action only from claude-review, on its own link to this PR with the action's verb", i)
			}
		} else if source == types.ClaudeReview && ours {
			// Its own link to this PR says what it does by its action, so
			// the row rules below check every one: a link that names none
			// would act by nothing and pass them unchecked.
			return types.Annotation{}, time.Time{}, fmt.Errorf("links[%d]: a claude-review link to this PR names its action", i)
		}
		a.Links = append(a.Links, types.AnnotationLink{Label: l.Label, Url: l.Url, Primary: l.Primary, Action: l.Action})
	}
	if err := checkRow(a); err != nil {
		return types.Annotation{}, time.Time{}, err
	}

	expires, err := time.Parse(time.RFC3339, req.ExpiresAt)
	if err != nil {
		return types.Annotation{}, time.Time{}, fmt.Errorf("expiresAt: %w", err)
	}
	if ttl := expires.Sub(now); ttl < minAnnotationTTL || ttl > maxAnnotationTTL {
		return types.Annotation{}, time.Time{}, fmt.Errorf("expiresAt must be between %v and %v from now", minAnnotationTTL, maxAnnotationTTL)
	}
	return a, expires, nil
}

// rowRule is, for one annotation state, the actions a claude-review row may
// make primary, the actions it may offer, and whether its rows hand the PR
// over (validateAnnotation takes that on handled and running only).
type rowRule struct {
	Primary  []string `json:"primary"`
	Offered  []string `json:"offered"`
	Handover bool     `json:"handover"`
}

// claudeReviewRows are the rules claude-review's table produces, equal to
// the fixture it generates (testdata/claude-review-rows.json, a copy of its
// testdata/rows.json); TestClaudeReviewRowsMatchTheFixture holds them
// together.
var claudeReviewRows = map[string]rowRule{
	types.AnnotationHandled:  {Primary: []string{}, Offered: []string{types.ActionHelp, types.ActionOpen}, Handover: true},
	types.AnnotationInfo:     {Primary: []string{types.ActionStart}, Offered: []string{types.ActionStart}},
	types.AnnotationNeedsYou: {Primary: []string{types.ActionApprove, types.ActionOpen, types.ActionStart}, Offered: []string{types.ActionApprove, types.ActionHelp, types.ActionOpen, types.ActionStart}},
	types.AnnotationRunning:  {Primary: []string{}, Offered: []string{types.ActionHelp, types.ActionOpen}, Handover: true},
	types.AnnotationStuck:    {Primary: []string{types.ActionOpen, types.ActionStart}, Offered: []string{types.ActionHelp, types.ActionOpen, types.ActionStart}},
}

// checkRow refuses a row whose links name actions its state does not
// allow, or make one primary that may not be: a claude-review annotation
// can add a need, never one its own table does not have.
func checkRow(a types.Annotation) error {
	rule := claudeReviewRows[a.State]
	for i, l := range a.Links {
		if l.Action == "" {
			continue
		}
		if !slices.Contains(rule.Offered, l.Action) || l.Primary && !slices.Contains(rule.Primary, l.Action) {
			return fmt.Errorf("links[%d]: %s is not offered that way on a %s row", i, l.Action, a.State)
		}
	}
	return nil
}

func plainText(s string, max int) error {
	if utf8.RuneCountInString(s) > max {
		return fmt.Errorf("at most %d characters", max)
	}
	if strings.ContainsFunc(s, unicode.IsControl) {
		return errors.New("control characters are not allowed")
	}
	// Format characters (bidi overrides, zero-width ones) make text read as
	// something else than it holds.
	if strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) {
		return errors.New("format characters (bidi overrides, zero-width) are not allowed")
	}
	return nil
}

// allowedLink is checked on write and again on render, so restarting elly
// without a scheme in -annotation-schemes revokes links already stored.
func allowedLink(raw string, schemes []string) bool {
	if raw == "" || len(raw) > maxLinkUrl {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		return u.Host != ""
	}
	return scheme != "" && slices.Contains(schemes, scheme)
}

// annotationHref is the page's href for a stored link: the link itself when
// it still passes allowedLink, else "#". A custom scheme has to be passed as
// template.URL, or html/template replaces it with #ZgotmplZ.
func annotationHref(schemes []string) func(string) template.URL {
	return func(raw string) template.URL {
		if !allowedLink(raw, schemes) {
			return "#"
		}
		return template.URL(raw) //nolint:gosec // checked against the allowlist just above
	}
}

// annotationVerb shows what a custom-scheme link does, beside its label, so a
// label cannot pass off one action as another: "claude-review · approve".
func annotationVerb(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || strings.EqualFold(u.Scheme, "https") {
		return ""
	}
	segments := strings.Split(strings.Trim(u.Host+u.Path, "/"), "/")
	return u.Scheme + " · " + segments[len(segments)-1]
}

func registerAnnotationRoutes(mux *http.ServeMux, cfg HttpServerConfig) {
	authorized := func(w http.ResponseWriter, r *http.Request) bool {
		if cfg.AnnotationToken == "" {
			http.Error(w, "annotation writes are disabled: elly has no token file", http.StatusServiceUnavailable)
			return false
		}
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(cfg.AnnotationToken)) != 1 {
			http.Error(w, "missing or wrong bearer token", http.StatusUnauthorized)
			return false
		}
		return true
	}
	prUrl := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		u, err := decodePrId(r.PathValue("prUrl"))
		if err != nil {
			http.Error(w, "invalid PR ID", http.StatusBadRequest)
			return "", false
		}
		return u, true
	}

	registerHealthRoute(mux, cfg, authorized)
	registerGraphRoute(mux, cfg, authorized)

	mux.HandleFunc("PUT /api/v0/prs/{prUrl}/annotations/{source}", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r) {
			return
		}
		u, ok := prUrl(w, r)
		if !ok {
			return
		}
		a, expires, err := validateAnnotation(r.PathValue("source"), u, http.MaxBytesReader(w, r.Body, maxAnnotationBody), cfg.AnnotationSchemes, time.Now())
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "body over 4 KiB", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// A PR elly does not list yet (opened moments ago and not in the
		// search index) keeps its annotation: annotations join rows only
		// in Prs(), so it makes no row, count or turn, shows once a poll
		// lists the PR, and is purged at its expiry (24 h at most) if no
		// poll ever does.
		if err := cfg.Store.PutAnnotation(u, a, expires); err != nil {
			cfg.logger().Error("could not store annotation", "error", err)
			http.Error(w, "could not store annotation", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("DELETE /api/v0/prs/{prUrl}/annotations/{source}", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r) {
			return
		}
		u, ok := prUrl(w, r)
		if !ok {
			return
		}
		if err := cfg.Store.DeleteAnnotation(u, r.PathValue("source")); err != nil {
			cfg.logger().Error("could not delete annotation", "error", err)
			http.Error(w, "could not delete annotation", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
