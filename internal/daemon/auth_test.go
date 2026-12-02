package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/moffa90/pr-sentinel/internal/config"
	"github.com/moffa90/pr-sentinel/internal/github"
	"github.com/moffa90/pr-sentinel/internal/notifier"
	"github.com/moffa90/pr-sentinel/internal/reviewer"
	"github.com/moffa90/pr-sentinel/internal/state"
)

// stubReview replaces the claude CLI for the test, counting calls.
func stubReview(t *testing.T, fn func() reviewer.ReviewResult) *int {
	t.Helper()
	calls := 0
	orig := runReview
	runReview = func(context.Context, string, string, string, string, time.Duration, reviewer.ModelOptions) reviewer.ReviewResult {
		calls++
		return fn()
	}
	t.Cleanup(func() { runReview = orig })
	return &calls
}

var errLoggedOut = fmt.Errorf("%w: exit status 1: Not logged in · Please run /login", reviewer.ErrNotLoggedIn)

// A logged-out CLI costs nothing and says nothing about the PR: the run is
// refunded from the daily budget, the PR isn't moved toward parking, and the
// rest of the cycle's runs are not started.
func TestRunPollCycleWith_LoggedOutIsFreeAndStopsTheCycle(t *testing.T) {
	store := testStore(t)
	cfg := testConfig(config.RepoConfig{Name: "o/r", Path: missingRepo, Mode: config.ModeDryRun})
	fetcher := mockFetcher{prs: map[string][]github.PullRequest{
		"o/r": {
			{Repo: "o/r", Number: 1, HeadOID: "h1", CommitOIDs: []string{"h1"}},
			{Repo: "o/r", Number: 2, HeadOID: "h2", CommitOIDs: []string{"h2"}},
		},
	}}
	calls := stubReview(t, func() reviewer.ReviewResult { return reviewer.ReviewResult{Error: errLoggedOut} })

	r := RunPollCycleWith(context.Background(), cfg, store, nil, fetcher)

	if !errors.Is(r.AuthError, reviewer.ErrNotLoggedIn) {
		t.Errorf("AuthError = %v, want ErrNotLoggedIn", r.AuthError)
	}
	if r.LoggedIn {
		t.Error("LoggedIn should be false when every run was refused")
	}
	if *calls != 1 {
		t.Errorf("claude ran %d times, want 1 (the rest of the cycle is skipped)", *calls)
	}
	if r.Errors != 1 || r.Skipped != 1 {
		t.Errorf("errors=%d skipped=%d, want 1/1", r.Errors, r.Skipped)
	}
	for _, pr := range []int64{1, 2} {
		if _, ok, _ := store.GetAttempt("o/r", pr, fmt.Sprintf("h%d", pr)); ok {
			t.Errorf("PR %d has an attempt record; a logged-out run must not count toward parking", pr)
		}
	}
	if n, _ := store.GetDailyCount(time.Now().UTC().Format("2006-01-02")); n != 0 {
		t.Errorf("daily count = %d, want 0 (a refused run is refunded)", n)
	}
}

func TestRunPollCycleWith_OtherFailureMeansLoggedIn(t *testing.T) {
	store := testStore(t)
	cfg := testConfig(config.RepoConfig{Name: "o/r", Path: missingRepo, Mode: config.ModeDryRun})
	fetcher := mockFetcher{prs: map[string][]github.PullRequest{
		"o/r": {{Repo: "o/r", Number: 1, HeadOID: "h1", CommitOIDs: []string{"h1"}}},
	}}
	stubReview(t, func() reviewer.ReviewResult { return reviewer.ReviewResult{Error: errors.New("review timed out")} })

	r := RunPollCycleWith(context.Background(), cfg, store, nil, fetcher)
	if r.AuthError != nil || !r.LoggedIn {
		t.Errorf("AuthError=%v LoggedIn=%v, want nil/true", r.AuthError, r.LoggedIn)
	}
}

type recordingNotifier struct{ events []notifier.Event }

func (n *recordingNotifier) Notify(e notifier.Event) error {
	n.events = append(n.events, e)
	return nil
}

func TestAuthTracker_AlertsOncePerOutage(t *testing.T) {
	rec := &recordingNotifier{}
	d := notifier.NewDispatcher(rec)
	var a authTracker
	t0 := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)

	a.observe(PollResult{AuthError: errLoggedOut}, d, t0)
	a.observe(PollResult{AuthError: errLoggedOut}, d, t0.Add(10*time.Minute))
	a.observe(PollResult{}, d, t0.Add(20*time.Minute)) // no runs: still down

	if len(rec.events) != 1 || rec.events[0].Alert == "" || !strings.Contains(rec.events[0].Alert, "/login") {
		t.Fatalf("events = %+v, want one login alert", rec.events)
	}
	h := a.annotate(HealthStatus{})
	if h.ClaudeAuthError == "" || h.ClaudeAuthErrorSince == nil || !h.ClaudeAuthErrorSince.Equal(t0) {
		t.Errorf("health = %+v, want the outage since %s", h, t0)
	}

	a.observe(PollResult{LoggedIn: true}, d, t0.Add(30*time.Minute))
	if h := a.annotate(HealthStatus{}); h.ClaudeAuthError != "" || h.ClaudeAuthErrorSince != nil {
		t.Errorf("health = %+v, want the outage cleared", h)
	}

	a.observe(PollResult{AuthError: errLoggedOut}, d, t0.Add(40*time.Minute))
	if len(rec.events) != 2 {
		t.Errorf("got %d alerts, want a second one for a new outage", len(rec.events))
	}
}

func TestDescribeAttempt(t *testing.T) {
	now := time.Now()
	if got := DescribeAttempt(attemptAt(3, now), now); !strings.Contains(got, "parked") {
		t.Errorf("got %q, want parked", got)
	}
	if got := DescribeAttempt(attemptAt(1, now.Add(-time.Hour)), now); got != "retrying on the next cycle" {
		t.Errorf("got %q", got)
	}
}

func attemptAt(n int, at time.Time) state.Attempt {
	return state.Attempt{Attempts: n, LastAttemptAt: at}
}

func TestRequestPollHoldsOneRequest(t *testing.T) {
	for len(pollNow) > 0 {
		<-pollNow
	}
	if !RequestPoll() {
		t.Fatal("first request should be queued")
	}
	if RequestPoll() {
		t.Error("a second request while one is pending should report false")
	}
	<-pollNow
}

// A review cut short by shutdown is not an error, and a real failure is
// recorded with what failed.
func TestRunPollCycleWith_InterruptedIsNotAnErrorAndFailuresAreRecorded(t *testing.T) {
	store := testStore(t)
	cfg := testConfig(config.RepoConfig{Name: "o/r", Path: missingRepo, Mode: config.ModeDryRun})
	fetcher := mockFetcher{prs: map[string][]github.PullRequest{
		"o/r": {{Repo: "o/r", Number: 1, HeadOID: "h1", CommitOIDs: []string{"h1"}}},
	}}

	stubReview(t, func() reviewer.ReviewResult {
		return reviewer.ReviewResult{Error: fmt.Errorf("review cancelled: %w", context.Canceled)}
	})
	r := RunPollCycleWith(context.Background(), cfg, store, nil, fetcher)
	if r.Errors != 0 || r.Interrupted != 1 || len(r.Failures) != 0 {
		t.Errorf("errors=%d interrupted=%d failures=%v, want 0/1/none", r.Errors, r.Interrupted, r.Failures)
	}
	if _, found, _ := store.GetAttempt("o/r", 1, "h1"); found {
		t.Error("an interrupted run must not count toward parking")
	}

	stubReview(t, func() reviewer.ReviewResult { return reviewer.ReviewResult{Error: errors.New("review timed out")} })
	r = RunPollCycleWith(context.Background(), cfg, store, nil, fetcher)
	if r.Errors != 1 || len(r.Failures) != 1 {
		t.Fatalf("errors=%d failures=%v, want one recorded failure", r.Errors, r.Failures)
	}
	if f := r.Failures[0]; f.Repo != "o/r" || f.PRNumber != 1 || f.Stage != "Review" || f.Message != "review timed out" {
		t.Errorf("failure = %+v", f)
	}
}

var errOverLimit = fmt.Errorf("%w: exit status 1: You've hit your 5-hour limit · resets 2:30pm", reviewer.ErrUsageLimit)

// A usage-limit refusal is free and can't park a PR, like a logout; it also
// proves the login works.
func TestRunPollCycleWith_UsageLimitIsFree(t *testing.T) {
	store := testStore(t)
	cfg := testConfig(config.RepoConfig{Name: "o/r", Path: missingRepo, Mode: config.ModeDryRun})
	fetcher := mockFetcher{prs: map[string][]github.PullRequest{
		"o/r": {
			{Repo: "o/r", Number: 1, HeadOID: "h1", CommitOIDs: []string{"h1"}},
			{Repo: "o/r", Number: 2, HeadOID: "h2", CommitOIDs: []string{"h2"}},
		},
	}}
	calls := stubReview(t, func() reviewer.ReviewResult { return reviewer.ReviewResult{Error: errOverLimit} })

	r := RunPollCycleWith(context.Background(), cfg, store, nil, fetcher)
	if !errors.Is(r.LimitError, reviewer.ErrUsageLimit) || r.AuthError != nil || !r.LoggedIn || r.Ran {
		t.Errorf("limit=%v auth=%v loggedIn=%v ran=%v", r.LimitError, r.AuthError, r.LoggedIn, r.Ran)
	}
	if *calls != 1 || r.Skipped != 1 {
		t.Errorf("claude ran %d times, skipped %d; want 1 and 1", *calls, r.Skipped)
	}
	if _, found, _ := store.GetAttempt("o/r", 1, "h1"); found {
		t.Error("a usage-limit refusal must not count toward parking")
	}
	if n, _ := store.GetDailyCount(time.Now().UTC().Format("2006-01-02")); n != 0 {
		t.Errorf("daily count = %d, want 0", n)
	}
}

func TestAuthTracker_UsageLimitOutage(t *testing.T) {
	rec := &recordingNotifier{}
	d := notifier.NewDispatcher(rec)
	var a authTracker
	t0 := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)

	a.observe(PollResult{LimitError: errOverLimit, LoggedIn: true}, d, t0)
	a.observe(PollResult{LimitError: errOverLimit, LoggedIn: true}, d, t0.Add(10*time.Minute))
	if len(rec.events) != 1 || !strings.Contains(rec.events[0].Alert, "usage limit") {
		t.Fatalf("events = %+v, want one usage-limit alert", rec.events)
	}
	if h := a.annotate(HealthStatus{}); h.ClaudeLimitError == "" || h.ClaudeAuthError != "" {
		t.Errorf("health = %+v", h)
	}
	a.observe(PollResult{LoggedIn: true, Ran: true}, d, t0.Add(20*time.Minute))
	if h := a.annotate(HealthStatus{}); h.ClaudeLimitError != "" {
		t.Errorf("health = %+v, want the limit cleared after a run", h)
	}
}

// A quiet repo may not run a review for hours after the limit resets, so the
// outage ends at the reset time the refusal named, without waiting for a run.
func TestAuthTracker_UsageLimitEndsAtItsResetTime(t *testing.T) {
	var a authTracker
	t0 := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC) // refusal says 2:30pm
	a.observe(PollResult{LimitError: errOverLimit, LoggedIn: true}, nil, t0)

	h := a.annotate(HealthStatus{})
	want := time.Date(2026, 12, 1, 14, 30, 0, 0, time.UTC)
	if h.ClaudeLimitResetsAt == nil || !h.ClaudeLimitResetsAt.Equal(want) {
		t.Fatalf("resets at %v, want %v", h.ClaudeLimitResetsAt, want)
	}
	if !h.UsageLimited(t0.Add(29*time.Minute)) || h.UsageLimited(want) {
		t.Error("UsageLimited should hold until the reset time and end at it")
	}

	a.observe(PollResult{}, nil, t0.Add(20*time.Minute)) // nothing ran, before the reset
	if a.annotate(HealthStatus{}).ClaudeLimitError == "" {
		t.Fatal("outage ended before its reset time")
	}
	a.observe(PollResult{}, nil, want) // nothing ran, reset time reached
	if h := a.annotate(HealthStatus{}); h.ClaudeLimitError != "" || h.ClaudeLimitResetsAt != nil {
		t.Errorf("health = %+v, want the limit cleared at its reset time", h)
	}

	// Without a readable reset time it waits for a run, as before.
	a.observe(PollResult{LimitError: fmt.Errorf("%w: Claude AI usage limit reached", reviewer.ErrUsageLimit)}, nil, t0)
	a.observe(PollResult{}, nil, t0.Add(48*time.Hour))
	if a.annotate(HealthStatus{}).ClaudeLimitError == "" {
		t.Error("an outage without a reset time ended without a run")
	}
}

// A refusal just after the time it names (the CLI rounds it) must not push
// the reset a day ahead, nor end the outage at once; a run clears it.
func TestLimitResetAfter(t *testing.T) {
	at := time.Date(2026, 12, 1, 19, 0, 30, 0, time.UTC)
	if got := limitResetAfter("resets 7pm (UTC)", at); !got.IsZero() {
		t.Errorf("got %v, want zero (wait for a run), not tomorrow", got)
	}
	want := time.Date(2026, 12, 1, 19, 30, 0, 0, time.UTC)
	if got := limitResetAfter("resets 7:30pm (UTC)", at); !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := limitResetAfter("resets 9am (UTC)", at); !got.Equal(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("got %v, want tomorrow 9am", got)
	}
}
