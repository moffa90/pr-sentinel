package daemon

import (
	"log/slog"
	"time"

	"github.com/moffa90/pr-sentinel/internal/activity"
	"github.com/moffa90/pr-sentinel/internal/notifier"
	"github.com/moffa90/pr-sentinel/internal/reviewer"
)

// authTracker follows whether the claude CLI is logged in across poll cycles,
// so an outage is logged and notified once when it starts and once when it
// ends, not on every cycle or for every PR.
type authTracker struct {
	err   error     // last ErrNotLoggedIn seen; nil while logged in
	since time.Time // when the current outage was first seen
}

// observe updates the tracker from a finished cycle. A cycle that ran no
// review says nothing about the login, so the state is kept until a run
// proves otherwise.
func (a *authTracker) observe(r PollResult, notify *notifier.Dispatcher, now time.Time) {
	switch {
	case r.AuthError != nil && a.err == nil:
		a.err, a.since = r.AuthError, now
		slog.Error("claude CLI is not logged in; reviews are paused until it is",
			"fix", reviewer.LoginHint, "error", r.AuthError)
		if notify != nil {
			if err := notify.Notify(notifier.NewAlertEvent("Claude CLI is not logged in. Reviews are paused: " + reviewer.LoginHint + ".")); err != nil {
				slog.Warn("failed to send login alert", "error", err)
			}
		}
	case r.AuthError != nil:
		a.err = r.AuthError
	case r.LoggedIn && a.err != nil:
		slog.Info("claude CLI login restored, reviews resumed", "down_for", now.Sub(a.since).Round(time.Second))
		Activity.Add(activity.LevelOK, "", 0, "Claude CLI login restored; reviews resumed")
		a.err, a.since = nil, time.Time{}
	}
}

// annotate adds the current login outage, if any, to a health snapshot.
func (a *authTracker) annotate(h HealthStatus) HealthStatus {
	if a.err == nil {
		return h
	}
	since := a.since.UTC()
	h.ClaudeAuthError = a.err.Error()
	h.ClaudeAuthErrorSince = &since
	return h
}
