package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"log/slog"

	"github.com/chelmertz/elly/internal/types"
)

var ErrClient = errors.New("github returned client error")
var ErrGithubServer = errors.New("github returned server error")
var ErrInvalidToken = errors.New("github token is invalid")

// ErrNoAccess is a token that authenticates but sees none of an owner's
// private repositories: one still waiting for the org's approval, one whose
// resource owner is another account, or one the org revoked. GitHub answers
// its searches with 200 and nothing in them.
var ErrNoAccess = errors.New("the token sees none of the owner's private repositories")

const DefaultAPIURL = "https://api.github.com"

// maxResponseBody caps what elly reads of one GitHub response. A poll of 100
// PRs is a few hundred KiB; this is room for far more, and no more.
const maxResponseBody = 32 << 20

func readBody(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxResponseBody+1))
	if err == nil && len(b) > maxResponseBody {
		return nil, fmt.Errorf("response over %d MiB", maxResponseBody>>20)
	}
	return b, err
}

// logBody is the start of an error body, for the log: enough to tell an
// HTML page from GitHub's JSON message, and never a whole response.
func logBody(b []byte) string {
	const max = 512
	if len(b) > max {
		return string(b[:max]) + "…"
	}
	return string(b)
}

// maxRateLimitWait caps how long one rate-limit answer holds polling. GitHub's
// primary limit resets hourly; a reset further out is a garbled header, and
// stored as given it stopped polling for good.
const maxRateLimitWait = time.Hour

type ErrRateLimited struct {
	UnblockedAt time.Time
}

func (e *ErrRateLimited) Error() string {
	return fmt.Sprintf("%v: rate limited, next allowed after %s", ErrClient, e.UnblockedAt)
}

type prEdgeGraphQl struct {
	Node json.RawMessage
}

type querySearchPrsInvolvingMeGraphQl struct {
	Data struct {
		Search struct {
			// IssueCount is every match; more than the edges read means the
			// search was cut short at its page.
			IssueCount int
			Edges      []prEdgeGraphQl
		}
	}
}

// prCommitNodeGraphQl is the head commit of a PR. Named rather than anonymous
// so a test can build one without restating the whole shape - adding
// StatusCheckRollup to an inline literal broke every caller at once.
type prCommitNodeGraphQl struct {
	Commit struct {
		Author struct {
			Date  string
			Email string
			Name  string
		}
		// StatusCheckRollup is github's own aggregate over every check on the
		// head commit. Only the scalar state is taken here: the per-check
		// contexts are a connection, and its node cost would multiply by the
		// 100 PRs the search returns. The failing names come from
		// fetchFailingChecks, which runs only for a PR this field says is red.
		StatusCheckRollup *struct {
			State string
		}
	}
}

type prSearchResultGraphQl struct {
	Id             string // GraphQL node id, for follow-up queries on this PR
	Url            string
	Title          string
	IsDraft        bool
	ReviewRequests struct {
		Nodes []struct {
			RequestedReviewer requestedReviewerGraphQl
		}
	}
	// Assignees count as asked: some authors assign a reviewer instead of
	// requesting a review.
	Assignees struct {
		Nodes []struct{ Login string }
	}
	ReviewDecision string
	// Mergeable is MERGEABLE, CONFLICTING or UNKNOWN; github computes the
	// merge lazily, so UNKNOWN is a normal answer shortly after a push rather
	// than an error. Neither field needs the merge-info preview Accept header
	// any more - verified against api.github.com on 2026-09-18 with only an
	// Authorization header, which is all this client sends.
	Mergeable        string
	MergeStateStatus string
	UpdatedAt        string
	Author           struct {
		Login string
	}

	Repository struct {
		Url   string
		Name  string
		Owner struct {
			Login string
		}
	}

	Additions  int
	Deletions  int
	HeadRefOid string
	Comments   struct {
		Edges []struct {
			Node prCommentGraphQl
		}
	}
	Commits struct {
		Nodes []prCommitNodeGraphQl
	}
	ReviewThreads prReviewThreadConnectionGraphQl
	Reviews       struct {
		Edges []struct {
			Node struct {
				Author struct {
					Login string
				}
				Url         string
				State       string
				SubmittedAt string
			}
		}
	}
}

// prReviewThreadConnectionGraphQl is one page of a PR's review threads; the
// search query returns the first page, queryReviewThreadsPage the rest.
type prReviewThreadConnectionGraphQl struct {
	TotalCount int
	PageInfo   struct {
		HasNextPage bool
		EndCursor   string
	}
	Edges []struct {
		Node prReviewThreadGraphQl
	}
}

// requestedReviewer is a union: a User carries login, a Team carries name, and
// a reviewer github will not disclose carries neither. Teams were unhandled
// until 2026-09-17, so in an organisation that reviews by team every PR stored
// one empty reviewer and named nobody.
type requestedReviewerGraphQl struct {
	Login string
	Name  string
}

// label returns the reviewer's name, "@"-prefixed for a team so it cannot be
// confused with a user. A node github left empty is a reviewer the token may
// not see, in practice a team in an org whose teams it cannot read: it is
// still a request, so it is labelled rather than dropped, or an own PR asking
// only that team reads as asking nobody.
func (r requestedReviewerGraphQl) label() string {
	if r.Login != "" {
		return r.Login
	}
	if r.Name != "" {
		return "@" + r.Name
	}
	return hiddenReviewer
}

// hiddenReviewer labels a requested reviewer github did not disclose.
const hiddenReviewer = "@hidden"

type prReviewThreadGraphQl struct {
	IsResolved  bool
	IsOutdated  bool
	IsCollapsed bool
	// FirstComment and LastComment are the aliases used in
	// querySearchPrs, each holding at most one comment
	FirstComment struct {
		Nodes []prReviewThreadCommentGraphQl
	}
	LastComment struct {
		Nodes []prReviewThreadCommentGraphQl
	}
}

type prReviewThreadCommentGraphQl struct {
	Author struct {
		Login string
	}
	Url               string
	CreatedAt         string // only fetched for the last comment
	Body              string // only fetched for the last comment
	AuthorAssociation string // only fetched for the last comment
	Reactions         prReviewThreadCommentReactionGraphQl
}

// prCommentGraphQl is one of a PR's last five PR-level comments.
type prCommentGraphQl struct {
	UpdatedAt string
	CreatedAt string
	Author    struct {
		Login string
	}
	Url               string
	Body              string
	AuthorAssociation string
	Reactions         prReviewThreadCommentReactionGraphQl
}

type prReviewThreadCommentReactionGraphQl struct {
	Edges []struct {
		Node struct {
			Content string
			User    struct {
				Login string
			}
		}
	}
}

func ghExpiration(expiration string, logger *slog.Logger) (time.Time, bool) {
	// I used to get offset but recently got an error due to a named TZ instead
	// - let's try both (and more in the future, when they change their minds
	// again)
	for _, layout := range []string{
		"2006-01-02 15:04:05 -0700",
		"2006-01-02 15:04:05 MST",
	} {
		t, err := time.Parse(layout, expiration)
		if err == nil {
			if t.Before(time.Now().Add(10 * 24 * time.Hour)) {
				// less than 10 days left on token, warn!
				logger.Warn("github token expires soon", slog.Time("expires", t), slog.Int("days_left", int(time.Until(t).Hours()/24)))
			}
			return t, true
		}
	}

	logger.Error("could not parse github token expiration", slog.String("expiration", expiration))
	return time.Time{}, false
}

// serverErrorRetries is how many extra attempts a 5xx gets before the caller
// is told. Github answers this query in ~7s and intermittently gives up on it
// with a 502 (nginx) or a 504 whose body literally says "Please try
// resubmitting your request"; 6 such failures were logged in one day. Without
// a retry each one costs a full backoff interval - 7m30s against a 5m poll,
// so one blip more than doubles how stale the data gets.
//
// Shrinking the query does not help and was measured rather than assumed:
// search(first:100) takes 6.9s and first:50 takes 6.7s, so the cost is
// github's search backend and not the node expansion.
const serverErrorRetries = 2

// serverErrorBackoff is the pause before each retry. Short on purpose: this
// sits inside a poll that is already late, and the failure it absorbs is one
// github recovers from in seconds.
var serverErrorBackoff = []time.Duration{1 * time.Second, 3 * time.Second}

// api is what one poll talks to github with.
type api struct {
	baseURL string
	token   string
	logger  *slog.Logger
	// tap, when set, sees every exchange before elly reads it, and answers
	// with the body elly continues with, or an error that ends the request.
	// Only a recording sets it.
	tap func(request []byte, status int, response []byte) ([]byte, error)
}

// graphqlRequest posts one query, retrying a 5xx a couple of times before
// giving up. Only 5xx is retried: a 4xx, a rate limit and a parse failure are
// all answers rather than hiccups, and repeating them helps nobody.
func graphqlRequest(baseURL string, query graphqlQuery, token string, logger *slog.Logger) ([]byte, error) {
	return api{baseURL: baseURL, token: token, logger: logger}.request(query)
}

func (a api) request(query graphqlQuery) ([]byte, error) {
	logger := a.logger
	var body []byte
	var err error
	for attempt := 0; ; attempt++ {
		body, err = a.requestOnce(query)
		if err == nil || !errors.Is(err, ErrGithubServer) || attempt >= serverErrorRetries {
			return body, err
		}
		pause := serverErrorBackoff[min(attempt, len(serverErrorBackoff)-1)]
		logger.Warn("github server error, retrying",
			slog.Int("attempt", attempt+1),
			slog.Duration("in", pause),
			slog.Any("err", err))
		githubRequestsTotal.WithLabelValues("server_error_retried").Inc()
		time.Sleep(pause)
	}
}

func (a api) requestOnce(query graphqlQuery) ([]byte, error) {
	baseURL, token, logger := a.baseURL, a.token, a.logger
	jsonBytes, err := json.Marshal(query)
	if err != nil {
		return nil, fmt.Errorf("could not marshal graphql json: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Minute)
	defer cancel()

	httpClient := &http.Client{}

	request, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/graphql", bytes.NewReader(jsonBytes))
	if err != nil {
		return nil, fmt.Errorf("could not construct github request: %w", err)
	}
	request.Header.Add("Authorization", "bearer "+token)

	logger.Debug("querying github api")
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("could not request github: %w", err)
	}
	defer response.Body.Close() //nolint:errcheck // error on close is not actionable

	if expiration := response.Header.Get("Github-Authentication-Token-Expiration"); expiration != "" {
		_, _ = ghExpiration(expiration, logger)
	}

	respBody, err := readBody(response.Body)
	if err != nil {
		return nil, fmt.Errorf("could not read github response: %w", err)
	}
	if a.tap != nil {
		if respBody, err = a.tap(jsonBytes, response.StatusCode, respBody); err != nil {
			return nil, err
		}
	}

	// 5xx bodies are not reliably json (502s come as html), so decide on
	// the status code before trying to parse anything
	if response.StatusCode >= 500 {
		logger.Warn("response", slog.Int("response_code", response.StatusCode), slog.String("body", logBody(respBody)))
		return nil, fmt.Errorf("%w: github response code %d", ErrGithubServer, response.StatusCode)
	}

	// since graphql returns 200 but still possibly errors, we need to check for
	// those somewhere, and it seems more proper to do it close to the actual request
	var errorResponse struct {
		Data   json.RawMessage
		Errors []struct {
			Type    string
			Message string
		}
	}
	jsonErr := json.Unmarshal(respBody, &errorResponse)
	if jsonErr != nil {
		return nil, fmt.Errorf("%w: json unmarshal error", ErrClient)
	}
	if len(errorResponse.Errors) > 0 {
		for _, e := range errorResponse.Errors {
			if e.Type == "RATE_LIMITED" {
				// There are a lot of complexity about "points" and trying to
				// estimate what the "cost" is, which is too hard for me to
				// grasp on this page:
				// https://docs.github.com/en/graphql/overview/rate-limits-and-query-limits-for-the-graphql-api#exceeding-the-rate-limit
				// but the specific advice on listening to the x-ratelimit-reset
				// header seems easy to follow (but they just had to complement
				// it with a retry-after header as well, so... look for both of
				// those)

				// Example of response found in logs, but note that there are
				// more properties than `error` that might look like a success
				// (HTTP's status codes are overrated?):
				//
				// {"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded for user ID 123456."}]}
				var earliestRetry time.Time
				xRateLimitReset := response.Header.Get("x-ratelimit-reset")
				if xRateLimitReset != "" {
					xRateLimitResetInt, err := strconv.ParseInt(xRateLimitReset, 10, 64)
					if err == nil {
						earliestRetry = time.Unix(xRateLimitResetInt, 0)
					}
				}
				retryAfter := response.Header.Get("retry-after")
				if retryAfter != "" {
					retryAfterInt, err := strconv.ParseInt(retryAfter, 10, 64)
					if err == nil {
						retryAfterDate := time.Now().Add(time.Duration(retryAfterInt) * time.Second)
						if retryAfterDate.After(earliestRetry) {
							earliestRetry = retryAfterDate
						}
					}
				}
				if limit := time.Now().Add(maxRateLimitWait); earliestRetry.After(limit) {
					earliestRetry = limit
				}
				if earliestRetry.IsZero() {
					logger.Warn("github rate limited, no retry time found", slog.Any("response_body_graphql_errors", errorResponse.Errors), slog.Any("response_headers", response.Header))
					return nil, fmt.Errorf("%w: github rate limited, no retry time found", ErrClient)
				} else {
					logger.Error("github rate limited", slog.Any("response_body_graphql_errors", errorResponse.Errors), slog.Time("earliest_retry", earliestRetry), slog.String("header_x-ratelimit-reset", xRateLimitReset), slog.String("header_retry-after", retryAfter))
					return nil, &ErrRateLimited{UnblockedAt: earliestRetry}
				}
			}
		}
	}

	logger.Debug("github response", slog.String("body", string(respBody)), slog.Int("status", response.StatusCode))

	if response.StatusCode == http.StatusUnauthorized {
		logger.Warn("response", slog.Int("response_code", response.StatusCode), slog.String("body", logBody(respBody)))
		return nil, fmt.Errorf("%w: %w: github response code %d", ErrClient, ErrInvalidToken, response.StatusCode)
	}
	if response.StatusCode >= 400 {
		logger.Warn("response", slog.Int("response_code", response.StatusCode), slog.String("body", logBody(respBody)))
		return nil, fmt.Errorf("%w: github response code %d", ErrClient, response.StatusCode)
	}
	// No data at all is no answer, whatever the status: GitHub says
	// {"data":null,"errors":[...]} for a query that timed out on its side.
	// Read as an empty search it would replace the stored list with
	// nothing, so it fails the request like a 5xx, and is retried like one.
	// Errors beside data are partial answers, which callers read.
	if len(errorResponse.Data) == 0 || string(errorResponse.Data) == "null" {
		logger.Warn("github answered without data", slog.Any("response_body_graphql_errors", errorResponse.Errors))
		return nil, fmt.Errorf("%w: github answered without data: %v", ErrGithubServer, errorResponse.Errors)
	}
	return respBody, nil
}

// ValidatePAT checks a PAT against GitHub: the login query, then one poll.
// Returns username, expiration time, and an error; the error is
// ErrInvalidToken only when GitHub answered 401 (bad credentials), and
// anything else is transient.
func ValidatePAT(baseURL, token string, logger *slog.Logger) (username string, expiresAt time.Time, err error) {
	username, expiresAt, err = UsernameFromPat(baseURL, token, logger)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("token authentication failed: %w", err)
	}

	// Then the query elly polls with. The token already authenticated, so
	// whatever goes wrong here is not ErrInvalidToken: a secondary rate
	// limit answers 403 or 429, a maintenance page answers 200 with HTML,
	// and treating either as a refusal deleted a working token on startup.
	_, _, err = QueryGithub(baseURL, token, username, logger)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("token validation failed: %w", err)
	}

	return username, expiresAt, nil
}

// UsernameFromPat returns the username and expiration date for the given PAT.
// The expiration time is zero if the token doesn't expire.
func UsernameFromPat(baseURL, token string, logger *slog.Logger) (username string, expiresAt time.Time, err error) {
	query := `query { viewer { login } }`
	payload := struct {
		Query string `json:"query"`
	}{
		Query: query,
	}
	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("could not marshal graphql json: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Minute)
	defer cancel()

	httpClient := &http.Client{}
	request, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/graphql", bytes.NewReader(jsonBytes))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("could not construct github request: %w", err)
	}
	request.Header.Add("Authorization", "bearer "+token)

	response, err := httpClient.Do(request)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("could not request github: %w", err)
	}
	defer response.Body.Close() //nolint:errcheck // error on close is not actionable

	if expiration := response.Header.Get("Github-Authentication-Token-Expiration"); expiration != "" {
		if parsed, ok := ghExpiration(expiration, logger); ok {
			expiresAt = parsed
		}
	}

	// Only 401 means bad credentials. GitHub answers 403 (and 429) to a
	// secondary rate limit too, so 403 is a client error the caller retries
	// later, never a reason to forget the token.
	if response.StatusCode == http.StatusUnauthorized {
		return "", time.Time{}, fmt.Errorf("%w: github response code %d", ErrInvalidToken, response.StatusCode)
	}
	if response.StatusCode >= 400 {
		if response.StatusCode < 500 {
			return "", time.Time{}, fmt.Errorf("%w: github response code %d", ErrClient, response.StatusCode)
		}
		return "", time.Time{}, fmt.Errorf("%w: github response code %d", ErrGithubServer, response.StatusCode)
	}

	respBody, err := readBody(response.Body)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("could not read github username response: %w", err)
	}

	var typedResponse struct {
		Data struct {
			Viewer struct {
				Login string
			}
		}
		Errors []struct {
			Type    string
			Message string
		}
	}
	err = json.Unmarshal(respBody, &typedResponse)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("could not unmarshal github username response: %w", err)
	}

	if len(typedResponse.Errors) > 0 {
		return "", time.Time{}, fmt.Errorf("%w: github returned errors: %v", ErrClient, typedResponse.Errors)
	}

	return typedResponse.Data.Viewer.Login, expiresAt, nil
}

var ignoredLastPrCommenters = []string{"github-actions", "vercel"}

func QueryGithub(baseURL, token string, username string, logger *slog.Logger) ([]types.ViewPr, []types.Degradation, error) {
	prs, degradations, err := queryGithub(baseURL, token, username, logger)
	if err != nil {
		var rl *ErrRateLimited
		if errors.As(err, &rl) {
			githubRequestsTotal.WithLabelValues("rate_limited").Inc()
			rateLimitEventsTotal.Inc()
		} else if errors.Is(err, ErrGithubServer) {
			githubRequestsTotal.WithLabelValues("server_error").Inc()
		} else {
			githubRequestsTotal.WithLabelValues("client_error").Inc()
		}
		return nil, nil, err
	}
	githubRequestsTotal.WithLabelValues("success").Inc()
	return prs, degradations, nil
}

func queryGithub(baseURL, token string, username string, logger *slog.Logger) ([]types.ViewPr, []types.Degradation, error) {
	return api{baseURL: baseURL, token: token, logger: logger}.poll(username)
}

func (a api) poll(username string) ([]types.ViewPr, []types.Degradation, error) {
	logger := a.logger
	// Keyed by Kind so one refusal repeated across every red PR is reported once.
	degradations := map[string]types.Degradation{}

	// Using json.RawMessage for the response, so that we can store the raw
	// JSON (not the parsed response) of each PR, for debugging reasons.
	// Debugging > efficiency, in this case.
	search := func(qualifier string) ([]prEdgeGraphQl, bool, error) {
		respBody, err := a.request(querySearchPrs(qualifier, username))
		if err != nil {
			return nil, false, err
		}
		var rawResponse querySearchPrsInvolvingMeGraphQl
		if err := json.Unmarshal(respBody, &rawResponse); err != nil {
			return nil, false, fmt.Errorf("could not unmarshal github response: %w", err)
		}
		s := rawResponse.Data.Search
		return s.Edges, s.IssueCount <= len(s.Edges), nil
	}

	edges, _, err := search(qualifierInvolves)
	if err != nil {
		return nil, nil, fmt.Errorf("could not query github for PRs: %w", err)
	}

	// A PR can match both searches; the loop below keeps the first sighting.
	// Losing this search costs only the PRs we have never spoken on, so it is
	// reported rather than allowed to sink the whole poll.
	requested, requestsComplete, err := search(qualifierReviewRequested)
	// Whether "not returned by that search" may be read as "not asked".
	requestsKnown := err == nil && requestsComplete
	if err == nil && !requestsComplete {
		degradations["review_requests_unreadable"] = types.Degradation{
			Kind:    "review_requests_unreadable",
			Message: "The search for review requests matched more PRs than one page holds.",
			Remedy:  "PRs past the page keep whether you were asked as of the last full poll.",
			Seen:    time.Now(),
		}
	}
	if err != nil {
		// Rate limiting is the one failure that must not be absorbed: the
		// caller backs off on it, and a degradation would keep the poll
		// hammering github at full cadence.
		var rl *ErrRateLimited
		if errors.As(err, &rl) {
			return nil, nil, fmt.Errorf("could not query github for review requests: %w", err)
		}
		logger.Warn("could not query github for review requests", slog.Any("err", err))
		degradations["review_requests_unreadable"] = types.Degradation{
			Kind:    "review_requests_unreadable",
			Message: "Could not search for review requests: " + err.Error(),
			Remedy: "The list is missing any PR you were asked to review but have never commented on. " +
				"Every other PR is unaffected. This usually clears on the next poll.",
			Seen: time.Now(),
		}
	}
	// Only this search knows the user was asked through a team: the
	// request names the team, and the node is empty when the token cannot
	// read the org's teams.
	requestedOfUser := make(map[string]bool, len(requested))
	for _, e := range requested {
		var pr struct{ Url string }
		if json.Unmarshal(e.Node, &pr) == nil {
			requestedOfUser[pr.Url] = true
		}
	}
	edges = append(edges, requested...)

	viewPrs := make([]types.ViewPr, 0)
	seen := make(map[string]bool, len(edges))
	ownNodeIds := make(map[string]string, len(edges))

	for _, prEdge := range edges {
		var pr prSearchResultGraphQl
		err = json.Unmarshal(prEdge.Node, &pr)
		if err != nil {
			return nil, nil, fmt.Errorf("could not re-marshal github PR, to store raw json for debugging (url=%s): %w", pr.Url, err)
		}
		if seen[pr.Url] {
			continue
		}
		seen[pr.Url] = true
		reviewStatus := pr.ReviewDecision

		updatedAt, err := time.Parse(time.RFC3339, pr.UpdatedAt)
		if err != nil {
			// not really a fatal error, just log it
			logger.Warn("could not parse time", slog.String("updatedAt", pr.UpdatedAt), slog.String("pr_url", pr.Url))
			updatedAt = time.Time{}
		}

		lastPrCommenter := ""
		for _, c := range pr.Comments.Edges {
			if slices.Contains(ignoredLastPrCommenters, c.Node.Author.Login) {
				continue
			}
			lastPrCommenter = c.Node.Author.Login
		}

		threadsComplete := true
		if err := a.fetchRemainingReviewThreads(&pr); err != nil {
			threadsComplete = false
			// the poll goes on with what the search returned; the count for
			// this PR is a lower bound until the next poll succeeds
			logger.Warn("could not fetch all review threads", slog.String("pr_url", pr.Url), slog.Any("err", err))
		}
		threadsActionable, threadsWaiting := actionableThreads(pr, username)

		reviewUsers := make([]string, 0)
		for _, u := range pr.ReviewRequests.Nodes {
			if label := u.RequestedReviewer.label(); label != "" {
				reviewUsers = append(reviewUsers, label)
			}
		}
		rereview := rereviewFrom(pr, username, threadsActionable)

		for _, a := range pr.Reviews.Edges {
			// For some reason, the "Reviews" graph can contain a separate
			// approval that is _not_ registered as the ReviewDecision,
			// something that went unnoticed for ~5 months of using this API.
			//
			// Note that the general "reviewDecision" can be "CHANGES_REQUESTED"
			// which weighs higher. Only set "APPROVED" if the reviewDecision is
			// empty.
			if a.Node.State == "APPROVED" && reviewStatus == "" {
				reviewStatus = "APPROVED"
				break
			}
		}

		// CI state on the head commit. The rollup scalar rides along with the
		// search query; the failing names cost a follow-up, so that is only
		// paid when the rollup already says the PR is red.
		checksState := ""
		if len(pr.Commits.Nodes) > 0 && pr.Commits.Nodes[0].Commit.StatusCheckRollup != nil {
			checksState = strings.ToUpper(pr.Commits.Nodes[0].Commit.StatusCheckRollup.State)
		}
		var checksFailing []string
		checksComplete := true
		if checksState == "FAILURE" || checksState == "ERROR" {
			var degraded *types.Degradation
			checksFailing, checksComplete, degraded = a.fetchFailingChecks(pr.Id, pr.Url)
			if degraded != nil {
				degradations[degraded.Kind] = *degraded
			}
			// The rollup says red, so at least one check failed. Coming back
			// with no names means they could not be read, not that there are
			// none - never let that render as "red, 0 failing checks".
			if len(checksFailing) == 0 {
				checksComplete = false
			}
		}

		viewPr := types.ViewPr{
			ReviewStatus:             reviewStatus,
			Url:                      pr.Url,
			Title:                    pr.Title,
			Author:                   pr.Author.Login,
			RepoName:                 pr.Repository.Name,
			RepoOwner:                pr.Repository.Owner.Login,
			RepoUrl:                  pr.Repository.Url,
			IsDraft:                  pr.IsDraft,
			LastUpdated:              updatedAt,
			LastPrCommenter:          lastPrCommenter,
			ThreadsActionable:        threadsActionable,
			ThreadsWaiting:           threadsWaiting,
			Additions:                pr.Additions,
			Deletions:                pr.Deletions,
			ReviewRequestedFromUsers: reviewUsers,
			RereviewFrom:             rereview,
			ReviewedBy:               reviewedBy(pr, username),
			ChecksState:              checksState,
			ChecksFailing:            checksFailing,
			ChecksComplete:           checksComplete,
			HeadRefOid:               pr.HeadRefOid,
			ReviewRequestedOfUser:    requestedOfUser[pr.Url],
			Asked:                    asked(pr.Author.Login, username, requestedOfUser[pr.Url], requestsKnown, reviewUsers, assigneeLogins(pr)),
			Mentions:                 mentions(pr, username),
			MentionsReadable:         threadsComplete,
			RawJsonResponse:          withoutBodies(prEdge.Node),
		}
		logger.Debug("fetched a pr", slog.Any("pr", viewPr))
		viewPrs = append(viewPrs, viewPr)
		if pr.Author.Login == username {
			ownNodeIds[pr.Url] = pr.Id
		}
	}

	// Mergeability is a follow-up rather than a field on the search above, and
	// the reason is response time rather than node cost. Asking for mergeable
	// makes github compute a merge commit for every PR the search returns
	// inline, which took the 100-PR query from ~6.3s to ~10.5s - over the
	// budget it is killed at. Measured 2026-09-18: three of six runs came back
	// 502 or 504 with the field, six of six succeeded without it, and this
	// batched follow-up over 26 PRs answered in ~3s every time. The cliff is
	// per request, so two requests well under it beat one over it.
	//
	// Only our own PRs are asked about. A conflict is the author's to rebase,
	// so on someone else's PR the answer would score nothing and change no
	// advice.
	if len(ownNodeIds) > 0 {
		merge := a.fetchMergeability(ownNodeIds)
		for i := range viewPrs {
			if m, ok := merge[viewPrs[i].Url]; ok {
				viewPrs[i].Mergeable = m.Mergeable
				viewPrs[i].MergeStateStatus = m.MergeStateStatus
			}
		}
	}

	out := make([]types.Degradation, 0, len(degradations))
	for _, d := range degradations {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return viewPrs, out, nil
}

func assigneeLogins(pr prSearchResultGraphQl) []string {
	logins := make([]string, 0, len(pr.Assignees.Nodes))
	for _, a := range pr.Assignees.Nodes {
		logins = append(logins, a.Login)
	}
	return logins
}

// reviewedBy names everyone but the user and bots who submitted a review, in
// the order they first did.
// asked is whether the user owes the PR a review: never on their own PR;
// requested when the review-requested search returned it (by name or
// through a team), the reviewer list names them or they are assigned, logins
// compared without case; not asked only when that search read every match. Otherwise ""
// (unknown): the reviewer list cannot name a team, so its silence proves
// nothing, and storage keeps the last poll's value.
func asked(author, username string, requestedOfUser, requestsComplete bool, reviewers, assignees []string) string {
	isMe := func(r string) bool { return strings.EqualFold(r, username) }
	switch {
	case username == "" || strings.EqualFold(author, username):
		return types.AskedNotAsked
	case requestedOfUser || slices.ContainsFunc(reviewers, isMe) || slices.ContainsFunc(assignees, isMe):
		return types.AskedRequested
	case requestsComplete:
		return types.AskedNotAsked
	}
	return ""
}

func reviewedBy(pr prSearchResultGraphQl, myUsername string) []string {
	out := []string{}
	for _, r := range pr.Reviews.Edges {
		login := r.Node.Author.Login
		if login == myUsername || login == "" || strings.HasSuffix(login, "[bot]") || slices.Contains(ignoredLastPrCommenters, login) || slices.Contains(out, login) {
			continue
		}
		out = append(out, login)
	}
	return out
}

// rereviewFrom names the reviewers of the user's own PR who should be asked
// to look again: they left a non-approving review, the user has since
// pushed or replied, every thread is answered, and no re-review has been
// requested. Github shows such a PR as simply "review required", and the
// reviewer has no signal that the ball came back to them. Drafts are left
// out: a draft is not asking for review.
func rereviewFrom(pr prSearchResultGraphQl, myUsername string, threadsActionable int) []string {
	if pr.Author.Login != myUsername || pr.IsDraft || threadsActionable > 0 {
		return []string{}
	}
	myLast := time.Time{}
	bump := func(s string) {
		if t, err := time.Parse(time.RFC3339, s); err == nil && t.After(myLast) {
			myLast = t
		}
	}
	for _, c := range pr.Commits.Nodes {
		bump(c.Commit.Author.Date) // commits on my PR are taken as mine
	}
	for _, c := range pr.Comments.Edges {
		if c.Node.Author.Login == myUsername {
			bump(c.Node.UpdatedAt)
		}
	}
	for _, t := range pr.ReviewThreads.Edges {
		for _, c := range t.Node.LastComment.Nodes {
			if c.Author.Login == myUsername {
				bump(c.CreatedAt)
			}
		}
	}
	if myLast.IsZero() {
		return []string{}
	}
	requested := make(map[string]bool)
	for _, u := range pr.ReviewRequests.Nodes {
		if label := u.RequestedReviewer.label(); label != "" {
			requested[label] = true
		}
	}
	// the latest review per reviewer decides; reviews come oldest first
	latest := make(map[string]struct {
		state string
		at    time.Time
	})
	var order []string
	for _, r := range pr.Reviews.Edges {
		login := r.Node.Author.Login
		if login == myUsername || login == "" || strings.HasSuffix(login, "[bot]") || slices.Contains(ignoredLastPrCommenters, login) {
			continue
		}
		at, err := time.Parse(time.RFC3339, r.Node.SubmittedAt)
		if err != nil {
			continue
		}
		if _, seen := latest[login]; !seen {
			order = append(order, login)
		}
		latest[login] = struct {
			state string
			at    time.Time
		}{r.Node.State, at}
	}
	out := make([]string, 0)
	for _, login := range order {
		l := latest[login]
		if (l.state == "COMMENTED" || l.state == "CHANGES_REQUESTED") && l.at.Before(myLast) && !requested[login] {
			out = append(out, login)
		}
	}
	return out
}

func userReactedToComment(reactions prReviewThreadCommentReactionGraphQl, username string) bool {
	for _, r := range reactions.Edges {
		if r.Node.User.Login == username {
			return true
		}
	}
	return false
}

func someoneElseReactedToComment(reactions prReviewThreadCommentReactionGraphQl, username string) bool {
	for _, r := range reactions.Edges {
		if r.Node.User.Login != username {
			return true
		}
	}
	return false
}

func actionableThreads(pr prSearchResultGraphQl, myUsername string) (actionable int, waiting int) {
	ownPr := pr.Author.Login == myUsername
	for _, t := range pr.ReviewThreads.Edges {
		if t.Node.IsCollapsed || t.Node.IsResolved {
			continue
		}

		if len(t.Node.FirstComment.Nodes) == 0 || len(t.Node.LastComment.Nodes) == 0 {
			// the types say this is possible, I haven't seen it in the wild though
			continue
		}

		lastComment := t.Node.LastComment.Nodes[0]
		lastCommenter := lastComment.Author.Login
		iCommentedLast := lastCommenter == myUsername
		iReactedToLastComment := userReactedToComment(lastComment.Reactions, myUsername)

		if t.Node.IsOutdated {
			// A push moved the commented lines. The usual answer to a review
			// comment is exactly that push plus "done" in the thread, so a
			// thread we started still counts when someone else has the last
			// word; every other outdated thread stays out.
			starter := t.Node.FirstComment.Nodes[0].Author.Login
			if starter == myUsername && !iCommentedLast && !iReactedToLastComment {
				actionable++
			}
			continue
		}

		someoneElseReactedMyLastComment := iCommentedLast && someoneElseReactedToComment(lastComment.Reactions, myUsername)

		if ownPr && !iCommentedLast && !iReactedToLastComment {
			// someone else commented last, and this is our pr, and we haven't
			// acknowledged it yet with a reaction (emoji)
			actionable++
			continue
		}

		if ownPr && someoneElseReactedMyLastComment {
			// we commented last, and this is our pr, and they reacted to it
			// (thumbs up etc.) acknowledged it yet
			actionable++
			continue
		}

		if !ownPr && lastCommenter == myUsername {
			// we have the currently last word, the owner should reply or resolve the thread
			waiting++
			continue
		}

		threadStarter := t.Node.FirstComment.Nodes[0].Author.Login
		if threadStarter == myUsername && !iCommentedLast && !iReactedToLastComment {
			// we started the thread, and it's still open (and someone else has
			// the last word), and we haven't acknowledged it yet with a
			// reaction (emoji)
			actionable++
			continue
		}

		// not recorded so far: someone else started the thread, we
		// commented in the middle and someone else has the last word
	}

	return
}

// firstReviewThreadsPage is how many review threads the search query carries
// per PR. Github prices a query by the product of nested first/last
// arguments, so this is multiplied by 100 PRs, 2 comments and 7 reactions;
// keep it small and let the per-PR follow-up pay for big PRs only.
const firstReviewThreadsPage = "15"

// reviewThreadPageSize is the page size of the per-PR follow-up query, whose
// cost is not multiplied by the PR count.
const reviewThreadPageSize = "100"

// maxReviewThreadPages bounds the follow-up loop: 10 pages of 100 threads is
// far beyond any PR seen; past it the count is logged as truncated.
const maxReviewThreadPages = 10

// checkContextPageSize is the page size of the per-PR failing-checks query.
// Like the review-thread follow-up its cost is not multiplied by the PR count,
// because it runs only for a PR whose rollup state is already FAILURE.
const checkContextPageSize = "100"

// maxCheckContextPages bounds that loop. One backend PR at work carries 138
// contexts; ten pages is far beyond anything seen, and past it the names are
// reported as a lower bound while the state stays authoritative.
const maxCheckContextPages = 10

// mergeabilityBatchSize caps how many PRs one mergeability request asks about.
// The field is expensive per PR - github computes a merge commit for each -
// and it was exactly that cost inline in the 100-PR search that pushed the
// query past its response-time budget. 40 answered in ~3s against 26 real PRs
// with headroom to spare; raising it walks back toward the same cliff.
const mergeabilityBatchSize = 40

// failedConclusions are the check conclusions that mean "this is red". CANCELLED
// is included deliberately: a cancelled required check blocks a merge exactly
// like a failing one, and reading it as "not failing" is how a red PR gets
// reported as ready for review.
var failedConclusions = map[string]bool{
	"FAILURE": true, "ERROR": true, "TIMED_OUT": true,
	"CANCELLED": true, "ACTION_REQUIRED": true, "STARTUP_FAILURE": true,
}

// queryFailingChecks names the failing checks on one PR's head commit, by node
// id the way queryReviewThreadsPage does. It is only ever called for a PR whose
// statusCheckRollup state is already FAILURE.
func queryFailingChecks(prNodeId, after string) graphqlQuery {
	var cursor any // null asks for the first page
	if after != "" {
		cursor = after
	}
	return graphqlQuery{Query: failingChecksQuery, Variables: map[string]any{"id": prNodeId, "after": cursor}}
}

const failingChecksQuery = `query($id: ID!, $after: String) {
  node(id: $id) {
    ... on PullRequest {
      commits(last: 1) {
        nodes {
          commit {
            statusCheckRollup {
              contexts(first: ` + checkContextPageSize + `, after: $after) {
                totalCount
                pageInfo { hasNextPage endCursor }
                nodes {
                  __typename
                  ... on CheckRun { name conclusion status }
                  ... on StatusContext { context state }
                }
              }
            }
          }
        }
      }
    }
  }
}`

// checkContext is one entry of a statusCheckRollup, flattened across the two
// shapes github uses: CheckRun (actions) carries name/conclusion, StatusContext
// (external reporters like buildkite) carries context/state.
type checkContext struct {
	TypeName   string `json:"__typename"`
	Name       string
	Conclusion string
	Status     string
	Context    string
	State      string
}

func (c checkContext) label() string {
	if c.Name != "" {
		return c.Name
	}
	if c.Context != "" {
		return c.Context
	}
	return "(unnamed check)"
}

func (c checkContext) failed() bool {
	verdict := c.Conclusion
	if verdict == "" {
		verdict = c.State
	}
	return failedConclusions[strings.ToUpper(verdict)]
}

// fetchFailingChecks returns the names of the failing checks on a PR, and
// whether the list is complete. A PR with more contexts than maxCheckContextPages
// covers returns what it read plus false, so a caller can say "at least N"
// rather than silently under-reporting - the exact failure this whole column
// exists to prevent.
// mergeInfo is github's answer for one PR: whether the branch still merges
// into its base, and the richer state behind the merge button.
type mergeInfo struct {
	Mergeable        string
	MergeStateStatus string
}

// fetchMergeability asks for mergeability in batches, keyed by PR url. An
// unanswered PR is simply absent from the result, which leaves its fields
// empty - "not known", the same thing github's own UNKNOWN means - rather than
// asserting that it merges cleanly.
func (a api) fetchMergeability(urlsToNodeIds map[string]string) map[string]mergeInfo {
	logger := a.logger
	out := make(map[string]mergeInfo, len(urlsToNodeIds))
	nodeIdToUrl := make(map[string]string, len(urlsToNodeIds))
	ids := make([]string, 0, len(urlsToNodeIds))
	for url, id := range urlsToNodeIds {
		nodeIdToUrl[id] = url
		ids = append(ids, id)
	}
	// Stable order so a failing batch is the same batch on the next poll, and
	// so the tests can predict what goes in which request.
	sort.Strings(ids)

	for start := 0; start < len(ids); start += mergeabilityBatchSize {
		end := min(start+mergeabilityBatchSize, len(ids))
		body, err := a.request(queryMergeability(ids[start:end]))
		if err != nil {
			// Deliberately not a Degradation: unlike the Checks permission this
			// is transient, and a banner that appears and clears on alternating
			// polls teaches people to ignore banners.
			logger.Warn("could not fetch mergeability", slog.Int("batch_size", end-start), slog.Any("err", err))
			continue
		}
		var page struct {
			Data struct {
				Nodes []struct {
					Id               string
					Mergeable        string
					MergeStateStatus string
				}
			}
		}
		if err := json.Unmarshal(body, &page); err != nil {
			logger.Warn("could not parse mergeability", slog.Any("err", err))
			continue
		}
		for _, n := range page.Data.Nodes {
			if url, ok := nodeIdToUrl[n.Id]; ok {
				out[url] = mergeInfo{Mergeable: n.Mergeable, MergeStateStatus: n.MergeStateStatus}
			}
		}
	}
	return out
}

func queryMergeability(nodeIds []string) graphqlQuery {
	return graphqlQuery{Query: mergeabilityQuery, Variables: map[string]any{"ids": nodeIds}}
}

const mergeabilityQuery = `query($ids: [ID!]!) {
  nodes(ids: $ids) {
    ... on PullRequest {
      id
      mergeable
      mergeStateStatus
    }
  }
}`

func (a api) fetchFailingChecks(prNodeId, prUrl string) ([]string, bool, *types.Degradation) {
	logger := a.logger
	var failing []string
	cursor := ""
	for pages := 0; pages < maxCheckContextPages; pages++ {
		body, err := a.request(queryFailingChecks(prNodeId, cursor))
		if err != nil {
			logger.Warn("could not fetch failing checks", slog.String("pr_url", prUrl), slog.Any("err", err))
			return failing, false, nil
		}
		var page struct {
			Data struct {
				Node struct {
					Commits struct {
						Nodes []struct {
							Commit struct {
								StatusCheckRollup *struct {
									Contexts struct {
										TotalCount int
										PageInfo   struct {
											HasNextPage bool
											EndCursor   string
										}
										Nodes []checkContext
									}
								}
							}
						}
					}
				}
			}
		}
		if err := json.Unmarshal(body, &page); err != nil {
			logger.Warn("could not parse failing checks", slog.String("pr_url", prUrl), slog.Any("err", err))
			return failing, false, nil
		}
		// GraphQL reports per-field failures in a top-level "errors" array while
		// still answering 200 with nulls in place of the nodes it refused. A
		// fine-grained PAT does exactly that, and cannot be fixed by granting
		// anything, since github offers "Checks" to Github Apps only: the rollup
		// state resolves, every context comes back null, and the response is
		// otherwise indistinguishable from a PR with nothing failing. Reporting
		// that as a complete, empty list is a lie about a red PR, so it is
		// reported as incomplete instead.
		var envelope struct {
			Errors []struct {
				Type    string
				Message string
			}
		}
		if err := json.Unmarshal(body, &envelope); err == nil && len(envelope.Errors) > 0 {
			// Debug, not Warn: a fine-grained token hits this for every red PR
			// on every poll, and the refresh loop already says so once.
			logger.Debug("github refused some check contexts",
				slog.String("pr_url", prUrl),
				slog.String("type", envelope.Errors[0].Type),
				slog.String("message", envelope.Errors[0].Message),
				slog.String("hint", "github restricts the Checks permission to Github Apps; only a classic token with the repo scope names an Actions job"))
			degraded := &types.Degradation{
				Kind:    types.DegradationChecksUnreadable,
				Message: "Github refuses to name the failing checks: " + envelope.Errors[0].Message,
				Seen:    time.Now(),
			}
			if envelope.Errors[0].Type == "FORBIDDEN" {
				degraded.Remedy = "Github restricts the \"Checks\" permission to Github Apps, so a fine-grained " +
					"token cannot be granted it and cannot name a failing Actions job. Swap in a classic " +
					"token with the \"repo\" scope to see the names, at the cost of a far broader token. " +
					"Red or green is correct either way. External reporters such as buildkite are named " +
					"already, through \"Commit statuses\"."
			}
			return failing, false, degraded
		}
		if len(page.Data.Node.Commits.Nodes) == 0 || page.Data.Node.Commits.Nodes[0].Commit.StatusCheckRollup == nil {
			return failing, true, nil
		}
		contexts := page.Data.Node.Commits.Nodes[0].Commit.StatusCheckRollup.Contexts
		for _, c := range contexts.Nodes {
			if c.failed() {
				failing = append(failing, c.label())
			}
		}
		if !contexts.PageInfo.HasNextPage {
			return failing, true, nil
		}
		cursor = contexts.PageInfo.EndCursor
	}
	logger.Warn("failing checks truncated", slog.String("pr_url", prUrl), slog.Int("found", len(failing)))
	return failing, false, nil
}

// reviewThreadFields are the review thread fields both queries fetch. Only
// the first comment's author and the last comment's author and reactions are
// inspected (aliases are matched by field name in prReviewThreadGraphQl).
const reviewThreadFields = `
                isResolved
                isOutdated
                isCollapsed
                firstComment: comments(first: 1) {
                  nodes {
                    author {
                      login
                    }
                  }
                }
                lastComment: comments(last: 1) {
                  nodes {
                    author {
                      login
                    }
                    url
                    createdAt
                    body
                    authorAssociation
                    reactions(first: 7) {
                        edges {
                            node {
                                content
                                user {
                                    login
                                }
                            }
                        }
                    }
                  }
                }`

// queryReviewThreadsPage fetches one more page of a PR's review threads.
func queryReviewThreadsPage(prID, after string) graphqlQuery {
	return graphqlQuery{Query: reviewThreadsPageQuery, Variables: map[string]any{"id": prID, "after": after}}
}

const reviewThreadsPageQuery = `query($id: ID!, $after: String) {
  node(id: $id) {
    ... on PullRequest {
      reviewThreads(first: ` + reviewThreadPageSize + `, after: $after) {
        totalCount
        pageInfo {
          hasNextPage
          endCursor
        }
        edges {
          node {` + reviewThreadFields + `
          }
        }
      }
    }
  }
}`

// fetchRemainingReviewThreads appends the pages after the first to
// pr.ReviewThreads.Edges, so actionableThreads sees every thread. Before
// this, a PR with more than one page of threads (80 on one PR seen
// 2026-09-08) had its newest threads, which come last, silently ignored,
// and reported zero actionable threads.
func (a api) fetchRemainingReviewThreads(pr *prSearchResultGraphQl) error {
	logger := a.logger
	pages := 0
	for pr.ReviewThreads.PageInfo.HasNextPage {
		if pages == maxReviewThreadPages {
			logger.Warn("review threads truncated", slog.String("pr_url", pr.Url), slog.Int("fetched", len(pr.ReviewThreads.Edges)), slog.Int("total", pr.ReviewThreads.TotalCount))
			return nil
		}
		pages++
		body, err := a.request(queryReviewThreadsPage(pr.Id, pr.ReviewThreads.PageInfo.EndCursor))
		if err != nil {
			return fmt.Errorf("review threads page %d of %s: %w", pages+1, pr.Url, err)
		}
		var page struct {
			Data struct {
				Node struct {
					ReviewThreads prReviewThreadConnectionGraphQl
				}
			}
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return fmt.Errorf("review threads page %d of %s: %w", pages+1, pr.Url, err)
		}
		pr.ReviewThreads.Edges = append(pr.ReviewThreads.Edges, page.Data.Node.ReviewThreads.Edges...)
		pr.ReviewThreads.PageInfo = page.Data.Node.ReviewThreads.PageInfo
	}
	return nil
}

// The two qualifiers elly searches on. "involves:" is a logical OR between
// author, assignee, mentions and commenter - review requests are none of those,
// so a PR someone asked us to review and that we have never spoken on does not
// match it. They are two requests rather than two aliased searches in one, to
// stay well clear of MAX_NODE_LIMIT_EXCEEDED and so a failure of the second
// costs only the review requests.
const (
	qualifierInvolves        = "involves"
	qualifierReviewRequested = "review-requested"
)

// querySearchPrs searches for open PRs matching qualifier:username. The
// login can only travel inside the search string, so a recording maps that
// variable token by token.
func querySearchPrs(qualifier, username string) graphqlQuery {
	return graphqlQuery{Query: searchPrsQuery, Variables: map[string]any{
		"search": "state:open " + qualifier + ":" + username + " type:pr archived:false",
	}}
}

// The amount of nodes given in "first: x", etc. needs to be a bit calibrated -
// if everything is too high, github will complain with a
// MAX_NODE_LIMIT_EXCEEDED error.
const searchPrsQuery = `query($search: String!) {
  search(type: ISSUE, query: $search, first: 100) {    issueCount
    edges {
      node {
        ... on PullRequest {
          id
          title
          url
          isDraft
          reviewRequests(first: 100) {
            nodes {
              requestedReviewer {
                ... on User {
                  login
                }
                ... on Team {
                  name
                }
                ... on Mannequin {
                  login
                }
              }
            }
          }
          assignees(first: 20) {
            nodes {
              login
            }
          }
          repository {
            url
            name
            owner {
              login
            }
          }
          reviewDecision
          createdAt
          updatedAt
          author {
            login
          }
          additions
          deletions
          headRefOid
          comments(last: 5) {
            edges {
              node {
                updatedAt
                createdAt
                author {
                  login
                }
                url
                body
                authorAssociation
                reactions(first: 7) {
                  edges {
                    node {
                      content
                      user {
                        login
                      }
                    }
                  }
                }
              }
            }
          }
          commits(last: 1) {
            nodes {
              commit {
                author {
                  date
                  email
                  name
                }
                # scalar only - see StatusCheckRollup in the struct above
                statusCheckRollup {
                  state
                }
              }
            }
          }
          # threads can't be filtered on isResolved server-side, so every
          # thread is fetched: this first page here, the rest per PR through
          # queryReviewThreadsPage (see fetchRemainingReviewThreads). The
          # page is kept small because its cost multiplies with the 100 PRs
          # above; a follow-up query only costs what that one PR has.
          reviewThreads(first: ` + firstReviewThreadsPage + `) {
            totalCount
            pageInfo {
              hasNextPage
              endCursor
            }
            edges {
              node {` + reviewThreadFields + `
              }
            }
          }
          reviews(first: 20) {
            edges {
                node {
                    author {
                        login
                    }
                    url
                    state
                    submittedAt
                }
            }
          }
        }
      }
    }
  }
}`

// graphqlQuery is one request body. Query is always one of queryConstants;
// everything that varies between polls is in Variables.
type graphqlQuery struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables,omitempty"`
}

// queryConstants is every query text a poll sends.
var queryConstants = []string{searchPrsQuery, reviewThreadsPageQuery, failingChecksQuery, mergeabilityQuery, ownerReachQuery}
