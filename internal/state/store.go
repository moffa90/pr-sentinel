package state

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ReviewRecord represents a single PR review stored in the database.
type ReviewRecord struct {
	ID              int64
	Repo            string
	PRNumber        int64
	PRTitle         string
	PRAuthor        string
	ReviewOutput    string
	FindingsSummary string
	Mode            string
	Posted          bool
	CostUSD         float64
	Models          string // comma-separated model IDs the claude CLI reported
	HeadOID         string // PR head commit the review was written against; "" for reviews before it was recorded
	PatchID         string // git patch-id of the PR diff at HeadOID; "" when unknown
	ReviewedAt      time.Time
}

// IssueRecord links a PR to the GitHub issue opened for its findings.
type IssueRecord struct {
	Repo        string
	PRNumber    int64
	IssueNumber int64
	IssueURL    string
	CreatedAt   time.Time
}

// DefaultDBPath returns the default path to the SQLite database.
func DefaultDBPath() string {
	return filepath.Join(configDir(), "state.db")
}

// configDir returns the pr-sentinel config directory.
func configDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", ".config", "pr-sentinel")
	}
	return filepath.Join(home, ".config", "pr-sentinel")
}

// Store wraps a SQLite database connection for persisting review state.
type Store struct {
	db *sql.DB
}

// Open creates or opens the SQLite database at path and runs migrations.
// The database file and its parent directory are set to restrictive permissions
// (0700 for directory, 0600 for file) since the DB may contain webhook URLs
// and review content.
func Open(path string) (*Store, error) {
	// Ensure parent directory exists with restrictive permissions.
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}

	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	// Force a connection so the file is created before we chmod.
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	// Restrict file permissions (ignore error for :memory: or missing file).
	if path != ":memory:" {
		_ = os.Chmod(path, 0o600)
	}

	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}

	return &Store{db: db}, nil
}

// busyTimeoutMS is how long a connection waits for a lock held by another
// process (e.g. the daemon and the review command writing concurrently)
// before failing with SQLITE_BUSY.
const busyTimeoutMS = 5000

// dsn adds per-connection pragmas to the database path. WAL is not enabled
// because its -wal/-shm side files would not get the 0600 permissions.
func dsn(path string) string {
	if path == ":memory:" {
		return path
	}
	return fmt.Sprintf("file:%s?_pragma=busy_timeout(%d)", path, busyTimeoutMS)
}

// Close closes the underlying database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

func migrate(db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS reviewed_prs (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	repo             TEXT    NOT NULL,
	pr_number        INTEGER NOT NULL,
	pr_title         TEXT    NOT NULL DEFAULT '',
	pr_author        TEXT    NOT NULL DEFAULT '',
	review_output    TEXT    NOT NULL DEFAULT '',
	findings_summary TEXT    NOT NULL DEFAULT '',
	mode             TEXT    NOT NULL DEFAULT '',
	posted           INTEGER NOT NULL DEFAULT 0,
	cost_usd         REAL    NOT NULL DEFAULT 0,
	closed_at        TEXT    NOT NULL DEFAULT '',
	models           TEXT    NOT NULL DEFAULT '',
	head_oid         TEXT    NOT NULL DEFAULT '',
	patch_id         TEXT    NOT NULL DEFAULT '',
	reviewed_at      TEXT    NOT NULL
);

CREATE TABLE IF NOT EXISTS daily_counts (
	date  TEXT PRIMARY KEY,
	count INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_reviewed_prs_repo_pr ON reviewed_prs(repo, pr_number);

CREATE TABLE IF NOT EXISTS review_attempts (
	repo            TEXT    NOT NULL,
	pr_number       INTEGER NOT NULL,
	head_oid        TEXT    NOT NULL,
	attempts        INTEGER NOT NULL DEFAULT 0,
	succeeded       INTEGER NOT NULL DEFAULT 0,
	last_attempt_at TEXT    NOT NULL,
	last_error      TEXT    NOT NULL DEFAULT '',
	PRIMARY KEY (repo, pr_number, head_oid)
);

CREATE TABLE IF NOT EXISTS created_issues (
	repo         TEXT    NOT NULL,
	pr_number    INTEGER NOT NULL,
	issue_number INTEGER NOT NULL,
	issue_url    TEXT    NOT NULL DEFAULT '',
	created_at   TEXT    NOT NULL,
	PRIMARY KEY (repo, pr_number)
);`

	_, err := db.Exec(ddl)
	if err != nil {
		return err
	}

	// Migration: drop UNIQUE constraint from existing databases.
	// SQLite doesn't support ALTER TABLE DROP CONSTRAINT, so we recreate.
	if err := migrateDropUnique(db); err != nil {
		return err
	}

	// Add cost_usd column if missing (existing databases)
	if err := migrateAddCostColumn(db); err != nil {
		return err
	}

	// Add closed_at column if missing
	if err := migrateAddClosedAtColumn(db); err != nil {
		return err
	}

	// Add models column if missing
	if err := migrateAddModelsColumn(db); err != nil {
		return err
	}

	// Add head_oid column if missing
	if err := migrateAddHeadOIDColumn(db); err != nil {
		return err
	}

	// Add patch_id column if missing
	return migrateAddPatchIDColumn(db)
}

// migrateDropUnique recreates reviewed_prs without the UNIQUE(repo, pr_number)
// constraint if the old schema is detected.
func migrateDropUnique(db *sql.DB) error {
	// Check if old UNIQUE constraint exists by trying to inspect the table SQL
	var tableSql string
	err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='reviewed_prs'").Scan(&tableSql)
	if err != nil {
		return nil // table doesn't exist yet, DDL above created it correctly
	}

	if !strings.Contains(tableSql, "UNIQUE") {
		return nil // already migrated
	}

	// Recreate without UNIQUE
	const migration = `
BEGIN;
CREATE TABLE reviewed_prs_new (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	repo             TEXT    NOT NULL,
	pr_number        INTEGER NOT NULL,
	pr_title         TEXT    NOT NULL DEFAULT '',
	pr_author        TEXT    NOT NULL DEFAULT '',
	review_output    TEXT    NOT NULL DEFAULT '',
	findings_summary TEXT    NOT NULL DEFAULT '',
	mode             TEXT    NOT NULL DEFAULT '',
	posted           INTEGER NOT NULL DEFAULT 0,
	reviewed_at      TEXT    NOT NULL
);
INSERT INTO reviewed_prs_new SELECT * FROM reviewed_prs;
DROP TABLE reviewed_prs;
ALTER TABLE reviewed_prs_new RENAME TO reviewed_prs;
CREATE INDEX IF NOT EXISTS idx_reviewed_prs_repo_pr ON reviewed_prs(repo, pr_number);
COMMIT;`

	_, err = db.Exec(migration)
	return err
}

// migrateAddCostColumn adds cost_usd column to existing databases.
func migrateAddCostColumn(db *sql.DB) error {
	var tableSql string
	err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='reviewed_prs'").Scan(&tableSql)
	if err != nil {
		return nil
	}
	if strings.Contains(tableSql, "cost_usd") {
		return nil // already has the column
	}
	_, err = db.Exec("ALTER TABLE reviewed_prs ADD COLUMN cost_usd REAL NOT NULL DEFAULT 0")
	return err
}

// RecordReview appends a review record. Multiple reviews per PR are preserved.
func (s *Store) RecordReview(r ReviewRecord) error {
	const query = `
INSERT INTO reviewed_prs (repo, pr_number, pr_title, pr_author, review_output, findings_summary, mode, posted, cost_usd, models, head_oid, patch_id, reviewed_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	posted := 0
	if r.Posted {
		posted = 1
	}

	_, err := s.db.Exec(query,
		r.Repo, r.PRNumber, r.PRTitle, r.PRAuthor,
		r.ReviewOutput, r.FindingsSummary, r.Mode,
		posted, r.CostUSD, r.Models, r.HeadOID, r.PatchID, r.ReviewedAt.UTC().Format(time.RFC3339),
	)
	return err
}

// HasReviewed returns true if a review record exists for the given repo and PR number.
func (s *Store) HasReviewed(repo string, prNumber int64) (bool, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM reviewed_prs WHERE repo = ? AND pr_number = ?`,
		repo, prNumber,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// GetReview retrieves the most recent review record by repo and PR number.
func (s *Store) GetReview(repo string, prNumber int64) (ReviewRecord, error) {
	var r ReviewRecord
	var posted int
	var reviewedAt string

	err := s.db.QueryRow(
		`SELECT id, repo, pr_number, pr_title, pr_author, review_output, findings_summary, mode, posted, cost_usd, models, head_oid, patch_id, reviewed_at
		 FROM reviewed_prs WHERE repo = ? AND pr_number = ?
		 ORDER BY reviewed_at DESC LIMIT 1`,
		repo, prNumber,
	).Scan(&r.ID, &r.Repo, &r.PRNumber, &r.PRTitle, &r.PRAuthor,
		&r.ReviewOutput, &r.FindingsSummary, &r.Mode, &posted, &r.CostUSD, &r.Models, &r.HeadOID, &r.PatchID, &reviewedAt)
	if err != nil {
		return ReviewRecord{}, err
	}

	r.Posted = posted != 0
	r.ReviewedAt, err = time.Parse(time.RFC3339, reviewedAt)
	if err != nil {
		return ReviewRecord{}, fmt.Errorf("parsing reviewed_at %q: %w", reviewedAt, err)
	}
	return r, nil
}

// GetDailyCount returns the review count for the given date string (e.g. "2026-04-01").
// Returns 0 if no row exists.
func (s *Store) GetDailyCount(date string) (int, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT count FROM daily_counts WHERE date = ?`, date,
	).Scan(&count)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return count, err
}

// IncrementDailyCount increments the daily count for the given date, inserting if needed.
func (s *Store) IncrementDailyCount(date string) error {
	_, err := s.db.Exec(
		`INSERT INTO daily_counts (date, count) VALUES (?, 1)
		 ON CONFLICT(date) DO UPDATE SET count = count + 1`,
		date,
	)
	return err
}

// DecrementDailyCount undoes one IncrementDailyCount for date, for a run that
// never reached the model (the claude CLI wasn't logged in) and so cost
// nothing. It never goes below zero.
func (s *Store) DecrementDailyCount(date string) error {
	_, err := s.db.Exec(
		`UPDATE daily_counts SET count = count - 1 WHERE date = ? AND count > 0`,
		date,
	)
	return err
}

// DailyCost returns the total cost in USD for reviews on the given date.
func (s *Store) DailyCost(date string) (float64, error) {
	var cost sql.NullFloat64
	err := s.db.QueryRow(
		`SELECT SUM(cost_usd) FROM reviewed_prs WHERE reviewed_at >= ? AND reviewed_at < ?`,
		date+"T00:00:00Z", date+"T23:59:59Z",
	).Scan(&cost)
	if err != nil {
		return 0, err
	}
	if !cost.Valid {
		return 0, nil
	}
	return cost.Float64, nil
}

// RecentReviews returns the most recent review records ordered by reviewed_at descending.
func (s *Store) RecentReviews(limit int) ([]ReviewRecord, error) {
	rows, err := s.db.Query(
		`SELECT id, repo, pr_number, pr_title, pr_author, review_output, findings_summary, mode, posted, cost_usd, models, head_oid, patch_id, reviewed_at
		 FROM reviewed_prs ORDER BY reviewed_at DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var records []ReviewRecord
	for rows.Next() {
		var r ReviewRecord
		var posted int
		var reviewedAt string

		if err := rows.Scan(&r.ID, &r.Repo, &r.PRNumber, &r.PRTitle, &r.PRAuthor,
			&r.ReviewOutput, &r.FindingsSummary, &r.Mode, &posted, &r.CostUSD, &r.Models, &r.HeadOID, &r.PatchID, &reviewedAt); err != nil {
			return nil, err
		}

		r.Posted = posted != 0
		r.ReviewedAt, err = time.Parse(time.RFC3339, reviewedAt)
		if err != nil {
			return nil, fmt.Errorf("parsing reviewed_at %q for %s#%d: %w", reviewedAt, r.Repo, r.PRNumber, err)
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// TrackedOpenPRNumbers returns distinct PR numbers for a repo that are not marked closed.
func (s *Store) TrackedOpenPRNumbers(repo string) ([]int64, error) {
	rows, err := s.db.Query(
		`SELECT DISTINCT pr_number FROM reviewed_prs
		 WHERE repo = ? AND (closed_at = '' OR closed_at IS NULL)`,
		repo,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var numbers []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		numbers = append(numbers, n)
	}
	return numbers, rows.Err()
}

// MarkPRClosed sets closed_at on all records for the given repo+pr_number.
func (s *Store) MarkPRClosed(repo string, prNumber int64) error {
	_, err := s.db.Exec(
		`UPDATE reviewed_prs SET closed_at = ? WHERE repo = ? AND pr_number = ? AND (closed_at = '' OR closed_at IS NULL)`,
		time.Now().UTC().Format(time.RFC3339), repo, prNumber,
	)
	return err
}

// migrateAddClosedAtColumn adds closed_at column to existing databases.
func migrateAddClosedAtColumn(db *sql.DB) error {
	var tableSql string
	err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='reviewed_prs'").Scan(&tableSql)
	if err != nil {
		return nil
	}
	if strings.Contains(tableSql, "closed_at") {
		return nil
	}
	_, err = db.Exec("ALTER TABLE reviewed_prs ADD COLUMN closed_at TEXT NOT NULL DEFAULT ''")
	return err
}

// RecordIssue stores the issue opened for a PR. One issue per PR is kept.
func (s *Store) RecordIssue(r IssueRecord) error {
	_, err := s.db.Exec(
		`INSERT INTO created_issues (repo, pr_number, issue_number, issue_url, created_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(repo, pr_number) DO UPDATE SET
		   issue_number = excluded.issue_number,
		   issue_url = excluded.issue_url,
		   created_at = excluded.created_at`,
		r.Repo, r.PRNumber, r.IssueNumber, r.IssueURL, r.CreatedAt.UTC().Format(time.RFC3339),
	)
	return err
}

// GetIssue returns the issue opened for a PR. The bool is false when none exists.
func (s *Store) GetIssue(repo string, prNumber int64) (IssueRecord, bool, error) {
	var r IssueRecord
	var createdAt string
	err := s.db.QueryRow(
		`SELECT repo, pr_number, issue_number, issue_url, created_at
		 FROM created_issues WHERE repo = ? AND pr_number = ?`,
		repo, prNumber,
	).Scan(&r.Repo, &r.PRNumber, &r.IssueNumber, &r.IssueURL, &createdAt)
	if err == sql.ErrNoRows {
		return IssueRecord{}, false, nil
	}
	if err != nil {
		return IssueRecord{}, false, err
	}
	r.CreatedAt, err = time.Parse(time.RFC3339, createdAt)
	if err != nil {
		return IssueRecord{}, false, fmt.Errorf("parsing created_at %q: %w", createdAt, err)
	}
	return r, true, nil
}

// IsClaim reports whether the record is a placeholder reserved by ClaimIssue
// whose GitHub issue has not been created yet.
func (r IssueRecord) IsClaim() bool {
	return r.IssueNumber == 0 && r.IssueURL == ""
}

// ClaimIssue reserves the created_issues row for a PR before its GitHub issue
// is created, so the daemon and the review command can't both create one.
// Returns false when an issue already exists or another process holds a claim
// younger than staleAfter. A stale claim (e.g. from a crashed process) is taken over.
func (s *Store) ClaimIssue(repo string, prNumber int64, staleAfter time.Duration) (bool, error) {
	now := time.Now().UTC()
	res, err := s.db.Exec(
		`INSERT INTO created_issues (repo, pr_number, issue_number, issue_url, created_at)
		 VALUES (?, ?, 0, '', ?)
		 ON CONFLICT(repo, pr_number) DO UPDATE SET created_at = excluded.created_at
		 WHERE created_issues.issue_number = 0 AND created_issues.issue_url = '' AND created_issues.created_at < ?`,
		repo, prNumber, now.Format(time.RFC3339), now.Add(-staleAfter).Format(time.RFC3339),
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// ReleaseIssueClaim removes an unfulfilled claim, e.g. after issue creation failed.
func (s *Store) ReleaseIssueClaim(repo string, prNumber int64) error {
	_, err := s.db.Exec(
		`DELETE FROM created_issues WHERE repo = ? AND pr_number = ? AND issue_number = 0 AND issue_url = ''`,
		repo, prNumber,
	)
	return err
}

// DeleteIssue removes the issue record for a PR, e.g. when the issue was closed
// and a new one should be opened.
func (s *Store) DeleteIssue(repo string, prNumber int64) error {
	_, err := s.db.Exec(`DELETE FROM created_issues WHERE repo = ? AND pr_number = ?`, repo, prNumber)
	return err
}

// migrateAddModelsColumn adds the models column to existing databases.
func migrateAddModelsColumn(db *sql.DB) error {
	var tableSql string
	err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='reviewed_prs'").Scan(&tableSql)
	if err != nil {
		return nil
	}
	if strings.Contains(tableSql, "models") {
		return nil
	}
	_, err = db.Exec("ALTER TABLE reviewed_prs ADD COLUMN models TEXT NOT NULL DEFAULT ''")
	return err
}

// migrateAddHeadOIDColumn adds the head_oid column to existing databases.
// Existing rows keep an empty head_oid: the poller adopts the PR's current
// head as their baseline instead of treating "unknown" as "changed".
func migrateAddHeadOIDColumn(db *sql.DB) error {
	var tableSql string
	err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='reviewed_prs'").Scan(&tableSql)
	if err != nil {
		return nil
	}
	if strings.Contains(tableSql, "head_oid") {
		return nil
	}
	_, err = db.Exec("ALTER TABLE reviewed_prs ADD COLUMN head_oid TEXT NOT NULL DEFAULT ''")
	return err
}

// SetHeadOID sets the head commit a review row counts as covering. Used for a
// row that predates head_oid (baseline adoption), and to mark a new head whose
// diff is identical to the reviewed one as reviewed.
func (s *Store) SetHeadOID(id int64, oid string) error {
	_, err := s.db.Exec(`UPDATE reviewed_prs SET head_oid = ? WHERE id = ?`, oid, id)
	return err
}

// Attempt is the daemon's record of model runs for one PR at one head commit.
type Attempt struct {
	Attempts      int
	Succeeded     bool
	LastAttemptAt time.Time
	LastError     string
}

// GetAttempt returns the attempt record for (repo, pr, head). The bool is
// false when the daemon has never tried that head.
func (s *Store) GetAttempt(repo string, prNumber int64, headOID string) (Attempt, bool, error) {
	var a Attempt
	var succeeded int
	var last string
	err := s.db.QueryRow(
		`SELECT attempts, succeeded, last_attempt_at, last_error FROM review_attempts
		 WHERE repo = ? AND pr_number = ? AND head_oid = ?`,
		repo, prNumber, headOID,
	).Scan(&a.Attempts, &succeeded, &last, &a.LastError)
	if err == sql.ErrNoRows {
		return Attempt{}, false, nil
	}
	if err != nil {
		return Attempt{}, false, err
	}
	a.Succeeded = succeeded != 0
	a.LastAttemptAt, err = time.Parse(time.RFC3339, last)
	if err != nil {
		return Attempt{}, false, fmt.Errorf("parsing last_attempt_at %q: %w", last, err)
	}
	return a, true, nil
}

// BeginAttempt records that a model run for (repo, pr, head) is starting. It
// is written before the run so a crash or timeout still counts.
func (s *Store) BeginAttempt(repo string, prNumber int64, headOID string) error {
	_, err := s.db.Exec(
		`INSERT INTO review_attempts (repo, pr_number, head_oid, attempts, last_attempt_at)
		 VALUES (?, ?, ?, 1, ?)
		 ON CONFLICT(repo, pr_number, head_oid) DO UPDATE SET
		   attempts = attempts + 1,
		   last_attempt_at = excluded.last_attempt_at`,
		repo, prNumber, headOID, time.Now().UTC().Format(time.RFC3339),
	)
	return err
}

// FinishAttempt records the outcome of the latest attempt. errMsg is ignored
// on success. A failure also re-stamps last_attempt_at, so backoff is measured
// from when the run failed, not from when it started (a timeout can take as
// long as the backoff itself).
func (s *Store) FinishAttempt(repo string, prNumber int64, headOID string, success bool, errMsg string) error {
	// An upsert, not an UPDATE: the dashboard can clear a head's record
	// (ClearAttempt) while a run on it is in flight, and a success must still
	// be recorded so the head is never paid for again.
	now := time.Now().UTC().Format(time.RFC3339)
	if success {
		_, err := s.db.Exec(
			`INSERT INTO review_attempts (repo, pr_number, head_oid, attempts, succeeded, last_attempt_at, last_error)
			 VALUES (?, ?, ?, 1, 1, ?, '')
			 ON CONFLICT(repo, pr_number, head_oid) DO UPDATE SET succeeded = 1, last_error = ''`,
			repo, prNumber, headOID, now,
		)
		return err
	}
	_, err := s.db.Exec(
		`INSERT INTO review_attempts (repo, pr_number, head_oid, attempts, succeeded, last_attempt_at, last_error)
		 VALUES (?, ?, ?, 1, 0, ?, ?)
		 ON CONFLICT(repo, pr_number, head_oid) DO UPDATE SET
		   succeeded = 0, last_error = excluded.last_error, last_attempt_at = excluded.last_attempt_at`,
		repo, prNumber, headOID, now, errMsg,
	)
	return err
}

// RevertAttempt undoes one BeginAttempt, for a run interrupted by shutdown:
// the run still counted toward the daily budget, but it says nothing about
// whether the PR can be reviewed, so it must not move it toward being parked.
func (s *Store) RevertAttempt(repo string, prNumber int64, headOID string) error {
	if _, err := s.db.Exec(
		`UPDATE review_attempts SET attempts = attempts - 1
		 WHERE repo = ? AND pr_number = ? AND head_oid = ? AND attempts > 0`,
		repo, prNumber, headOID,
	); err != nil {
		return err
	}
	_, err := s.db.Exec(
		`DELETE FROM review_attempts
		 WHERE repo = ? AND pr_number = ? AND head_oid = ? AND attempts = 0 AND succeeded = 0`,
		repo, prNumber, headOID,
	)
	return err
}

// DayStats is one UTC day of stored reviews.
type DayStats struct {
	Date           string // YYYY-MM-DD, UTC
	Approved       int
	Commented      int
	ChangesRequest int
	Other          int // reviews without a structured verdict
	CostUSD        float64
}

// Total is the number of reviews that day.
func (d DayStats) Total() int { return d.Approved + d.Commented + d.ChangesRequest + d.Other }

// DailyReviewStats returns per-day review counts by verdict and cost for the
// UTC days from since (inclusive), oldest first. Days without reviews are
// omitted. The verdict is read from review_output, the structured review JSON.
func (s *Store) DailyReviewStats(since time.Time) ([]DayStats, error) {
	rows, err := s.db.Query(
		`SELECT substr(reviewed_at, 1, 10) AS day,
		        SUM(CASE WHEN v = 'approve' THEN 1 ELSE 0 END),
		        SUM(CASE WHEN v = 'comment' THEN 1 ELSE 0 END),
		        SUM(CASE WHEN v = 'request-changes' THEN 1 ELSE 0 END),
		        SUM(CASE WHEN v IS NULL OR v NOT IN ('approve', 'comment', 'request-changes') THEN 1 ELSE 0 END),
		        COALESCE(SUM(cost_usd), 0)
		 FROM (SELECT reviewed_at, cost_usd,
		              CASE WHEN json_valid(review_output) THEN json_extract(review_output, '$.verdict') END AS v
		       FROM reviewed_prs WHERE reviewed_at >= ?)
		 GROUP BY day ORDER BY day`,
		since.UTC().Format("2006-01-02")+"T00:00:00Z",
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DayStats
	for rows.Next() {
		var d DayStats
		if err := rows.Scan(&d.Date, &d.Approved, &d.Commented, &d.ChangesRequest, &d.Other, &d.CostUSD); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RepoLastReviewed returns when each repo was last reviewed.
func (s *Store) RepoLastReviewed() (map[string]time.Time, error) {
	rows, err := s.db.Query(`SELECT repo, MAX(reviewed_at) FROM reviewed_prs GROUP BY repo`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var repo, at string
		if err := rows.Scan(&repo, &at); err != nil {
			return nil, err
		}
		t, err := time.Parse(time.RFC3339, at)
		if err != nil {
			return nil, fmt.Errorf("parsing reviewed_at %q for %s: %w", at, repo, err)
		}
		out[repo] = t
	}
	return out, rows.Err()
}

// RepoReviewCounts returns the number of stored reviews per repo since t.
func (s *Store) RepoReviewCounts(since time.Time) (map[string]int, error) {
	rows, err := s.db.Query(
		`SELECT repo, COUNT(*) FROM reviewed_prs WHERE reviewed_at >= ? GROUP BY repo`,
		since.UTC().Format(time.RFC3339),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var repo string
		var n int
		if err := rows.Scan(&repo, &n); err != nil {
			return nil, err
		}
		out[repo] = n
	}
	return out, rows.Err()
}

// ClearAttempt forgets the failed runs at (repo, pr, head), so the daemon
// tries that head again on its next cycle. A succeeded record is kept (the
// review was posted; clearing it would pay for the same head twice). It
// reports whether a record was removed.
func (s *Store) ClearAttempt(repo string, prNumber int64, headOID string) (bool, error) {
	res, err := s.db.Exec(
		`DELETE FROM review_attempts WHERE repo = ? AND pr_number = ? AND head_oid = ? AND succeeded = 0`,
		repo, prNumber, headOID,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// AttemptRecord is an Attempt together with the head it belongs to.
type AttemptRecord struct {
	Repo     string
	PRNumber int64
	HeadOID  string
	PRTitle  string // from the PR's latest stored review; "" if it was never reviewed
	Attempt
}

// FailingAttempts returns heads whose latest run failed, most recent first.
// It skips PRs the store has seen closed, and heads superseded by a newer
// attempt on another head or a newer review of the PR (the PR moved on). A
// first run still in progress has no error yet and isn't listed. These are the PRs the daemon is
// backing off from or has parked.
func (s *Store) FailingAttempts(limit int) ([]AttemptRecord, error) {
	rows, err := s.db.Query(
		`SELECT a.repo, a.pr_number, a.head_oid, a.attempts, a.last_attempt_at, a.last_error,
		        COALESCE((SELECT r.pr_title FROM reviewed_prs r
		                  WHERE r.repo = a.repo AND r.pr_number = a.pr_number
		                  ORDER BY r.reviewed_at DESC LIMIT 1), '')
		 FROM review_attempts a
		 WHERE a.succeeded = 0 AND a.attempts > 0 AND a.last_error != ''
		   AND NOT EXISTS (SELECT 1 FROM review_attempts n
		                   WHERE n.repo = a.repo AND n.pr_number = a.pr_number
		                     AND n.head_oid != a.head_oid AND n.last_attempt_at > a.last_attempt_at)
		   AND NOT EXISTS (SELECT 1 FROM reviewed_prs r
		                   WHERE r.repo = a.repo AND r.pr_number = a.pr_number AND r.reviewed_at > a.last_attempt_at)
		   AND NOT EXISTS (SELECT 1 FROM reviewed_prs r
		                   WHERE r.repo = a.repo AND r.pr_number = a.pr_number AND r.closed_at != '')
		 ORDER BY a.last_attempt_at DESC
		 LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AttemptRecord
	for rows.Next() {
		var r AttemptRecord
		var last string
		if err := rows.Scan(&r.Repo, &r.PRNumber, &r.HeadOID, &r.Attempts, &last, &r.LastError, &r.PRTitle); err != nil {
			return nil, err
		}
		r.LastAttemptAt, err = time.Parse(time.RFC3339, last)
		if err != nil {
			return nil, fmt.Errorf("parsing last_attempt_at %q for %s#%d: %w", last, r.Repo, r.PRNumber, err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneAttempts deletes attempt records not touched since cutoff that no
// longer protect anything: plain failures still below parkAt attempts, and any
// record for a PR the store has seen closed. Succeeded and parked records on
// open PRs are kept, or a 30-day-idle PR would get paid runs again. Anything
// older than hardCutoff goes regardless, so the table can't grow without bound.
func (s *Store) PruneAttempts(cutoff, hardCutoff time.Time, parkAt int) error {
	_, err := s.db.Exec(
		`DELETE FROM review_attempts
		 WHERE last_attempt_at < ? AND (
		   (succeeded = 0 AND attempts < ?)
		   OR EXISTS (SELECT 1 FROM reviewed_prs r
		              WHERE r.repo = review_attempts.repo AND r.pr_number = review_attempts.pr_number
		                AND r.closed_at != '')
		   OR last_attempt_at < ?
		 )`,
		cutoff.UTC().Format(time.RFC3339), parkAt, hardCutoff.UTC().Format(time.RFC3339),
	)
	return err
}

// migrateAddPatchIDColumn adds the patch_id column to existing databases.
func migrateAddPatchIDColumn(db *sql.DB) error {
	var tableSql string
	err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='reviewed_prs'").Scan(&tableSql)
	if err != nil {
		return nil
	}
	if strings.Contains(tableSql, "patch_id") {
		return nil
	}
	_, err = db.Exec("ALTER TABLE reviewed_prs ADD COLUMN patch_id TEXT NOT NULL DEFAULT ''")
	return err
}
