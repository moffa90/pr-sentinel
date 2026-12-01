package daemon

import (
	"fmt"
	"time"

	"github.com/moffa90/pr-sentinel/internal/state"
)

// Limits on paid model runs for one PR at one head commit.
const (
	// maxAttemptsPerHead parks a head after this many failed runs: a PR that
	// fails every time (timeout, unparsable output, a post GitHub keeps
	// refusing) would otherwise be retried every cycle, around the clock.
	maxAttemptsPerHead = 3
	// attemptBackoff is the wait after the first failure; it doubles after
	// each further one (10m, 20m).
	attemptBackoff = 10 * time.Minute
	// attemptRetention is how long an attempt record that protects nothing is
	// kept; attemptHardRetention bounds every record, even a parked or
	// succeeded one on a PR that never closes.
	attemptRetention     = 30 * 24 * time.Hour
	attemptHardRetention = 180 * 24 * time.Hour
)

// attemptGate reports whether the daemon may run the model for a head now,
// given what it has already tried there. A new head (the PR moved) starts
// clean, so a parked PR resumes on its next push.
func attemptGate(a state.Attempt, found bool, now time.Time) (bool, string) {
	if !found {
		return true, ""
	}
	if a.Succeeded {
		// The review was posted; even if recording it failed, never pay for
		// the same head twice.
		return false, "already reviewed this head"
	}
	if a.Attempts < 1 {
		return true, "" // a record with no attempts counts as never tried
	}
	next, parked := nextAttemptAt(a)
	if parked {
		return false, fmt.Sprintf("parked after %d failed attempts", a.Attempts)
	}
	if now.Before(next) {
		return false, fmt.Sprintf("backing off until %s", next.Format(time.RFC3339))
	}
	return true, ""
}

// nextAttemptAt is the retry schedule for a head with failed runs: when the
// next run is allowed, or parked once it has failed maxAttemptsPerHead times.
// attemptGate and DescribeAttempt both use it, so the dashboard can't drift
// from what the daemon does.
func nextAttemptAt(a state.Attempt) (next time.Time, parked bool) {
	if a.Attempts < 1 {
		return time.Time{}, false
	}
	if a.Attempts >= maxAttemptsPerHead {
		return time.Time{}, true
	}
	return a.LastAttemptAt.Add(attemptBackoff << (a.Attempts - 1)), false
}

// DescribeAttempt says, for a head whose last run failed, what the daemon will
// do next, in words for the dashboard: retry on the next cycle, wait out a
// backoff, or stay parked.
func DescribeAttempt(a state.Attempt, now time.Time) string {
	next, parked := nextAttemptAt(a)
	switch {
	case parked:
		return "parked until the PR changes or is unparked"
	case now.Before(next):
		return "next try at " + next.Local().Format("15:04")
	}
	return "retrying on the next cycle"
}

// MaxAttemptsPerHead is how many failed runs park a head.
const MaxAttemptsPerHead = maxAttemptsPerHead
