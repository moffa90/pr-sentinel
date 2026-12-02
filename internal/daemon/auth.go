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
		// A new refusal can name a later reset (e.g. the weekly limit after
		// the 5-hour one); unreadable means wait for a run.
		a.limit.resetsAt, _ = reviewer.UsageLimitResetAt(r.LimitError.Error(), now)
	}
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
