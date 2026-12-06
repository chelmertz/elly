package storage

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/chelmertz/elly/internal/types"
	_ "modernc.org/sqlite"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

// StoredPAT represents a stored PAT with metadata.
type StoredPAT struct {
	Token     string
	Username  string
	SetAt     time.Time
	ExpiresAt time.Time // Zero time if non-expiring
	// Owner is the token's resource owner, "" until elly has found it.
	Owner string
}

// OwnerPAT is a token for one repo owner's PRs, beside the primary PAT: a
// fine-grained token covers a single owner. Its login is the primary's.
type OwnerPAT struct {
	Owner     string
	Token     string
	Username  string
	SetAt     time.Time
	ExpiresAt time.Time // zero if non-expiring
	// LastSuccess is the last poll that read this owner, zero before one.
	LastSuccess time.Time
	// RateLimitedUntil holds the owner's polls back; zero when not limited.
	RateLimitedUntil time.Time
	// Refused is "" while the token is usable, else the degradation kind
	// that stopped it. A refused owner is not polled until a new token.
	Refused string
}

// PollTokens are the tokens a poll read with: Main is the primary token, ""
// for none, and Owners the owner tokens as OwnerPATs returned them.
type PollTokens struct {
	Main   string
	Owners []OwnerPAT
}

// ErrTokenChanged refuses a poll's PRs because a token it read with was
// replaced, cleared or added meanwhile: they belong to a token elly no
// longer holds, and stored, they would be served as the current one's.
var ErrTokenChanged = errors.New("a token changed during the poll")

// ErrNoPrimary refuses an owner token while there is no primary token: the
// primary's login is what an owner token must match.
var ErrNoPrimary = errors.New("no primary token")

// ErrOtherLogin refuses an owner token for another login than the primary's:
// its PRs would be read as the user's.
var ErrOtherLogin = errors.New("the token is for another login than the primary token")

type Storage interface {
	Prs() StoredState
	// StoreRepoPrs replaces the stored PRs with a poll's, read with the
	// tokens polled. It stores nothing and returns ErrTokenChanged when
	// those are no longer the stored tokens, checked in the transaction
	// that writes.
	StoreRepoPrs(polled PollTokens, orderedPrs []types.ViewPr) error
	Bury(prUrl string) error
	Unbury(prUrl string) error
	GetPr(prUrl string) (Pr, error)
	// SetRateLimitUntil stores the rate limit expiry time.
	SetRateLimitUntil(t time.Time) error
	// IsRateLimitActive returns true if a rate limit is in effect (caller should skip querying).
	// If the rate limit has expired, it is automatically cleared and false is returned.
	IsRateLimitActive(now time.Time) bool
	// GetRateLimitUntil returns the rate limit expiry time, or zero time if not rate limited.
	GetRateLimitUntil() time.Time
	// StorePAT stores a new PAT, deleting the previous one. A
	// PAT for another login than the previous one first deletes the stored
	// PRs, buries, annotations and notification history. It clears any
	// stored rate limit: a new token is a new quota.
	StorePAT(token, username string, expiresAt time.Time) error
	// GetPAT returns the active PAT. Returns (pat, true, nil) if found,
	// (zero, false, nil) if not configured, or (zero, false, err) on error.
	GetPAT() (StoredPAT, bool, error)
	// ClearPAT deletes the PAT and deletes the stored PRs. Owner tokens stay.
	ClearPAT() error
	// PutOwnerPAT stores or replaces the token for owner, refusing it with
	// ErrNoPrimary or ErrOtherLogin, checked in the same transaction.
	PutOwnerPAT(owner, token, username string, expiresAt time.Time) error
	// OwnerPATs returns the owner tokens, ordered by owner.
	OwnerPATs() ([]OwnerPAT, error)
	// DeleteOwnerPAT deletes owner's token; false when there was none.
	DeleteOwnerPAT(owner string) (bool, error)
	// SetOwnerPollState records a poll's outcome for o.Owner, unless its
	// token was replaced meanwhile.
	SetOwnerPollState(o OwnerPAT) error
	// SetPATExpiry and SetOwnerPATExpiry record a token's expiry, unless the
	// token was replaced meanwhile.
	SetPATExpiry(token string, expiresAt time.Time) error
	SetOwnerPATExpiry(owner, token string, expiresAt time.Time) error
	// SetPATOwner records the token's resource owner, unless the token was
	// replaced meanwhile.
	SetPATOwner(token, owner string) error
	// StoreDegradations records what the last poll could not do. An empty
	// slice clears the record.
	StoreDegradations(ds []types.Degradation) error
	// Degradations returns what the last poll could not do, empty when all is well.
	Degradations() []types.Degradation
	// StoreNotifySeen records the notification reasons each PR had at the
	// last fetch, so a restart does not send them again.
	StoreNotifySeen(seen map[string][]string) error
	// NotifySeen returns what StoreNotifySeen last stored, or nil when
	// nothing ever was, which makes the next fetch a silent baseline.
	NotifySeen() map[string][]string
	// PutAnnotation stores or replaces the annotation from a.Source on a PR.
	// Expired annotations are purged on every write.
	PutAnnotation(prUrl string, a types.Annotation, expiresAt time.Time) error
	DeleteAnnotation(prUrl, source string) error
	// PutSourceHealth stores h as its source's report at h.At, carrying
	// Since and Runs over from the stored report when the status is the
	// same and that report had not expired.
	PutSourceHealth(h types.SourceHealth) error
	// SourceHealth is every stored report, expired ones included: an
	// expired one is how a silent tool shows.
	SourceHealth() ([]types.SourceHealth, error)
	// PutSourceGraph stores body, a validated drawing, as source's graph.
	PutSourceGraph(source, body string, expiresAt time.Time) error
	// SourceGraphs is each source's unexpired graph body at now.
	SourceGraphs(now time.Time) (map[string]string, error)
}

type DbStorage struct {
	db     *Queries
	rawDb  *sql.DB
	logger *slog.Logger
}

var _ Storage = (*DbStorage)(nil)

type StoredState struct {
	Prs         []types.ViewPr
	LastFetched time.Time
}

//go:embed schema.sql
var ddl string

// writePragmas apply to every connection, in modernc's _pragma form: the
// _journal_mode=WAL spelling is another driver's, and modernc ignored it, so
// the database ran in rollback mode with no busy timeout and every write
// that met another connection failed at once with SQLITE_BUSY (737 in a day
// by 2026-11-17, annotation PUTs and PR polls alike). WAL lets readers and
// the writer overlap; busy_timeout waits out the rest. secure_delete: a
// deleted token's bytes are overwritten, not left in a free page.
// _txlock=immediate: every transaction takes the write lock at BEGIN. A
// deferred one that read first and then wrote failed with
// SQLITE_BUSY_SNAPSHOT once another connection had committed in between,
// and busy_timeout does not wait that out; at BEGIN, it waits like any
// other write.
const writePragmas = "mode=rwc&_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=secure_delete(1)"

func NewStorage(logger *slog.Logger, dbPath string) *DbStorage {
	db, err := sql.Open("sqlite", "file:"+dbPath+"?"+writePragmas)
	check(err)

	ctx := context.Background()
	check(requireWAL(ctx, db))

	// create tables
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		// if this fails, we should drop the old file (throwing away buried data, sadly) and retry to create the tables

		// adjust the schema.sql file by adding a column, to check the behavior. I think there's a NPE or such that we hit
		check(err)
	}
	// "create table if not exists" never adds columns to an existing table;
	// each column added after the first release is applied here, and the
	// "duplicate column" error on later starts is the expected no-op.
	for _, alter := range []string{
		`alter table prs add column rereview_from text not null default ''`,
		`alter table prs add column checks_state text not null default ''`,
		`alter table prs add column checks_failing text not null default ''`,
		`alter table prs add column checks_complete boolean not null default 1`,
		`alter table prs add column mergeable text not null default ''`,
		`alter table prs add column merge_state_status text not null default ''`,
		`alter table prs add column head_ref_oid text not null default ''`,
		`alter table prs add column reviewed_by text not null default ''`,
		`alter table prs add column review_requested_of_user boolean not null default 0`,
		`alter table prs add column asked text not null default ''`,
		`alter table prs add column mentions text not null default '[]'`,
		`alter table prs add column mentions_readable boolean not null default 0`,
		// before widenAnnotationStates, whose copy needs the columns of
		// schema.sql in its order
		`alter table annotations add column handover boolean not null default 0`,
		`alter table annotations add column state_key text not null default ''`,
	} {
		if _, err := db.ExecContext(ctx, alter); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			check(err)
		}
	}
	// Rows stored before asked existed read their old bool until the next
	// poll rewrites them.
	_, err = db.ExecContext(ctx, `update prs set asked = case when review_requested_of_user then 'requested' else 'not_asked' end where asked = ''`)
	check(err)
	check(widenAnnotationStates(ctx, db))
	check(migrateTokens(ctx, db))

	return &DbStorage{
		db:     New(db),
		rawDb:  db,
		logger: logger,
	}
}

// requireWAL refuses a database SQLite did not put in WAL: journal_mode(WAL)
// is a request, which it declines without an error (an in-memory database,
// a file system without shared memory). Outside WAL, a reader and a writer
// do not overlap and every write that meets another connection fails with
// SQLITE_BUSY, as it did 737 times a day before writePragmas took effect.
func requireWAL(ctx context.Context, db *sql.DB) error {
	var mode string
	if err := db.QueryRowContext(ctx, `pragma journal_mode`).Scan(&mode); err != nil {
		return fmt.Errorf("could not read the database's journal mode: %w", err)
	}
	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("the database runs in journal mode %q, and elly needs WAL: sqlite declined it for this database", mode)
	}
	return nil
}

// tokenSchemaVersion is the PRAGMA user_version from which tokens live in
// the token table. Below it, pat and owner_pat may hold them.
const tokenSchemaVersion = 1

// migrateTokens moves tokens from pat, owner_pat and meta's
// rate_limit_until into token, once: user_version gates it, so a later open
// never touches the old tables, which schema.sql no longer creates. It runs
// in one transaction; nothing is dropped before the copy commits. Org rows
// whose login is not the main token's, or with no main token, are dropped
// rather than carried over: they could never have been polled. A downgrade
// to an elly from before this is unsupported. The WAL is checkpointed after,
// so the old tables' pages do not linger in elly.db-wal.
func migrateTokens(ctx context.Context, db *sql.DB) error {
	var version int
	if err := db.QueryRowContext(ctx, `pragma user_version`).Scan(&version); err != nil {
		return fmt.Errorf("could not read the schema version: %w", err)
	}
	if version >= tokenSchemaVersion {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	has := func(table string) (bool, error) {
		var n int
		err := tx.QueryRowContext(ctx, `select count(*) from sqlite_master where type = 'table' and name = ?`, table).Scan(&n)
		return n > 0, err
	}
	hasPat, err := has("pat")
	if err != nil {
		return fmt.Errorf("could not look for the old token tables: %w", err)
	}
	hasOwner, err := has("owner_pat")
	if err != nil {
		return fmt.Errorf("could not look for the old token tables: %w", err)
	}
	var steps []string
	if hasPat {
		var hasOwnerCol int
		if err := tx.QueryRowContext(ctx, `select count(*) from pragma_table_info('pat') where name = 'owner'`).Scan(&hasOwnerCol); err != nil {
			return fmt.Errorf("could not read the old token table: %w", err)
		}
		owner := "''"
		if hasOwnerCol > 0 {
			owner = "owner"
		}
		steps = append(steps,
			// The login-change check in StorePAT reads last_login.
			`insert or ignore into meta (key, value) select 'last_login', username from pat order by rowid desc limit 1`,
			`insert into token (kind, owner, pat, username, set_at, expires_at, rate_limited_until)
			select 'main', `+owner+`, pat, username, set_at, expires_at,
				coalesce((select value from meta where key = 'rate_limit_until'), '')
			from pat where active = 1 order by rowid desc limit 1`,
		)
	}
	if hasOwner {
		steps = append(steps, `insert into token (kind, owner, pat, username, set_at, expires_at, last_success, rate_limited_until, refused)
			select 'org', o.owner, o.pat, o.username, o.set_at, o.expires_at, o.last_success, o.rate_limited_until, o.refused
			from owner_pat o join token m on m.kind = 'main' and m.username = o.username collate nocase`)
	}
	if hasPat {
		steps = append(steps, `drop table pat`)
	}
	if hasOwner {
		steps = append(steps, `drop table owner_pat`)
	}
	steps = append(steps, `delete from meta where key = 'rate_limit_until'`,
		fmt.Sprintf(`pragma user_version = %d`, tokenSchemaVersion))
	for i, stmt := range steps {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("could not move tokens to the token table (step %d): %w", i+1, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("could not commit the token move: %w", err)
	}
	if hasPat || hasOwner {
		if _, err := db.ExecContext(ctx, `pragma wal_checkpoint(TRUNCATE)`); err != nil {
			return fmt.Errorf("could not checkpoint after the token move: %w", err)
		}
	}
	return nil
}

// widenAnnotationStates rebuilds an annotations table whose check constraint
// predates the newest state (running, then stuck). sqlite cannot alter a
// constraint in place, so the rows move to a table created from schema.sql.
// A table that already allows stuck is left alone. A new state means a new
// literal here, and a row for its predecessor's check in the storage test.
func widenAnnotationStates(ctx context.Context, db *sql.DB) error {
	var current string
	if err := db.QueryRowContext(ctx, `select sql from sqlite_master where type = 'table' and name = 'annotations'`).Scan(&current); err != nil {
		return fmt.Errorf("could not read the annotations schema: %w", err)
	}
	if strings.Contains(current, "'"+types.AnnotationInfo+"'") {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`alter table annotations rename to annotations_old`,
		ddl,
		`insert into annotations select * from annotations_old`,
		`drop table annotations_old`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("could not widen annotation states: %w", err)
		}
	}
	return tx.Commit()
}

func (s *DbStorage) Prs() StoredState {
	dbPrs, err := s.db.ListPrs(context.Background())
	check(err)
	prs := make([]types.ViewPr, 0)
	for _, dbPr := range dbPrs {
		mentions, mentionsOk := s.decodeMentions(dbPr.Url, dbPr.Mentions)
		lastUpdated, err := time.Parse(time.RFC3339, dbPr.LastUpdated)
		check(err)
		prs = append(prs, types.ViewPr{
			Url:                      dbPr.Url,
			ReviewStatus:             dbPr.ReviewStatus,
			Title:                    dbPr.Title,
			Author:                   dbPr.Author,
			RepoName:                 dbPr.RepoName,
			RepoOwner:                dbPr.RepoOwner,
			RepoUrl:                  dbPr.RepoUrl,
			IsDraft:                  dbPr.IsDraft,
			LastUpdated:              lastUpdated,
			LastPrCommenter:          dbPr.LastPrCommenter,
			ThreadsActionable:        int(dbPr.ThreadsActionable),
			ThreadsWaiting:           int(dbPr.ThreadsWaiting),
			Additions:                int(dbPr.Additions),
			Deletions:                int(dbPr.Deletions),
			ReviewRequestedFromUsers: splitLogins(dbPr.ReviewRequestedFromUsers),
			RereviewFrom:             splitLogins(dbPr.RereviewFrom),
			ReviewedBy:               splitLogins(dbPr.ReviewedBy),
			Buried:                   dbPr.Buried,
			ChecksState:              dbPr.ChecksState,
			ChecksFailing:            splitLogins(dbPr.ChecksFailing),
			ChecksComplete:           dbPr.ChecksComplete,
			Mergeable:                dbPr.Mergeable,
			MergeStateStatus:         dbPr.MergeStateStatus,
			HeadRefOid:               dbPr.HeadRefOid,
			ReviewRequestedOfUser:    dbPr.ReviewRequestedOfUser,
			Asked:                    dbPr.Asked,
			Mentions:                 mentions,
			MentionsReadable:         dbPr.MentionsReadable && mentionsOk,
			RawJsonResponse:          dbPr.RawJsonResponse,
		})
	}

	annotations := s.liveAnnotations(time.Now())
	for i := range prs {
		prs[i].Annotations = annotations[prs[i].Url]
	}

	state := StoredState{
		Prs: prs,
	}
	if dbLastFetched, err := s.db.GetLastFetched(context.Background()); err == nil {
		if lastFetched, err := time.Parse(time.RFC3339, dbLastFetched); err == nil {
			state.LastFetched = lastFetched
		}
	}

	return state
}

// storeRepoPrsHook runs in StoreRepoPrs between reading what the stored rows
// carry over (buries, asked) and writing the new ones. Tests land another
// write in that window; it does nothing otherwise.
var storeRepoPrsHook = func() {}

func (s *DbStorage) StoreRepoPrs(polled PollTokens, orderedPrs []types.ViewPr) error {
	s.logger.Debug("storing prs", slog.Int("prs", len(orderedPrs)))

	// One transaction, so a reader never sees the table emptied and half
	// refilled, and a failed insert leaves the previous list in place. The
	// token check and what the stored rows carry over (buries, asked) are
	// read in it too: a bury clicked or a token cleared after a read outside
	// it was overwritten by the write.
	ctx := context.Background()
	tx, err := s.rawDb.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not begin storing prs: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	q := s.db.WithTx(tx)

	if same, err := sameTokens(ctx, q, polled); err != nil {
		return err
	} else if !same {
		return ErrTokenChanged
	}

	buriedPrs, err := q.BuriedPrs(ctx)
	if err != nil {
		return fmt.Errorf("could not read the buried prs: %w", err)
	}
	// O(n^2) but n is always small, in my case (and the amount of buried prs is usually super small)
	for i, pr := range orderedPrs {
		for _, buriedPr := range buriedPrs {
			if buriedPr.Url == pr.Url {
				buriedLastUpdated, err := time.Parse(time.RFC3339, buriedPr.LastUpdated)
				if err != nil {
					// just ignore the stored & old last updated time
					s.logger.Info("unburying pr, old last updated time is invalid", slog.String("pr_url", pr.Url))
					orderedPrs[i].Buried = false
					break
				}
				if pr.LastUpdated.After(buriedLastUpdated) {
					// the pr was updated since it was buried
					s.logger.Info("unburying pr, it was updated since it was buried",
						slog.String("pr_url", pr.Url),
						slog.Time("stored_at", buriedLastUpdated),
						slog.Time("new_updated_at", pr.LastUpdated),
					)
					orderedPrs[i].Buried = false
					break
				}
				orderedPrs[i].Buried = true
				break
			}
		}
	}

	// A poll whose request search could not say leaves Asked ""; the PR
	// keeps the last poll's answer, and one never seen asked is not asked.
	prev, err := q.PrAskeds(ctx)
	if err != nil {
		return fmt.Errorf("could not read the last poll's asked: %w", err)
	}
	last := make(map[string]string, len(prev))
	for _, p := range prev {
		last[p.Url] = p.Asked
	}
	for i := range orderedPrs {
		if orderedPrs[i].Asked == "" {
			orderedPrs[i].Asked = last[orderedPrs[i].Url]
		}
		if orderedPrs[i].Asked != types.AskedRequested {
			orderedPrs[i].Asked = types.AskedNotAsked
		}
	}

	storeRepoPrsHook()

	if err := q.DeletePrs(ctx); err != nil {
		return fmt.Errorf("could not delete old prs, in preparation of storing new ones: %w", err)
	}

	for _, pr := range orderedPrs {
		_, err := q.CreatePr(ctx, CreatePrParams{
			Url:                      pr.Url,
			ReviewStatus:             pr.ReviewStatus,
			Title:                    pr.Title,
			Author:                   pr.Author,
			RepoName:                 pr.RepoName,
			RepoOwner:                pr.RepoOwner,
			RepoUrl:                  pr.RepoUrl,
			IsDraft:                  pr.IsDraft,
			LastUpdated:              pr.LastUpdated.Format(time.RFC3339),
			LastPrCommenter:          pr.LastPrCommenter,
			ThreadsActionable:        int64(pr.ThreadsActionable),
			ThreadsWaiting:           int64(pr.ThreadsWaiting),
			Additions:                int64(pr.Additions),
			Deletions:                int64(pr.Deletions),
			ReviewRequestedFromUsers: strings.Join(pr.ReviewRequestedFromUsers, ","),
			RereviewFrom:             strings.Join(pr.RereviewFrom, ","),
			ReviewedBy:               strings.Join(pr.ReviewedBy, ","),
			Buried:                   pr.Buried,
			ChecksState:              pr.ChecksState,
			ChecksFailing:            strings.Join(pr.ChecksFailing, ","),
			ChecksComplete:           pr.ChecksComplete,
			Mergeable:                pr.Mergeable,
			MergeStateStatus:         pr.MergeStateStatus,
			HeadRefOid:               pr.HeadRefOid,
			ReviewRequestedOfUser:    pr.ReviewRequestedOfUser,
			Asked:                    pr.Asked,
			Mentions:                 encodeMentions(pr.Mentions),
			MentionsReadable:         pr.MentionsReadable,
			RawJsonResponse:          pr.RawJsonResponse,
		})
		if err != nil {
			return fmt.Errorf("could not store pr %s: %w", pr.Url, err)
		}
	}

	if err := q.StoreLastFetched(ctx, time.Now().Format(time.RFC3339)); err != nil {
		return fmt.Errorf("could not store last fetched time: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("could not commit stored prs: %w", err)
	}

	trackPRs(orderedPrs)

	return nil
}

func (s *DbStorage) Bury(prUrl string) error {
	return s.db.Bury(context.Background(), prUrl)
}

func (s *DbStorage) Unbury(prUrl string) error {
	return s.db.Unbury(context.Background(), prUrl)
}

func (s *DbStorage) GetPr(prUrl string) (Pr, error) {
	return s.db.GetPr(context.Background(), prUrl)
}

func (s *DbStorage) SetRateLimitUntil(t time.Time) error {
	hoursLeft := time.Until(t).Hours()
	s.logger.Warn("rate limited", slog.Time("will_unblock_at", t), slog.Float64("hours_left", hoursLeft))
	return s.db.StoreRateLimitUntil(context.Background(), t.Format(time.RFC3339))
}

func (s *DbStorage) IsRateLimitActive(now time.Time) bool {
	val, err := s.db.GetRateLimitUntil(context.Background())
	if errors.Is(err, sql.ErrNoRows) || (err == nil && val == "") {
		// No main token, or one that is not limited.
		return false
	}
	if err != nil {
		s.logger.Error("could not read stored rate limit time, assume rate limited (worst case)", slog.Any("error", err))
		return true
	}
	rateLimitUntil, err := time.Parse(time.RFC3339, val)
	if err != nil {
		s.logger.Error("could not parse stored rate limit time, assume rate limited (worst case). requires you to modify the database manually", slog.Any("error", err), slog.String("rate_limit_until", val))
		return true
	}
	if now.Before(rateLimitUntil) {
		return true
	}

	// rate limit expired, clear it (ignore errors - stale value will be checked again next tick)
	_ = s.db.StoreRateLimitUntil(context.Background(), "")
	s.logger.Info("no longer rate limited")
	return false
}

func (s *DbStorage) GetRateLimitUntil() time.Time {
	val, err := s.db.GetRateLimitUntil(context.Background())
	if err != nil {
		return time.Time{}
	}
	rateLimitUntil, err := time.Parse(time.RFC3339, val)
	if err != nil {
		return time.Time{}
	}
	return rateLimitUntil
}

func (s *DbStorage) StorePAT(token, username string, expiresAt time.Time) error {
	ctx := context.Background()
	tx, err := s.rawDb.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not begin PAT transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback() // no-op if committed
	}()

	qtx := s.db.WithTx(tx)

	// Another account must not inherit this one's PRs, buries, annotations
	// or notification history: tick, the bar and the page would read them as
	// the new login's. GitHub logins are case-insensitive.
	previous, err := qtx.LastLogin(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("could not read the previous PAT's login: %w", err)
	}
	if err == nil && !strings.EqualFold(previous, username) {
		if err := forgetPrs(ctx, qtx); err != nil {
			return err
		}
		if err := qtx.DeleteAllOwnerPATs(ctx); err != nil {
			return fmt.Errorf("could not delete the previous login's owner tokens: %w", err)
		}
		if err := qtx.ClearNotifySeen(ctx); err != nil {
			return fmt.Errorf("could not clear the previous login's notify state: %w", err)
		}
		if err := qtx.DeleteAllAnnotations(ctx); err != nil {
			return fmt.Errorf("could not clear the previous login's annotations: %w", err)
		}
	}

	// Deleted, not deactivated: a replaced token is still a live credential
	// until it expires, and secure_delete overwrites its bytes. The new row
	// starts with no rate limit: a new token is a new quota.
	if err := qtx.DeleteAllPATs(ctx); err != nil {
		return fmt.Errorf("could not delete the previous PAT: %w", err)
	}
	if err := qtx.SetLastLogin(ctx, username); err != nil {
		return fmt.Errorf("could not record the login: %w", err)
	}

	expiresAtStr := ""
	if !expiresAt.IsZero() {
		expiresAtStr = expiresAt.Format(time.RFC3339)
	}

	if err := qtx.InsertPAT(ctx, InsertPATParams{
		Pat:       token,
		ExpiresAt: expiresAtStr,
		Username:  username,
	}); err != nil {
		return fmt.Errorf("could not insert PAT: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("could not commit PAT transaction: %w", err)
	}

	return nil
}

func (s *DbStorage) GetPAT() (StoredPAT, bool, error) {
	row, err := s.db.GetActivePAT(context.Background())
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StoredPAT{}, false, nil
		}
		return StoredPAT{}, false, fmt.Errorf("could not get PAT: %w", err)
	}

	setAt, err := time.Parse(time.RFC3339, row.SetAt)
	if err != nil {
		return StoredPAT{}, false, fmt.Errorf("could not parse set_at: %w", err)
	}

	var expiresAt time.Time
	if row.ExpiresAt != "" {
		expiresAt, err = time.Parse(time.RFC3339, row.ExpiresAt)
		if err != nil {
			return StoredPAT{}, false, fmt.Errorf("could not parse expires_at: %w", err)
		}
	}

	return StoredPAT{
		Token:     row.Pat,
		Username:  row.Username,
		SetAt:     setAt,
		ExpiresAt: expiresAt,
		Owner:     row.Owner,
	}, true, nil
}

// ReadPAT returns the active PAT from the database at dbPath, opened read-only:
// unlike NewStorage it neither creates the file nor migrates the schema, so it
// is safe against the database of an elly that is running.
func ReadPAT(dbPath string) (StoredPAT, bool, error) {
	db, err := sql.Open("sqlite", fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)", dbPath))
	if err != nil {
		return StoredPAT{}, false, fmt.Errorf("could not open database: %w", err)
	}
	defer db.Close() //nolint:errcheck // read-only handle, nothing to flush
	return (&DbStorage{db: New(db), rawDb: db}).GetPAT()
}

// ReadOwnerPAT returns owner's token, read-only like ReadPAT, for -record.
func ReadOwnerPAT(dbPath, owner string) (OwnerPAT, bool, error) {
	db, err := sql.Open("sqlite", fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)", dbPath))
	if err != nil {
		return OwnerPAT{}, false, fmt.Errorf("could not open database: %w", err)
	}
	defer db.Close() //nolint:errcheck // read-only handle, nothing to flush
	owners, err := (&DbStorage{db: New(db), rawDb: db}).OwnerPATs()
	if err != nil {
		return OwnerPAT{}, false, err
	}
	for _, o := range owners {
		if strings.EqualFold(o.Owner, owner) {
			return o, true, nil
		}
	}
	return OwnerPAT{}, false, nil
}

// ClearPAT deletes the PAT and deletes the PRs it fetched, so
// nothing goes on being served as current, and clears the last poll time, so
// the next token is polled at once.
func (s *DbStorage) ClearPAT() error {
	ctx := context.Background()
	tx, err := s.rawDb.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not begin clearing the PAT: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	q := s.db.WithTx(tx)
	if err := q.DeleteAllPATs(ctx); err != nil {
		return fmt.Errorf("could not clear PAT: %w", err)
	}
	if err := forgetPrs(ctx, q); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *DbStorage) PutOwnerPAT(owner, token, username string, expiresAt time.Time) error {
	ctx := context.Background()
	tx, err := s.rawDb.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not begin storing the owner token: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	q := s.db.WithTx(tx)
	// Read here rather than by the caller: a primary for another login can
	// be stored while this token is being checked with GitHub.
	primary, err := q.GetActivePAT(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoPrimary
	}
	if err != nil {
		return fmt.Errorf("could not read the primary token: %w", err)
	}
	if !strings.EqualFold(primary.Username, username) {
		return ErrOtherLogin
	}
	if err := q.PutOwnerPAT(ctx, PutOwnerPATParams{Owner: owner, Pat: token, Username: username, ExpiresAt: formatTime(expiresAt)}); err != nil {
		return fmt.Errorf("could not store the owner token: %w", err)
	}
	return tx.Commit()
}

func (s *DbStorage) OwnerPATs() ([]OwnerPAT, error) {
	rows, err := s.db.ListOwnerPATs(context.Background())
	if err != nil {
		return nil, fmt.Errorf("could not list owner tokens: %w", err)
	}
	out := make([]OwnerPAT, 0, len(rows))
	for _, r := range rows {
		o := OwnerPAT{Owner: r.Owner, Token: r.Pat, Username: r.Username, Refused: r.Refused}
		for _, f := range []struct {
			dst *time.Time
			src string
		}{{&o.SetAt, r.SetAt}, {&o.ExpiresAt, r.ExpiresAt}, {&o.LastSuccess, r.LastSuccess}, {&o.RateLimitedUntil, r.RateLimitedUntil}} {
			if f.src == "" {
				continue
			}
			if *f.dst, err = time.Parse(time.RFC3339, f.src); err != nil {
				return nil, fmt.Errorf("could not parse a time of the %s token: %w", r.Owner, err)
			}
		}
		out = append(out, o)
	}
	return out, nil
}

func (s *DbStorage) DeleteOwnerPAT(owner string) (bool, error) {
	n, err := s.db.DeleteOwnerPAT(context.Background(), owner)
	if err != nil {
		return false, fmt.Errorf("could not delete the owner token: %w", err)
	}
	return n > 0, nil
}

func (s *DbStorage) SetOwnerPollState(o OwnerPAT) error {
	return s.db.SetOwnerPollState(context.Background(), SetOwnerPollStateParams{
		LastSuccess:      formatTime(o.LastSuccess),
		RateLimitedUntil: formatTime(o.RateLimitedUntil),
		Refused:          o.Refused,
		Owner:            o.Owner,
		Pat:              o.Token,
	})
}

func (s *DbStorage) SetPATExpiry(token string, expiresAt time.Time) error {
	return s.db.SetPATExpiry(context.Background(), SetPATExpiryParams{ExpiresAt: formatTime(expiresAt), Pat: token})
}

func (s *DbStorage) SetPATOwner(token, owner string) error {
	return s.db.SetPATOwner(context.Background(), SetPATOwnerParams{Owner: owner, Pat: token})
}

func (s *DbStorage) SetOwnerPATExpiry(owner, token string, expiresAt time.Time) error {
	return s.db.SetOwnerPATExpiry(context.Background(), SetOwnerPATExpiryParams{ExpiresAt: formatTime(expiresAt), Owner: owner, Pat: token})
}

// formatTime is RFC3339, or "" for the zero time.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// sameTokens says whether polled are the stored tokens: the primary, and
// one owner token for each owner, read in q's transaction.
func sameTokens(ctx context.Context, q *Queries, polled PollTokens) (bool, error) {
	main, err := q.GetActivePAT(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("could not read the token to check it: %w", err)
	}
	if main.Pat != polled.Main {
		return false, nil
	}
	owners, err := q.ListOwnerPATs(ctx)
	if err != nil {
		return false, fmt.Errorf("could not read the owner tokens to check them: %w", err)
	}
	return slices.EqualFunc(owners, polled.Owners, func(o ListOwnerPATsRow, p OwnerPAT) bool {
		return o.Owner == p.Owner && o.Pat == p.Token
	}), nil
}

// forgetPrs deletes the stored PRs, buries with them, and the last poll time.
func forgetPrs(ctx context.Context, q *Queries) error {
	if err := q.DeletePrs(ctx); err != nil {
		return fmt.Errorf("could not delete the stored PRs: %w", err)
	}
	if err := q.ClearLastFetched(ctx); err != nil {
		return fmt.Errorf("could not clear the last poll time: %w", err)
	}
	return nil
}

// splitLogins is strings.Split without the [""] an empty column would give.
func splitLogins(s string) []string {
	if s == "" {
		return []string{}
	}
	return strings.Split(s, ",")
}

// StoreDegradations records what elly currently cannot do, so a consumer is
// told rather than left to infer it from data that looks merely empty. An
// empty slice clears the record: a deficiency that stopped happening must stop
// being reported, or it becomes noise nobody reads.
func (s *DbStorage) StoreDegradations(ds []types.Degradation) error {
	blob, err := json.Marshal(ds)
	if err != nil {
		return fmt.Errorf("could not marshal degradations: %w", err)
	}
	return s.db.StoreDegradations(context.Background(), string(blob))
}

// Degradations returns what the last poll could not do. No record and a stored
// empty list both mean "nothing wrong", which is why the error is swallowed:
// a missing row is the normal state on a fresh database.
func (s *DbStorage) Degradations() []types.Degradation {
	blob, err := s.db.GetDegradations(context.Background())
	if err != nil || blob == "" {
		return nil
	}
	var ds []types.Degradation
	if err := json.Unmarshal([]byte(blob), &ds); err != nil {
		s.logger.Warn("could not parse stored degradations", slog.Any("error", err))
		return nil
	}
	return ds
}

func (s *DbStorage) StoreNotifySeen(seen map[string][]string) error {
	blob, err := json.Marshal(seen)
	if err != nil {
		return fmt.Errorf("could not marshal notify state: %w", err)
	}
	return s.db.StoreNotifySeen(context.Background(), string(blob))
}

// NotifySeen swallows a missing or unreadable record as nil: the cost is one
// silent fetch, where an error would stop notifications altogether.
func (s *DbStorage) NotifySeen() map[string][]string {
	blob, err := s.db.GetNotifySeen(context.Background())
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.logger.Warn("could not read notify state", slog.Any("error", err))
		}
		return nil
	}
	var seen map[string][]string
	if err := json.Unmarshal([]byte(blob), &seen); err != nil {
		s.logger.Warn("could not parse notify state", slog.Any("error", err))
		return nil
	}
	return seen
}

func (s *DbStorage) PutAnnotation(prUrl string, a types.Annotation, expiresAt time.Time) error {
	ctx := context.Background()
	if err := s.db.PurgeExpiredAnnotations(ctx, time.Now().Unix()); err != nil {
		return fmt.Errorf("could not purge expired annotations: %w", err)
	}
	links, err := json.Marshal(a.Links)
	if err != nil {
		return fmt.Errorf("could not marshal annotation links: %w", err)
	}
	return s.db.PutAnnotation(ctx, PutAnnotationParams{
		PrUrl:       prUrl,
		Source:      a.Source,
		State:       a.State,
		Note:        a.Note,
		Links:       string(links),
		ExpiresAt:   a.ExpiresAt,
		ExpiresUnix: expiresAt.Unix(),
		Handover:    a.Handover,
		StateKey:    a.StateKey,
	})
}

func (s *DbStorage) DeleteAnnotation(prUrl, source string) error {
	return s.db.DeleteAnnotation(context.Background(), DeleteAnnotationParams{PrUrl: prUrl, Source: source})
}

// liveAnnotations returns the unexpired annotations per PR url. A read error
// shows no annotations, which shows more PRs as needing the user, not fewer.
func (s *DbStorage) liveAnnotations(now time.Time) map[string][]types.Annotation {
	rows, err := s.db.LiveAnnotations(context.Background(), now.Unix())
	if err != nil {
		s.logger.Warn("could not read annotations", slog.Any("error", err))
		return nil
	}
	out := make(map[string][]types.Annotation)
	for _, r := range rows {
		a := types.Annotation{Source: r.Source, State: r.State, Note: r.Note, ExpiresAt: r.ExpiresAt, Handover: r.Handover, StateKey: r.StateKey}
		if err := json.Unmarshal([]byte(r.Links), &a.Links); err != nil {
			s.logger.Warn("could not parse annotation links", slog.String("pr_url", r.PrUrl), slog.Any("error", err))
			continue
		}
		out[r.PrUrl] = append(out[r.PrUrl], a)
	}
	return out
}

func encodeMentions(m []types.Mention) string {
	if len(m) == 0 {
		return "[]"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// decodeMentions reads a stored mention list; ok false when it cannot, and
// the row then reports MentionsReadable false, never "no mentions".
func (s *DbStorage) decodeMentions(url, raw string) (m []types.Mention, ok bool) {
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		s.logger.Error("could not read stored mentions", slog.String("pr_url", url), slog.Any("err", err))
		return nil, false
	}
	return m, true
}

func (s *DbStorage) PutSourceHealth(h types.SourceHealth) error {
	ctx := context.Background()
	tx, err := s.rawDb.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not store source health: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	since, runs := h.At.Unix(), 1
	var status string
	var oldSince, oldRuns, oldExpires int64
	err = tx.QueryRowContext(ctx, `select status, since_unix, runs, expires_unix from source_health where source = ?`, h.Source).Scan(&status, &oldSince, &oldRuns, &oldExpires)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return fmt.Errorf("could not read source health: %w", err)
	case status == h.Status && oldExpires > h.At.Unix():
		since, runs = oldSince, int(oldRuns)+1
	}
	if _, err := tx.ExecContext(ctx, `insert into source_health (source, status, note, since_unix, runs, at_unix, next_unix, expires_unix)
		values (?, ?, ?, ?, ?, ?, ?, ?)
		on conflict (source) do update set status = excluded.status, note = excluded.note, since_unix = excluded.since_unix,
			runs = excluded.runs, at_unix = excluded.at_unix, next_unix = excluded.next_unix, expires_unix = excluded.expires_unix`,
		h.Source, h.Status, h.Note, since, runs, h.At.Unix(), h.NextTickAt.Unix(), h.ExpiresAt.Unix()); err != nil {
		return fmt.Errorf("could not store source health: %w", err)
	}
	return tx.Commit()
}

func (s *DbStorage) SourceHealth() ([]types.SourceHealth, error) {
	rows, err := s.rawDb.QueryContext(context.Background(), `select source, status, note, since_unix, runs, at_unix, next_unix, expires_unix from source_health order by source`)
	if err != nil {
		return nil, fmt.Errorf("could not read source health: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []types.SourceHealth
	for rows.Next() {
		var h types.SourceHealth
		var since, at, next, expires int64
		if err := rows.Scan(&h.Source, &h.Status, &h.Note, &since, &h.Runs, &at, &next, &expires); err != nil {
			return nil, fmt.Errorf("could not read source health: %w", err)
		}
		h.Since, h.At, h.NextTickAt, h.ExpiresAt = time.Unix(since, 0), time.Unix(at, 0), time.Unix(next, 0), time.Unix(expires, 0)
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *DbStorage) PutSourceGraph(source, body string, expiresAt time.Time) error {
	if _, err := s.rawDb.ExecContext(context.Background(), `replace into source_graph (source, body, expires_unix) values (?, ?, ?)`, source, body, expiresAt.Unix()); err != nil {
		return fmt.Errorf("could not store source graph: %w", err)
	}
	return nil
}

func (s *DbStorage) SourceGraphs(now time.Time) (map[string]string, error) {
	rows, err := s.rawDb.QueryContext(context.Background(), `select source, body from source_graph where expires_unix > ?`, now.Unix())
	if err != nil {
		return nil, fmt.Errorf("could not read source graphs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var src, body string
		if err := rows.Scan(&src, &body); err != nil {
			return nil, fmt.Errorf("could not read source graphs: %w", err)
		}
		out[src] = body
	}
	return out, rows.Err()
}
