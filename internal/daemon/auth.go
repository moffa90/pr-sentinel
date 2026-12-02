package daemon

import (
	"log/slog"
	"time"

	"github.com/moffa90/pr-sentinel/internal/activity"
	"github.com/moffa90/pr-sentinel/internal/notifier"
	"github.com/moffa90/pr-sentinel/internal/reviewer"
)

// outage is one way the claude CLI can refuse every run: logged out, or over
// the usage limit.
type outage struct {
	err   error     // last refusal seen; nil while it isn't happening
	since time.Time // when the current outage was first seen
	// resetsAt is when the refusal said it would stop (usage limits only);
	// zero when unknown. Once it passes the outage ends without waiting for a
	// run, since a quiet repo may not run a review for hours.
	resetsAt time.Time
}

// authTracker follows the claude CLI's refusals across poll cycles, so an
// outage is logged and notified once when it starts and once when it ends,
// not on every cycle or for every PR. A cycle that ran no review says nothing
// about either, so the state is kept until a run proves otherwise.
type authTracker struct {
	login outage
	limit outage
}

func (a *authTracker) observe(r PollResult, notify *notifier.Dispatcher, now time.Time) {
	a.login.update(r.AuthError, r.LoggedIn, notify, now, outageText{
		started:  "claude CLI is not logged in; reviews are paused until it is",
		alert:    "Claude CLI is not logged in. Reviews are paused: " + reviewer.LoginHint + ".",
		hint:     reviewer.LoginHint,
		ended:    "claude CLI login restored, reviews resumed",
		endedMsg: "Claude CLI login restored; reviews resumed",
	})
	limitOver := !a.limit.resetsAt.IsZero() && !now.Before(a.limit.resetsAt)
	a.limit.update(r.LimitError, r.Ran || limitOver, notify, now, outageText{
		started:  "claude usage limit reached; reviews are paused until it resets",
		alert:    "Claude usage limit reached. Reviews are paused; " + reviewer.UsageLimitHint + ".",
		hint:     reviewer.UsageLimitHint,
		ended:    "claude usage limit reset, reviews resumed",
		endedMsg: "Claude usage limit reset; reviews resumed",
	})
	if r.LimitError != nil {
		a.limit.resetsAt = limitResetAfter(r.LimitError.Error(), now)
	}
}

// resetGrace is how long after its named reset time a refusal still counts as
// naming that time. Without it, a refusal at 19:00:30 for "resets 7pm" would
// read as 7pm tomorrow.
const resetGrace = 10 * time.Minute

// limitResetAfter is when the outage a refusal seen at now should end on its
// own; zero means wait for a run. A new refusal can name a later reset (e.g.
// the weekly limit after the 5-hour one). One that names a time already
// passed (refused after the reset, the CLI rounding its time) is left to a
// run to clear, rather than pushed a day ahead or ended at once, which would
// start a new outage and alert again on the next refusal.
func limitResetAfter(msg string, now time.Time) time.Time {
	at, ok := reviewer.UsageLimitResetAt(msg, now.Add(-resetGrace))
	if !ok || !at.After(now) {
		return time.Time{}
	}
	return at
}

// outageText is what an outage logs and sends.
type outageText struct{ started, alert, hint, ended, endedMsg string }

// update moves an outage on from a finished cycle: refused starts (or
// continues) it, cleared ends it.
func (o *outage) update(refused error, cleared bool, notify *notifier.Dispatcher, now time.Time, t outageText) {
	switch {
	case refused != nil && o.err == nil:
		o.err, o.since = refused, now
		slog.Error(t.started, "fix", t.hint, "error", refused)
		if notify != nil {
			if err := notify.Notify(notifier.NewAlertEvent(t.alert)); err != nil {
				slog.Warn("failed to send alert", "error", err)
			}
		}
	case refused != nil:
		o.err = refused
	case cleared && o.err != nil:
		slog.Info(t.ended, "down_for", now.Sub(o.since).Round(time.Second))
		Activity.Add(activity.LevelOK, "", 0, t.endedMsg)
		*o = outage{}
	}
}

// annotate adds any current outage to a health snapshot.
func (a *authTracker) annotate(h HealthStatus) HealthStatus {
	if a.login.err != nil {
		since := a.login.since.UTC()
		h.ClaudeAuthError, h.ClaudeAuthErrorSince = a.login.err.Error(), &since
	}
	if a.limit.err != nil {
		since := a.limit.since.UTC()
		h.ClaudeLimitError, h.ClaudeLimitErrorSince = a.limit.err.Error(), &since
		if !a.limit.resetsAt.IsZero() {
			at := a.limit.resetsAt.UTC()
			h.ClaudeLimitResetsAt = &at
		}
	}
	return h
}
