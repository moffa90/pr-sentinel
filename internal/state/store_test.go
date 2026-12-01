package state

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestOpenClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oc.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestOpenSetsFilePermissions(t *testing.T) {
	dir := t.TempDir()
	subdir := filepath.Join(dir, "nested", "dir")
	path := filepath.Join(subdir, "test.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// Check directory was created with 0700
	dirInfo, err := os.Stat(subdir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	dirPerm := dirInfo.Mode().Perm()
	if dirPerm != 0o700 {
		t.Errorf("directory permissions = %o, want 0700", dirPerm)
	}

	// Check DB file has 0600
	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat db: %v", err)
	}
	filePerm := fileInfo.Mode().Perm()
	if filePerm != 0o600 {
		t.Errorf("file permissions = %o, want 0600", filePerm)
	}
}

func TestRecordReviewAndHasReviewed(t *testing.T) {
	s := newTestStore(t)

	repo := "owner/repo"
	var prNum int64 = 42

	reviewed, err := s.HasReviewed(repo, prNum)
	if err != nil {
		t.Fatalf("HasReviewed: %v", err)
	}
	if reviewed {
		t.Fatal("expected HasReviewed=false before insert")
	}

	rec := ReviewRecord{
		Repo:            repo,
		PRNumber:        prNum,
		PRTitle:         "Add feature",
		PRAuthor:        "alice",
		ReviewOutput:    "looks good",
		FindingsSummary: "no issues",
		Mode:            "full",
		Posted:          true,
		ReviewedAt:      time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
	}
	if err := s.RecordReview(rec); err != nil {
		t.Fatalf("RecordReview: %v", err)
	}

	reviewed, err = s.HasReviewed(repo, prNum)
	if err != nil {
		t.Fatalf("HasReviewed after insert: %v", err)
	}
	if !reviewed {
		t.Fatal("expected HasReviewed=true after insert")
	}

	got, err := s.GetReview(repo, prNum)
	if err != nil {
		t.Fatalf("GetReview: %v", err)
	}
	if got.PRTitle != "Add feature" {
		t.Errorf("PRTitle = %q, want %q", got.PRTitle, "Add feature")
	}
	if got.PRAuthor != "alice" {
		t.Errorf("PRAuthor = %q, want %q", got.PRAuthor, "alice")
	}
	if !got.Posted {
		t.Error("expected Posted=true")
	}
}

func TestMultipleReviewsPreserved(t *testing.T) {
	s := newTestStore(t)

	first := ReviewRecord{
		Repo:         "owner/repo",
		PRNumber:     10,
		PRTitle:      "first",
		ReviewOutput: "v1",
		ReviewedAt:   time.Now().UTC().Add(-time.Hour),
	}
	if err := s.RecordReview(first); err != nil {
		t.Fatalf("first insert: %v", err)
	}

	second := ReviewRecord{
		Repo:         "owner/repo",
		PRNumber:     10,
		PRTitle:      "updated",
		ReviewOutput: "v2",
		Posted:       true,
		ReviewedAt:   time.Now().UTC(),
	}
	if err := s.RecordReview(second); err != nil {
		t.Fatalf("second insert: %v", err)
	}

	// GetReview returns the latest
	got, err := s.GetReview("owner/repo", 10)
	if err != nil {
		t.Fatalf("GetReview: %v", err)
	}
	if got.PRTitle != "updated" {
		t.Errorf("PRTitle = %q, want %q", got.PRTitle, "updated")
	}
	if got.ReviewOutput != "v2" {
		t.Errorf("ReviewOutput = %q, want %q", got.ReviewOutput, "v2")
	}
	if !got.Posted {
		t.Error("expected Posted=true for latest review")
	}

	// HasReviewed still works
	reviewed, err := s.HasReviewed("owner/repo", 10)
	if err != nil {
		t.Fatalf("HasReviewed: %v", err)
	}
	if !reviewed {
		t.Error("expected HasReviewed=true")
	}
}

func TestMarkPRClosed(t *testing.T) {
	s := newTestStore(t)

	s.RecordReview(ReviewRecord{
		Repo:       "owner/repo",
		PRNumber:   10,
		PRTitle:    "open PR",
		ReviewedAt: time.Now().UTC(),
	})
	s.RecordReview(ReviewRecord{
		Repo:       "owner/repo",
		PRNumber:   20,
		PRTitle:    "another PR",
		ReviewedAt: time.Now().UTC(),
	})

	// Both should be tracked as open
	tracked, err := s.TrackedOpenPRNumbers("owner/repo")
	if err != nil {
		t.Fatalf("TrackedOpenPRNumbers: %v", err)
	}
	if len(tracked) != 2 {
		t.Fatalf("expected 2 tracked PRs, got %d", len(tracked))
	}

	// Mark PR #10 as closed
	if err := s.MarkPRClosed("owner/repo", 10); err != nil {
		t.Fatalf("MarkPRClosed: %v", err)
	}

	// Only PR #20 should be tracked now
	tracked, err = s.TrackedOpenPRNumbers("owner/repo")
	if err != nil {
		t.Fatalf("TrackedOpenPRNumbers after close: %v", err)
	}
	if len(tracked) != 1 {
		t.Fatalf("expected 1 tracked PR, got %d", len(tracked))
	}
	if tracked[0] != 20 {
		t.Errorf("expected PR #20, got #%d", tracked[0])
	}

	// HasReviewed still returns true for closed PR
	reviewed, err := s.HasReviewed("owner/repo", 10)
	if err != nil {
		t.Fatalf("HasReviewed: %v", err)
	}
	if !reviewed {
		t.Error("expected HasReviewed=true even for closed PR")
	}
}

func TestDailyCount(t *testing.T) {
	s := newTestStore(t)
	date := "2026-04-01"

	count, err := s.GetDailyCount(date)
	if err != nil {
		t.Fatalf("GetDailyCount: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0, got %d", count)
	}

	for i := 0; i < 3; i++ {
		if err := s.IncrementDailyCount(date); err != nil {
			t.Fatalf("IncrementDailyCount #%d: %v", i+1, err)
		}
	}

	count, err = s.GetDailyCount(date)
	if err != nil {
		t.Fatalf("GetDailyCount after increments: %v", err)
	}
	if count != 3 {
		t.Fatalf("expected 3, got %d", count)
	}
}

func TestRecentReviews(t *testing.T) {
	s := newTestStore(t)

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		rec := ReviewRecord{
			Repo:       "owner/repo",
			PRNumber:   int64(i + 1),
			PRTitle:    "PR " + time.Duration(i).String(),
			ReviewedAt: base.Add(time.Duration(i) * time.Hour),
		}
		if err := s.RecordReview(rec); err != nil {
			t.Fatalf("RecordReview #%d: %v", i+1, err)
		}
	}

	// Fetch top 3 — should be PRs 5, 4, 3 (most recent first)
	recent, err := s.RecentReviews(3)
	if err != nil {
		t.Fatalf("RecentReviews: %v", err)
	}
	if len(recent) != 3 {
		t.Fatalf("expected 3 records, got %d", len(recent))
	}
	if recent[0].PRNumber != 5 {
		t.Errorf("first record PRNumber = %d, want 5", recent[0].PRNumber)
	}
	if recent[1].PRNumber != 4 {
		t.Errorf("second record PRNumber = %d, want 4", recent[1].PRNumber)
	}
	if recent[2].PRNumber != 3 {
		t.Errorf("third record PRNumber = %d, want 3", recent[2].PRNumber)
	}
}

func TestRecordAndGetIssue(t *testing.T) {
	s := newTestStore(t)

	_, found, err := s.GetIssue("o/r", 1)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if found {
		t.Fatal("expected no issue before recording")
	}

	rec := IssueRecord{Repo: "o/r", PRNumber: 1, IssueNumber: 10, IssueURL: "https://github.com/o/r/issues/10", CreatedAt: time.Now()}
	if err := s.RecordIssue(rec); err != nil {
		t.Fatalf("RecordIssue: %v", err)
	}

	got, found, err := s.GetIssue("o/r", 1)
	if err != nil || !found {
		t.Fatalf("GetIssue after record: found=%v err=%v", found, err)
	}
	if got.IssueNumber != 10 || got.IssueURL != rec.IssueURL {
		t.Errorf("got %+v, want issue 10", got)
	}

	// Re-recording the same PR replaces rather than duplicates.
	rec.IssueNumber = 11
	if err := s.RecordIssue(rec); err != nil {
		t.Fatalf("RecordIssue overwrite: %v", err)
	}
	got, _, _ = s.GetIssue("o/r", 1)
	if got.IssueNumber != 11 {
		t.Errorf("IssueNumber = %d, want 11", got.IssueNumber)
	}

	if _, found, _ := s.GetIssue("o/r", 2); found {
		t.Error("unexpected issue for other PR")
	}
}

func TestOpenSetsBusyTimeout(t *testing.T) {
	s := newTestStore(t)
	var timeout int
	if err := s.db.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if timeout != busyTimeoutMS {
		t.Errorf("busy_timeout = %d, want %d", timeout, busyTimeoutMS)
	}
}

func TestClaimIssue(t *testing.T) {
	s := newTestStore(t)

	claimed, err := s.ClaimIssue("o/r", 1, time.Minute)
	if err != nil || !claimed {
		t.Fatalf("first claim: claimed=%v err=%v", claimed, err)
	}
	rec, found, _ := s.GetIssue("o/r", 1)
	if !found || !rec.IsClaim() {
		t.Fatalf("claim row = %+v found=%v", rec, found)
	}

	if claimed, _ := s.ClaimIssue("o/r", 1, time.Minute); claimed {
		t.Error("second claim while fresh should fail")
	}

	// A stale claim can be taken over.
	if claimed, _ := s.ClaimIssue("o/r", 1, -time.Minute); !claimed {
		t.Error("stale claim should be taken over")
	}

	// A fulfilled claim can never be claimed again.
	if err := s.RecordIssue(IssueRecord{Repo: "o/r", PRNumber: 1, IssueNumber: 7, IssueURL: "u", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("RecordIssue: %v", err)
	}
	if claimed, _ := s.ClaimIssue("o/r", 1, -time.Minute); claimed {
		t.Error("claim over a real issue should fail")
	}
	if err := s.ReleaseIssueClaim("o/r", 1); err != nil {
		t.Fatalf("ReleaseIssueClaim: %v", err)
	}
	if _, found, _ := s.GetIssue("o/r", 1); !found {
		t.Error("ReleaseIssueClaim must not delete a real issue")
	}

	if err := s.DeleteIssue("o/r", 1); err != nil {
		t.Fatalf("DeleteIssue: %v", err)
	}
	if _, found, _ := s.GetIssue("o/r", 1); found {
		t.Error("DeleteIssue should remove the record")
	}

	// Release removes an unfulfilled claim.
	s.ClaimIssue("o/r", 2, time.Minute)
	s.ReleaseIssueClaim("o/r", 2)
	if _, found, _ := s.GetIssue("o/r", 2); found {
		t.Error("released claim should be gone")
	}
}

func TestMigrateAddsModelsColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")

	// Build a database with the pre-models schema.
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	_, err = old.Exec(`CREATE TABLE reviewed_prs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		repo TEXT NOT NULL, pr_number INTEGER NOT NULL,
		pr_title TEXT NOT NULL DEFAULT '', pr_author TEXT NOT NULL DEFAULT '',
		review_output TEXT NOT NULL DEFAULT '', findings_summary TEXT NOT NULL DEFAULT '',
		mode TEXT NOT NULL DEFAULT '', posted INTEGER NOT NULL DEFAULT 0,
		cost_usd REAL NOT NULL DEFAULT 0, closed_at TEXT NOT NULL DEFAULT '',
		reviewed_at TEXT NOT NULL);
		INSERT INTO reviewed_prs (repo, pr_number, reviewed_at) VALUES ('o/r', 1, '2026-01-01T00:00:00Z');`)
	if err != nil {
		t.Fatalf("create old schema: %v", err)
	}
	old.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open after migration: %v", err)
	}
	defer s.Close()

	rec, err := s.GetReview("o/r", 1)
	if err != nil {
		t.Fatalf("GetReview on migrated row: %v", err)
	}
	if rec.HeadOID != "" {
		t.Errorf("migrated row HeadOID = %q, want empty", rec.HeadOID)
	}
	if rec.PatchID != "" {
		t.Errorf("migrated row PatchID = %q, want empty", rec.PatchID)
	}
	if rec.Models != "" {
		t.Errorf("migrated row Models = %q, want empty", rec.Models)
	}

	if err := s.RecordReview(ReviewRecord{Repo: "o/r", PRNumber: 2, Models: "claude-opus-5-5", ReviewedAt: time.Now()}); err != nil {
		t.Fatalf("RecordReview: %v", err)
	}
	rec, err = s.GetReview("o/r", 2)
	if err != nil || rec.Models != "claude-opus-5-5" {
		t.Errorf("Models = %q, err = %v; want claude-opus-5-5", rec.Models, err)
	}
}

func TestHeadOIDRoundTripAndSet(t *testing.T) {
	s := newTestStore(t)
	if err := s.RecordReview(ReviewRecord{Repo: "o/r", PRNumber: 1, HeadOID: "abc", PatchID: "p", ReviewedAt: time.Now()}); err != nil {
		t.Fatalf("RecordReview: %v", err)
	}
	rec, err := s.GetReview("o/r", 1)
	if err != nil || rec.HeadOID != "abc" || rec.PatchID != "p" {
		t.Fatalf("HeadOID = %q PatchID = %q, err = %v", rec.HeadOID, rec.PatchID, err)
	}
	if err := s.SetHeadOID(rec.ID, "def"); err != nil {
		t.Fatalf("SetHeadOID: %v", err)
	}
	if rec, _ = s.GetReview("o/r", 1); rec.HeadOID != "def" {
		t.Errorf("after SetHeadOID = %q, want def", rec.HeadOID)
	}
	recent, _ := s.RecentReviews(1)
	if len(recent) != 1 || recent[0].HeadOID != "def" {
		t.Errorf("RecentReviews head = %+v", recent)
	}
}

func TestReviewAttempts(t *testing.T) {
	s := newTestStore(t)

	if _, ok, err := s.GetAttempt("o/r", 1, "h"); ok || err != nil {
		t.Fatalf("fresh: ok=%v err=%v", ok, err)
	}
	for i := 0; i < 2; i++ {
		if err := s.BeginAttempt("o/r", 1, "h"); err != nil {
			t.Fatalf("BeginAttempt: %v", err)
		}
	}
	if err := s.FinishAttempt("o/r", 1, "h", false, "timeout"); err != nil {
		t.Fatalf("FinishAttempt: %v", err)
	}
	a, ok, err := s.GetAttempt("o/r", 1, "h")
	if err != nil || !ok || a.Attempts != 2 || a.Succeeded || a.LastError != "timeout" {
		t.Fatalf("after 2 begins + failure: %+v ok=%v err=%v", a, ok, err)
	}
	if time.Since(a.LastAttemptAt) > time.Minute {
		t.Errorf("LastAttemptAt = %s", a.LastAttemptAt)
	}

	s.FinishAttempt("o/r", 1, "h", true, "ignored")
	if a, _, _ = s.GetAttempt("o/r", 1, "h"); !a.Succeeded || a.LastError != "" {
		t.Errorf("after success: %+v", a)
	}

	// Heads are independent.
	if _, ok, _ := s.GetAttempt("o/r", 1, "other"); ok {
		t.Error("other head should have no record")
	}

	// A failure re-stamps last_attempt_at, so backoff runs from the failure.
	before := time.Now().Add(-time.Second)
	if err := s.FinishAttempt("o/r", 1, "h", false, "again"); err != nil {
		t.Fatal(err)
	}
	if a, _, _ = s.GetAttempt("o/r", 1, "h"); a.LastAttemptAt.Before(before.Truncate(time.Second)) {
		t.Errorf("failure did not re-stamp last_attempt_at: %s", a.LastAttemptAt)
	}
}

func TestRevertAttempt(t *testing.T) {
	s := newTestStore(t)
	for i := 0; i < 2; i++ {
		if err := s.BeginAttempt("o/r", 1, "h"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RevertAttempt("o/r", 1, "h"); err != nil {
		t.Fatalf("RevertAttempt: %v", err)
	}
	if a, ok, _ := s.GetAttempt("o/r", 1, "h"); !ok || a.Attempts != 1 {
		t.Errorf("after one revert: %+v ok=%v, want 1 attempt", a, ok)
	}
	if err := s.RevertAttempt("o/r", 1, "h"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.GetAttempt("o/r", 1, "h"); ok {
		t.Error("a fully reverted, unsucceeded record should be gone")
	}
}

func TestPruneAttemptsKeepsWhatProtects(t *testing.T) {
	s := newTestStore(t)
	mustBegin := func(pr int64, head string, n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			if err := s.BeginAttempt("o/r", pr, head); err != nil {
				t.Fatal(err)
			}
		}
	}
	mustBegin(1, "failed-once", 1)
	mustBegin(2, "parked", 3)
	mustBegin(3, "succeeded", 1)
	if err := s.FinishAttempt("o/r", 3, "succeeded", true, ""); err != nil {
		t.Fatal(err)
	}
	mustBegin(4, "parked-closed", 3)
	if err := s.RecordReview(ReviewRecord{Repo: "o/r", PRNumber: 4, ReviewedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkPRClosed("o/r", 4); err != nil {
		t.Fatal(err)
	}

	future := time.Now().Add(time.Hour) // every record is older than this cutoff
	if err := s.PruneAttempts(future, time.Now().Add(-time.Hour), 3); err != nil {
		t.Fatalf("PruneAttempts: %v", err)
	}
	for _, c := range []struct {
		pr   int64
		head string
		keep bool
	}{{1, "failed-once", false}, {2, "parked", true}, {3, "succeeded", true}, {4, "parked-closed", false}} {
		if _, ok, _ := s.GetAttempt("o/r", c.pr, c.head); ok != c.keep {
			t.Errorf("%s: kept=%v, want %v", c.head, ok, c.keep)
		}
	}

	// Past the hard cutoff, everything goes.
	if err := s.PruneAttempts(future, future, 3); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.GetAttempt("o/r", 2, "parked"); ok {
		t.Error("hard cutoff should prune a parked record")
	}
}

func TestDecrementDailyCount(t *testing.T) {
	s := newTestStore(t)
	date := "2026-12-01"

	if err := s.DecrementDailyCount(date); err != nil {
		t.Fatalf("DecrementDailyCount on a missing row: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := s.IncrementDailyCount(date); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := s.DecrementDailyCount(date); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := s.GetDailyCount(date); n != 0 {
		t.Errorf("count = %d, want 0 (never below zero)", n)
	}
}

func TestFailingAttempts(t *testing.T) {
	s := newTestStore(t)
	mustBegin := func(repo string, pr int64, head string) {
		t.Helper()
		if err := s.BeginAttempt(repo, pr, head); err != nil {
			t.Fatal(err)
		}
	}

	mustBegin("o/r", 1, "a") // failed
	if err := s.FinishAttempt("o/r", 1, "a", false, "boom"); err != nil {
		t.Fatal(err)
	}
	mustBegin("o/r", 2, "b") // succeeded
	if err := s.FinishAttempt("o/r", 2, "b", true, ""); err != nil {
		t.Fatal(err)
	}
	mustBegin("o/r", 3, "c") // failed, but the PR is closed
	if err := s.FinishAttempt("o/r", 3, "c", false, "boom"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordReview(ReviewRecord{Repo: "o/r", PRNumber: 3, PRTitle: "closed one", Mode: "live"}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkPRClosed("o/r", 3); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordReview(ReviewRecord{Repo: "o/r", PRNumber: 1, PRTitle: "open one", Mode: "live"}); err != nil {
		t.Fatal(err)
	}

	mustBegin("o/r", 4, "d") // first run still in progress: no error yet

	got, err := s.FailingAttempts(10)
	if err != nil {
		t.Fatalf("FailingAttempts: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d records, want 1: %+v", len(got), got)
	}
	r := got[0]
	if r.PRNumber != 1 || r.HeadOID != "a" || r.Attempts != 1 || r.LastError != "boom" || r.PRTitle != "open one" {
		t.Errorf("record = %+v", r)
	}
}

func TestDailyReviewStatsAndRepoCounts(t *testing.T) {
	s := newTestStore(t)
	rec := func(repo, output, at string, cost float64) {
		t.Helper()
		if err := s.RecordReview(ReviewRecord{Repo: repo, PRNumber: 1, Mode: "live", ReviewOutput: output, CostUSD: cost}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE reviewed_prs SET reviewed_at = ? WHERE id = (SELECT MAX(id) FROM reviewed_prs)`, at); err != nil {
			t.Fatal(err)
		}
	}
	rec("o/a", `{"verdict":"approve"}`, "2026-11-30T10:00:00Z", 1)
	rec("o/a", `{"verdict":"comment"}`, "2026-11-30T23:00:00Z", 0.5)
	rec("o/b", `{"verdict":"request-changes"}`, "2026-12-01T01:00:00Z", 2)
	rec("o/b", `not json`, "2026-12-01T02:00:00Z", 0)
	rec("o/b", `{"verdict":"approve"}`, "2026-11-20T02:00:00Z", 9) // before the window

	since := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	days, err := s.DailyReviewStats(since)
	if err != nil {
		t.Fatalf("DailyReviewStats: %v", err)
	}
	if len(days) != 2 {
		t.Fatalf("days = %+v, want 2", days)
	}
	if d := days[0]; d.Date != "2026-11-30" || d.Approved != 1 || d.Commented != 1 || d.Total() != 2 || d.CostUSD != 1.5 {
		t.Errorf("day 1 = %+v", d)
	}
	if d := days[1]; d.Date != "2026-12-01" || d.ChangesRequest != 1 || d.Other != 1 || d.CostUSD != 2 {
		t.Errorf("day 2 = %+v", d)
	}

	counts, err := s.RepoReviewCounts(since)
	if err != nil {
		t.Fatalf("RepoReviewCounts: %v", err)
	}
	if counts["o/a"] != 2 || counts["o/b"] != 2 {
		t.Errorf("counts = %v", counts)
	}
}

func TestClearAttempt(t *testing.T) {
	s := newTestStore(t)
	for _, pr := range []int64{1, 2} {
		if err := s.BeginAttempt("o/r", pr, "h"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.FinishAttempt("o/r", 2, "h", true, ""); err != nil {
		t.Fatal(err)
	}

	if ok, err := s.ClearAttempt("o/r", 1, "h"); err != nil || !ok {
		t.Errorf("clear failed attempt: ok=%v err=%v", ok, err)
	}
	if _, found, _ := s.GetAttempt("o/r", 1, "h"); found {
		t.Error("failed attempt still present")
	}
	if ok, _ := s.ClearAttempt("o/r", 2, "h"); ok {
		t.Error("a succeeded attempt must not be cleared")
	}
	if ok, _ := s.ClearAttempt("o/r", 3, "h"); ok {
		t.Error("clearing a missing record reported success")
	}
}

func TestRepoLastReviewed(t *testing.T) {
	s := newTestStore(t)
	for _, at := range []string{"2026-11-01T10:00:00Z", "2026-11-20T10:00:00Z"} {
		if err := s.RecordReview(ReviewRecord{Repo: "o/a", PRNumber: 1, Mode: "live"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE reviewed_prs SET reviewed_at = ? WHERE id = (SELECT MAX(id) FROM reviewed_prs)`, at); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.RepoLastReviewed()
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC); !got["o/a"].Equal(want) {
		t.Errorf("last reviewed = %v, want %v", got["o/a"], want)
	}
}

// A run that finishes after its record was cleared (the dashboard's Unpark
// while it was in flight) is still recorded.
func TestFinishAttemptAfterClear(t *testing.T) {
	s := newTestStore(t)
	if err := s.BeginAttempt("o/r", 1, "h"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClearAttempt("o/r", 1, "h"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt("o/r", 1, "h", true, ""); err != nil {
		t.Fatal(err)
	}
	if a, found, _ := s.GetAttempt("o/r", 1, "h"); !found || !a.Succeeded {
		t.Errorf("attempt = %+v found=%v, want the success recorded", a, found)
	}
}

func TestFailingAttemptsSkipsSupersededHeads(t *testing.T) {
	s := newTestStore(t)
	fail := func(pr int64, head, at string) {
		t.Helper()
		if err := s.BeginAttempt("o/r", pr, head); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishAttempt("o/r", pr, head, false, "boom"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE review_attempts SET last_attempt_at = ? WHERE pr_number = ? AND head_oid = ?`, at, pr, head); err != nil {
			t.Fatal(err)
		}
	}
	fail(1, "old", "2026-11-01T10:00:00Z") // superseded by a newer head
	fail(1, "new", "2026-11-02T10:00:00Z")
	fail(2, "x", "2026-11-01T10:00:00Z") // superseded by a later review
	if err := s.RecordReview(ReviewRecord{Repo: "o/r", PRNumber: 2, Mode: "live", ReviewedAt: time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)}); err != nil {
		t.Fatal(err)
	}

	got, err := s.FailingAttempts(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].PRNumber != 1 || got[0].HeadOID != "new" {
		t.Errorf("got %+v, want only PR 1 at the new head", got)
	}
}
