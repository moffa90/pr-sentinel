package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moffa90/pr-sentinel/internal/activity"
	"github.com/moffa90/pr-sentinel/internal/config"
	"github.com/moffa90/pr-sentinel/internal/github"
	"github.com/moffa90/pr-sentinel/internal/notifier"
	"github.com/moffa90/pr-sentinel/internal/reviewer"
	"github.com/moffa90/pr-sentinel/internal/state"
)

// PollOptions holds the resolved options for a single poll cycle.
type PollOptions struct {
	MaxReviewsPerCycle int
	MaxReviewsPerDay   int
	MaxParallelReviews int
	ReviewTimeout      time.Duration
	GitHubUser         string
	ReviewInstructions string
	DisclosureText     string
	AIDisclosure       bool
	Model              reviewer.ModelOptions
	// SkipDailyCount is kept for compatibility and has no effect: the daemon
	// now counts each model run when it starts (failed runs cost money too),
	// and ProcessReview no longer counts, so manual reviews don't use the
	// daemon's budget.
	//
	// Deprecated: no longer read.
	SkipDailyCount bool
}

// PollResult summarises the outcome of a single poll cycle.
type PollResult struct {
	Reviewed int
	Posted   int
	DryRun   int
	Skipped  int
	Errors   int
	// AuthError is the first review error this cycle that wraps
	// reviewer.ErrNotLoggedIn; nil when the claude CLI was never refused.
	AuthError error
	// LimitError is the first review error this cycle that wraps
	// reviewer.ErrUsageLimit.
	LimitError error
	// Ran is true when at least one claude run this cycle reached the model
	// (it succeeded or failed for a reason other than a refusal).
	Ran bool
	// LoggedIn is true when at least one claude run this cycle got past
	// authentication (it succeeded or failed for another reason).
	LoggedIn bool
	// Interrupted counts reviews cut short by daemon shutdown. They are not
	// errors: they say nothing about the PR, and are retried later.
	Interrupted int
	// Failures describes each error counted in Errors, for the dashboard.
	Failures []CycleFailure
}

// CycleFailure is one error in a poll cycle.
type CycleFailure struct {
	Repo     string `json:"repo,omitempty"`
	PRNumber int64  `json:"pr_number,omitempty"`
	Stage    string `json:"stage"` // what failed, e.g. "Review", "Fetching PRs"
	Message  string `json:"message"`
}

// fail counts an error and records what it was.
func (r *PollResult) fail(repo string, pr int64, stage string, err error) {
	r.Errors++
	r.Failures = append(r.Failures, CycleFailure{Repo: repo, PRNumber: pr, Stage: stage, Message: err.Error()})
}

// Activity receives what the daemon is doing, for the live status page.
var Activity = activity.New(activity.DefaultMaxEvents)

// pollNow carries requests for an immediate poll cycle (from the status
// page). It holds one request: asking again while one is pending is a no-op.
var pollNow = make(chan struct{}, 1)

// RequestPoll asks the running daemon for a poll cycle now, even outside the
// schedule window. It returns false when a request is already pending.
func RequestPoll() bool {
	select {
	case pollNow <- struct{}{}:
		return true
	default:
		return false
	}
}

// runReview runs the model for one PR. A variable so tests can stand in for
// the claude CLI.
var runReview = reviewer.RunReviewWithModel

// PollOptionsFromConfig derives PollOptions from a Config.
func PollOptionsFromConfig(cfg config.Config) PollOptions {
	return PollOptions{
		MaxReviewsPerCycle: cfg.MaxReviewsPerCycle,
		MaxReviewsPerDay:   cfg.MaxReviewsPerDay,
		MaxParallelReviews: cfg.MaxParallelReviews,
		ReviewTimeout:      cfg.ReviewTimeout,
		GitHubUser:         cfg.GitHubUser,
		ReviewInstructions: cfg.Review.Instructions,
		DisclosureText:     cfg.Review.DisclosureText,
		AIDisclosure:       cfg.Review.AIDisclosure,
		Model: reviewer.ModelOptions{
			Model:         cfg.Review.Model,
			FallbackModel: cfg.Review.FallbackModel,
		},
	}
}

// shouldSkip returns true when either the per-cycle or per-day limit has been reached.
func shouldSkip(opts PollOptions, cycleCount int, dailyCount int) bool {
	if cycleCount >= opts.MaxReviewsPerCycle {
		return true
	}
	if dailyCount >= opts.MaxReviewsPerDay {
		return true
	}
	return false
}

// PRFetcher abstracts fetching open PRs for a repo. Enables testing
// without hitting the real GitHub API.
type PRFetcher interface {
	FetchOpenPRs(repo string, githubUser string, reviewOwnPRs bool) ([]github.PullRequest, []github.FollowUpCandidate, error)
}

// DiffFingerprinter is optionally implemented by a PRFetcher to fingerprint a
// PR's diff at an exact commit. Without it, unchanged-diff detection is off.
type DiffFingerprinter interface {
	PatchID(repo, baseRef, headOID string) (string, error)
}

// GitHubPRFetcher is the production implementation that calls the gh CLI.
type GitHubPRFetcher struct{}

// PatchID fingerprints the PR diff at headOID through the compare API.
func (g GitHubPRFetcher) PatchID(repo, baseRef, headOID string) (string, error) {
	return github.DiffPatchID(repo, baseRef, headOID)
}

func (g GitHubPRFetcher) FetchOpenPRs(repo string, githubUser string, reviewOwnPRs bool) ([]github.PullRequest, []github.FollowUpCandidate, error) {
	return github.FetchOpenPRs(repo, githubUser, reviewOwnPRs)
}

// reviewWork represents a single PR review to be executed.
type reviewWork struct {
	repo     config.RepoConfig
	pr       github.PullRequest
	prompt   string
	repoPath string
	kind     string // "review" or "follow-up", for the activity feed
}

// reviewOutcome holds the result of a single review execution.
type reviewOutcome struct {
	work   reviewWork
	result reviewer.ReviewResult
	// skipped is set when the run never started because an earlier run this
	// cycle found the claude CLI logged out.
	skipped bool
	// day is the daily_counts date the run was counted under.
	day string
}

// RunPollCycle iterates configured repos, fetches open PRs, runs reviews,
// publishes results, records state, and sends notifications.
func RunPollCycle(ctx context.Context, cfg config.Config, store *state.Store, notify *notifier.Dispatcher) PollResult {
	return RunPollCycleWith(ctx, cfg, store, notify, GitHubPRFetcher{})
}

// RunPollCycleWith is the testable version of RunPollCycle that accepts a PRFetcher.
func RunPollCycleWith(ctx context.Context, cfg config.Config, store *state.Store, notify *notifier.Dispatcher, fetcher PRFetcher) PollResult {
	opts := PollOptionsFromConfig(cfg)
	today := time.Now().UTC().Format("2006-01-02")
	dailyCount, err := store.GetDailyCount(today)
	if err != nil {
		slog.Error("failed to get daily count", "error", err)
	}

	var result PollResult
	cycleCount := 0

	Activity.CycleStarted()
	defer func() {
		Activity.Queued(0)
		Activity.CycleFinished(fmt.Sprintf("%d reviewed, %d skipped, %d error%s", result.Reviewed, result.Skipped, result.Errors, pluralS(result.Errors)))
	}()

	now := time.Now()
	if err := store.PruneAttempts(now.Add(-attemptRetention), now.Add(-attemptHardRetention), maxAttemptsPerHead); err != nil {
		slog.Warn("failed to prune old review attempts", "error", err)
	}

	// Phase 1: Collect work items
	var work []reviewWork
	for _, repo := range cfg.Repos {
		if ctx.Err() != nil {
			break
		}

		slog.Info("polling repo", "repo", repo.Name, "mode", repo.Mode)
		Activity.PollingRepo(repo.Name)

		prs, followUpCandidates, err := fetcher.FetchOpenPRs(repo.Name, opts.GitHubUser, repo.ReviewOwnPRs)
		if err != nil {
			slog.Error("failed to fetch PRs", "repo", repo.Name, "error", err)
			Activity.Add(activity.LevelError, repo.Name, 0, "Fetching PRs failed: "+err.Error())
			result.fail(repo.Name, 0, "Fetching PRs", err)
			continue
		}

		// Every open PR goes through one decision: GitHub's view (did
		// pr-sentinel review it, against which commit) and the stored one.
		type candidate struct {
			pr github.PullRequest
			fu *github.FollowUpCandidate
		}
		var candidates []candidate
		for _, pr := range prs {
			candidates = append(candidates, candidate{pr: pr})
		}
		for i := range followUpCandidates {
			candidates = append(candidates, candidate{pr: followUpCandidates[i].PullRequest, fu: &followUpCandidates[i]})
		}

		for _, c := range candidates {
			if ctx.Err() != nil {
				break
			}
			pr := c.pr

			rec, err := store.GetReview(repo.Name, pr.Number)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				slog.Error("failed to check review state", "repo", repo.Name, "pr", pr.Number, "error", err)
				result.fail(repo.Name, pr.Number, "Reading review state", err)
				continue
			}
			var recPtr *state.ReviewRecord
			if err == nil {
				recPtr = &rec
			}

			var plan reviewPlan
			if c.fu != nil {
				plan = planForCandidate(recPtr, *c.fu)
			} else {
				plan = planUnreviewedOnGitHub(recPtr, pr)
			}

			if plan.kind == planSkip {
				if plan.adoptBaseline && recPtr != nil && pr.HeadOID != "" {
					if err := store.SetHeadOID(recPtr.ID, pr.HeadOID); err != nil {
						slog.Error("failed to record baseline head", "repo", repo.Name, "pr", pr.Number, "error", err)
					} else {
						slog.Info("adopted current head as reviewed baseline", "repo", repo.Name, "pr", pr.Number, "head", pr.HeadOID)
					}
				}
				slog.Debug("no new work, skipping", "repo", repo.Name, "pr", pr.Number, "reason", plan.reason)
				result.Skipped++
				continue
			}

			attempt, tried, err := store.GetAttempt(repo.Name, pr.Number, pr.HeadOID)
			if err != nil {
				slog.Error("failed to read review attempts", "repo", repo.Name, "pr", pr.Number, "error", err)
				result.fail(repo.Name, pr.Number, "Reading review attempts", err)
				continue
			}
			if ok, why := attemptGate(attempt, tried, time.Now()); !ok {
				slog.Debug("not retrying this head yet", "repo", repo.Name, "pr", pr.Number, "head", pr.HeadOID, "reason", why)
				result.Skipped++
				continue
			}

			// The budget is checked before fingerprinting: once it's spent,
			// fetching diffs would only cost API calls. shouldSkip only reads
			// the counters, so an identical-change skip still costs nothing.
			if shouldSkip(opts, cycleCount, dailyCount) {
				slog.Info("review limit reached, skipping", "repo", repo.Name, "pr", pr.Number)
				result.Skipped++
				continue
			}

			// Skip a head whose change is identical to what was reviewed: a
			// rebase onto a moved base, a restack, or an "Update branch" merge.
			if fp, ok := fetcher.(DiffFingerprinter); ok && pr.HeadOID != "" && pr.BaseRef != "" {
				patchID, err := fp.PatchID(repo.Name, pr.BaseRef, pr.HeadOID)
				switch {
				case err != nil:
					slog.Warn("could not fingerprint diff, reviewing anyway", "repo", repo.Name, "pr", pr.Number, "error", err)
				case patchID == "":
					slog.Debug("empty diff, skipping", "repo", repo.Name, "pr", pr.Number, "head", pr.HeadOID)
					result.Skipped++
					continue
				case plan.kind == planFollowUp && recPtr != nil && recPtr.HeadOID == plan.prevOID && recPtr.PatchID == patchID:
					// Same change as the stored review the follow-up is measured
					// from (a newer review from another host has no stored
					// fingerprint to match). Record the new head as reviewed so
					// later cycles skip it without fetching the diff again.
					if err := store.SetHeadOID(recPtr.ID, pr.HeadOID); err != nil {
						slog.Error("failed to record equivalent head", "repo", repo.Name, "pr", pr.Number, "error", err)
					}
					slog.Info("same change as the reviewed commit, skipping", "repo", repo.Name, "pr", pr.Number,
						"reviewed", plan.prevOID, "head", pr.HeadOID, "patch_id", patchID)
					result.Skipped++
					continue
				default:
					pr.PatchID = patchID
				}
			}

			var prompt string
			if plan.kind == planNew {
				prompt = reviewer.BuildReviewPrompt(reviewer.ReviewParams{
					Repo:     repo.Name,
					PRNumber: pr.Number,
					PRTitle:  pr.Title,
					PRAuthor: pr.Author,
					Files:    pr.Files,
					Adds:     pr.Additions,
					Dels:     pr.Deletions,
					HeadOID:  pr.HeadOID,
				})
			} else {
				previousReview := ""
				if recPtr != nil {
					previousReview = recPtr.ReviewOutput
				}
				prompt = reviewer.BuildFollowUpPrompt(reviewer.FollowUpParams{
					Repo:            repo.Name,
					PRNumber:        pr.Number,
					PRTitle:         pr.Title,
					PRAuthor:        pr.Author,
					Files:           pr.Files,
					Adds:            pr.Additions,
					Dels:            pr.Deletions,
					PreviousReview:  previousReview,
					NewCommitCount:  plan.newCommits,
					HeadOID:         pr.HeadOID,
					PreviousHeadOID: plan.prevOID,
					Rewritten:       plan.rewritten,
				})
				slog.Info("queued follow-up review", "repo", repo.Name, "pr", pr.Number,
					"new_commits", plan.newCommits, "rewritten", plan.rewritten,
					"reviewed", plan.prevOID, "head", pr.HeadOID)
			}

			kind := "review"
			if plan.kind != planNew {
				kind = "follow-up"
			}
			work = append(work, reviewWork{
				repo:     repo,
				pr:       pr,
				prompt:   prompt,
				repoPath: config.ExpandPath(repo.Path),
				kind:     kind,
			})

			cycleCount++
			dailyCount++
		}

		// Detect closed PRs: check tracked PRs not in the open list
		detectClosedPRs(store, repo.Name, prs, followUpCandidates)
	}

	slog.Debug("work items collected", "items", len(work))

	if len(work) == 0 {
		slog.Info("poll cycle complete",
			"reviewed", result.Reviewed,
			"posted", result.Posted,
			"dry_run", result.DryRun,
			"skipped", result.Skipped,
			"errors", result.Errors,
		)
		return result
	}

	slog.Info("starting reviews", "count", len(work), "parallel", opts.MaxParallelReviews)
	Activity.Queued(len(work))

	// Phase 2: Execute reviews in parallel
	parallel := opts.MaxParallelReviews
	if parallel <= 0 {
		parallel = 1
	}
	sem := make(chan struct{}, parallel)
	outcomes := make(chan reviewOutcome, len(work))
	var wg sync.WaitGroup
	// Once one run finds the CLI logged out, every later one would fail the
	// same way; runs that haven't started yet are skipped.
	var loggedOut atomic.Bool

	for _, w := range work {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(w reviewWork) {
			defer wg.Done()
			select {
			case sem <- struct{}{}: // acquire
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }() // release

			if loggedOut.Load() {
				outcomes <- reviewOutcome{work: w, skipped: true}
				return
			}

			// Record the attempt and count it against the daily budget before
			// the model runs: a timeout or crash costs money too.
			day := time.Now().UTC().Format("2006-01-02")
			if err := store.BeginAttempt(w.repo.Name, w.pr.Number, w.pr.HeadOID); err != nil {
				slog.Error("failed to record review attempt", "repo", w.repo.Name, "pr", w.pr.Number, "error", err)
			}
			if err := store.IncrementDailyCount(day); err != nil {
				slog.Error("failed to increment daily count", "error", err)
			}

			slog.Info("reviewing PR", "repo", w.repo.Name, "pr", w.pr.Number, "title", w.pr.Title)
			slog.Debug("starting review subprocess", "repo", w.repo.Name, "pr", w.pr.Number, "repoPath", w.repoPath)
			Activity.ReviewStarted(activity.Run{Repo: w.repo.Name, PRNumber: w.pr.Number, Title: w.pr.Title, Kind: w.kind})
			rr := runReview(ctx, w.repoPath, w.prompt, opts.ReviewInstructions, w.repo.ReviewInstructions, opts.ReviewTimeout, opts.Model)
			Activity.ReviewEnded(w.repo.Name, w.pr.Number)
			if reviewer.Blocked(rr.Error) {
				loggedOut.Store(true) // logged out or over the usage limit: the rest would fail too
			}
			switch {
			case rr.Error != nil:
				// A failed run can still have spent money (e.g. an error after
				// tokens were used); log it so the spend is on record.
				slog.Info("review complete", "repo", w.repo.Name, "pr", w.pr.Number, "duration", rr.Duration.Round(time.Second), "cost_usd", rr.CostUSD, "models", strings.Join(rr.Models, ","))
			case rr.Review != nil:
				slog.Info("review complete", "repo", w.repo.Name, "pr", w.pr.Number, "duration", rr.Duration.Round(time.Second), "verdict", rr.Review.Verdict, "findings", rr.Review.FindingsSummary(), "cost_usd", rr.CostUSD, "models", strings.Join(rr.Models, ","))
			default:
				slog.Info("review complete", "repo", w.repo.Name, "pr", w.pr.Number, "duration", rr.Duration.Round(time.Second), "cost_usd", rr.CostUSD, "models", strings.Join(rr.Models, ","))
			}
			outcomes <- reviewOutcome{work: w, result: rr, day: day}
		}(w)
	}

	// Close outcomes channel when all goroutines finish
	go func() {
		wg.Wait()
		close(outcomes)
	}()

	// Phase 3: Process outcomes sequentially
	for o := range outcomes {
		if o.skipped {
			slog.Debug("claude CLI is not logged in, not starting review", "repo", o.work.repo.Name, "pr", o.work.pr.Number)
			result.Skipped++
			continue
		}
		if reviewer.Blocked(o.result.Error) {
			// The CLI refused before any model ran (logged out, or over the
			// usage limit): nothing was spent and nothing was learned about
			// the PR, so neither the budget nor the PR's attempt count should
			// move. The daemon logs and notifies once per outage (RunDaemon),
			// not once per PR.
			slog.Debug("review refused by the claude CLI", "repo", o.work.repo.Name, "pr", o.work.pr.Number, "error", o.result.Error)
			switch {
			case errors.Is(o.result.Error, reviewer.ErrNotLoggedIn):
				if result.AuthError == nil {
					result.AuthError = o.result.Error
					Activity.Add(activity.LevelError, o.work.repo.Name, o.work.pr.Number, "Claude CLI is not logged in; reviews are paused")
				}
			default:
				// The CLI checks the login before the quota, so a quota
				// refusal proves the login works. ErrUsageLimit is only set
				// for the specific quota wording on a run that spent nothing
				// (reviewer.IsUsageLimitMessage, cliError), so a stray
				// message can't clear a real login outage.
				result.LoggedIn = true
				if result.LimitError == nil {
					result.LimitError = o.result.Error
					Activity.Add(activity.LevelWarn, o.work.repo.Name, o.work.pr.Number, "Claude usage limit reached; reviews are paused until it resets")
				}
			}
			settleAttempt(store, o.work, o.result.Error)
			if err := store.DecrementDailyCount(o.day); err != nil {
				slog.Error("failed to refund daily count", "error", err)
			}
			result.fail(o.work.repo.Name, o.work.pr.Number, "Review", o.result.Error)
			continue
		}
		if !errors.Is(o.result.Error, context.Canceled) {
			result.LoggedIn = true
			result.Ran = true
		}
		if errors.Is(o.result.Error, context.Canceled) {
			// Cut short by shutdown: settleAttempt keeps it from counting
			// toward parking, and it is reviewed again on a later cycle.
			slog.Info("review interrupted by shutdown; it will be retried", "repo", o.work.repo.Name, "pr", o.work.pr.Number)
			settleAttempt(store, o.work, o.result.Error)
			result.Interrupted++
			continue
		}
		if o.result.Error != nil {
			slog.Error("review failed", "repo", o.work.repo.Name, "pr", o.work.pr.Number, "error", o.result.Error)
			Activity.Add(activity.LevelError, o.work.repo.Name, o.work.pr.Number, "Review failed: "+o.result.Error.Error())
			settleAttempt(store, o.work, o.result.Error)
			result.fail(o.work.repo.Name, o.work.pr.Number, "Review", o.result.Error)
			continue
		}

		po, err := ProcessReview(store, notify, opts, o.work.repo, o.work.pr, o.result)
		if err != nil {
			slog.Error("failed to publish review", "repo", o.work.repo.Name, "pr", o.work.pr.Number, "error", err)
			Activity.Add(activity.LevelError, o.work.repo.Name, o.work.pr.Number, "Publishing failed: "+err.Error())
			finishAttempt(store, o.work, err)
			result.fail(o.work.repo.Name, o.work.pr.Number, "Publishing", err)
			continue
		}
		finishAttempt(store, o.work, nil)
		verdict := ""
		if o.result.Review != nil {
			verdict = string(o.result.Review.Verdict)
		}
		Activity.AddReview(o.work.repo.Name, o.work.pr.Number, verdict, outcomeMessage(o, po.Posted))
		if po.Posted {
			result.Posted++
		} else {
			result.DryRun++
		}
		result.Reviewed++
	}

	slog.Info("poll cycle complete",
		"reviewed", result.Reviewed,
		"posted", result.Posted,
		"dry_run", result.DryRun,
		"skipped", result.Skipped,
		"errors", result.Errors,
		"interrupted", result.Interrupted,
	)

	return result
}

// outcomeMessage summarises a published review for the activity feed. Cost is
// left out: the dashboard doesn't show it (the daemon log still has it).
func outcomeMessage(o reviewOutcome, posted bool) string {
	msg := "Reviewed in dry run (not posted)"
	if posted {
		msg = "Posted review"
	}
	if r := o.result.Review; r != nil {
		msg += fmt.Sprintf(": %s · %s", verdictLabel(r.Verdict), r.FindingsSummary())
	}
	return msg + fmt.Sprintf(" · took %s", o.result.Duration.Round(time.Second))
}

// verdictLabel is a verdict as people read it.
func verdictLabel(v reviewer.Verdict) string {
	switch v {
	case reviewer.VerdictApprove:
		return "Approved"
	case reviewer.VerdictRequestChanges:
		return "Changes requested"
	default:
		return "Comment"
	}
}

// pluralS is "s" unless n is 1.
func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// detectClosedPRs checks if any tracked PRs in the DB are no longer open.
// Uses gh pr view to safely confirm closure (avoids false positives from pagination).
func detectClosedPRs(store *state.Store, repo string, openPRs []github.PullRequest, followUps []github.FollowUpCandidate) {
	tracked, err := store.TrackedOpenPRNumbers(repo)
	if err != nil {
		slog.Error("failed to get tracked PRs", "repo", repo, "error", err)
		return
	}
	if len(tracked) == 0 {
		return
	}

	// Build set of open PR numbers (from both new PRs and follow-up candidates)
	open := make(map[int64]struct{})
	for _, pr := range openPRs {
		open[pr.Number] = struct{}{}
	}
	for _, fu := range followUps {
		open[fu.Number] = struct{}{}
	}

	for _, prNum := range tracked {
		if _, isOpen := open[prNum]; isOpen {
			continue
		}

		// PR not in open list — confirm via gh pr view before marking
		prState, err := github.GetPRState(repo, prNum)
		if err != nil {
			slog.Debug("could not check PR state", "repo", repo, "pr", prNum, "error", err)
			continue
		}

		if prState == "MERGED" || prState == "CLOSED" {
			slog.Info("PR closed", "repo", repo, "pr", prNum, "state", prState)
			if err := store.MarkPRClosed(repo, prNum); err != nil {
				slog.Error("failed to mark PR closed", "repo", repo, "pr", prNum, "error", err)
			}
		}
	}
}

// hasLabel checks if the given label exists in the labels list.
func hasLabel(labels []string, target string) bool {
	for _, l := range labels {
		if strings.EqualFold(l, target) {
			return true
		}
	}
	return false
}

// RunDaemon starts the poll loop. It runs a cycle immediately, then on every
// tick of cfg.PollInterval until the context is cancelled.
func RunDaemon(ctx context.Context, cfg config.Config, store *state.Store, notify *notifier.Dispatcher) error {
	slog.Info("daemon starting", "poll_interval", cfg.PollInterval)

	cycleCount := 0
	wasOutsideSchedule := false
	var auth authTracker

	// runCycle runs one poll cycle; force skips the schedule guard (a cycle
	// someone asked for explicitly).
	runCycle := func(force bool) {
		// Schedule guard: skip cycle if outside configured window
		if !force && !cfg.Schedule.IsEmpty() {
			now := time.Now()
			if !cfg.Schedule.IsActive(now) {
				next := cfg.Schedule.NextWindowOpen(now)
				if !wasOutsideSchedule {
					Activity.Note(activity.KindScheduleClosed, "", 0, "Schedule window closed; polling paused")
					if !next.IsZero() {
						slog.Info("schedule window closed, pausing", "next_open", next.Format("Mon 15:04 MST"))
					} else {
						slog.Info("schedule window closed, pausing")
					}
					wasOutsideSchedule = true
				} else {
					slog.Debug("outside schedule, skipping cycle")
				}

				nextChange := ""
				if !next.IsZero() {
					nextChange = next.Format(time.RFC3339)
				}
				if err := WriteHealth(auth.annotate(HealthStatus{
					LastPoll:         time.Now().UTC(),
					CycleCount:       cycleCount,
					LastErrors:       0,
					PID:              os.Getpid(),
					ScheduleActive:   false,
					NextWindowChange: nextChange,
				})); err != nil {
					slog.Error("failed to write health file", "error", err)
				}
				return
			}

			if wasOutsideSchedule {
				slog.Info("schedule window open, resuming polls")
				Activity.Note(activity.KindScheduleOpen, "", 0, "Schedule window open; polling resumed")
				wasOutsideSchedule = false
			}
		}

		// Hot-reload config each cycle
		freshCfg, loadErr := config.Load(config.DefaultConfigPath())
		if loadErr != nil {
			slog.Warn("config reload failed, using previous config", "error", loadErr)
		} else {
			cfg = freshCfg
			notify = BuildNotifier(cfg)
		}

		result := RunPollCycle(ctx, cfg, store, notify)
		cycleCount++
		auth.observe(result, notify, time.Now())

		if err := WriteHealth(auth.annotate(HealthStatus{
			LastPoll:       time.Now().UTC(),
			CycleCount:     cycleCount,
			LastErrors:     result.Errors,
			LastFailures:   result.Failures,
			PID:            os.Getpid(),
			ScheduleActive: true,
		})); err != nil {
			slog.Error("failed to write health file", "error", err)
		}
	}

	Activity.Note(activity.KindDaemon, "", 0, "Daemon started")

	// Run immediately on start.
	runCycle(false)

	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()
	Activity.NextPollAt(time.Now().Add(cfg.PollInterval))

	for {
		select {
		case <-ctx.Done():
			slog.Info("daemon stopping", "reason", ctx.Err())
			return ctx.Err()
		case <-ticker.C:
			runCycle(false)
			// A cycle longer than the interval would leave a tick pending and
			// start the next one at once; restart the interval from now so the
			// page's "next check" countdown is right.
			ticker.Reset(cfg.PollInterval)
			Activity.NextPollAt(time.Now().Add(cfg.PollInterval))
		case <-pollNow:
			slog.Info("poll requested from the status page")
			runCycle(true)
			ticker.Reset(cfg.PollInterval)
			Activity.NextPollAt(time.Now().Add(cfg.PollInterval))
		}
	}
}

// BuildNotifier creates a Dispatcher from the notification settings in cfg.
func BuildNotifier(cfg config.Config) *notifier.Dispatcher {
	var notifiers []notifier.Notifier

	if cfg.Notifications.MacOS {
		notifiers = append(notifiers, notifier.NewMacOSNotifier())
	}
	if cfg.Notifications.Slack.Enabled && cfg.Notifications.Slack.WebhookURL != "" {
		notifiers = append(notifiers, notifier.NewSlackNotifier(cfg.Notifications.Slack.WebhookURL))
	}
	if cfg.Notifications.Teams.Enabled && cfg.Notifications.Teams.WebhookURL != "" {
		notifiers = append(notifiers, notifier.NewTeamsNotifier(cfg.Notifications.Teams.WebhookURL))
	}
	if cfg.Notifications.Webhook.Enabled && cfg.Notifications.Webhook.URL != "" {
		notifiers = append(notifiers, notifier.NewWebhookNotifier(cfg.Notifications.Webhook.URL))
	}

	return notifier.NewDispatcher(notifiers...)
}

// settleAttempt records a run that failed. A run cancelled by daemon shutdown
// (the reviewer wraps context.Canceled) or refused because the claude CLI
// won't run (reviewer.Blocked: logged out or over the usage limit) says
// nothing about the PR: it is reverted from the attempt count, so
// restarts, expired logins and usage limits can't park a PR. Any other
// failure counts toward parking.
func settleAttempt(store *state.Store, w reviewWork, runErr error) {
	if errors.Is(runErr, context.Canceled) || reviewer.Blocked(runErr) {
		if err := store.RevertAttempt(w.repo.Name, w.pr.Number, w.pr.HeadOID); err != nil {
			slog.Error("failed to revert interrupted attempt", "repo", w.repo.Name, "pr", w.pr.Number, "error", err)
		}
		return
	}
	finishAttempt(store, w, runErr)
}

// finishAttempt records a run's outcome, warning once when a head is parked.
func finishAttempt(store *state.Store, w reviewWork, runErr error) {
	errMsg := ""
	if runErr != nil {
		errMsg = runErr.Error()
	}
	if err := store.FinishAttempt(w.repo.Name, w.pr.Number, w.pr.HeadOID, runErr == nil, errMsg); err != nil {
		slog.Error("failed to record review attempt outcome", "repo", w.repo.Name, "pr", w.pr.Number, "error", err)
		return
	}
	if runErr == nil {
		return
	}
	if a, ok, _ := store.GetAttempt(w.repo.Name, w.pr.Number, w.pr.HeadOID); ok && a.Attempts >= maxAttemptsPerHead {
		slog.Warn("review parked: no more attempts at this head until the PR changes",
			"repo", w.repo.Name, "pr", w.pr.Number, "head", w.pr.HeadOID, "attempts", a.Attempts, "last_error", errMsg)
	}
}
