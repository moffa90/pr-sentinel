package web

import (
	"strings"
	"testing"
	"time"

	"github.com/moffa90/pr-sentinel/internal/activity"
	"github.com/moffa90/pr-sentinel/internal/daemon"
)

func TestPageStateMood(t *testing.T) {
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	live := func(s activity.Snapshot) Status { return Status{GeneratedAt: now, HasLive: true, Live: s} }
	cycled := activity.Snapshot{Cycle: activity.Cycle{Number: 3}}
	posted := func(verdict string, ago time.Duration) activity.Snapshot {
		s := cycled
		s.Events = []activity.Event{{At: now.Add(-ago), Verdict: verdict}}
		return s
	}

	tests := []struct {
		name string
		st   Status
		want string
	}{
		{"starting", live(activity.Snapshot{}), "starting"},
		{"idle", live(cycled), "idle"},
		{"polling", live(activity.Snapshot{Cycle: activity.Cycle{Number: 3, Running: true}}), "polling"},
		{"reviewing", live(activity.Snapshot{Cycle: activity.Cycle{Number: 3}, Running: []activity.Run{{}}}), "reviewing"},
		{"off hours", func() Status { s := live(cycled); s.Schedule.Off = &OffHours{}; return s }(), "off"},
		{"attention", func() Status { s := live(cycled); s.Attention = []AttentionItem{{}}; return s }(), "attention"},
		{"limit", func() Status { s := live(cycled); s.Limit.Error = "x"; return s }(), "limit"},
		{"login", func() Status { s := live(cycled); s.Login.Error = "x"; return s }(), "login"},
		{"stalled", func() Status { s := live(cycled); s.Daemon = DaemonStatus{Known: true, Stale: true}; return s }(), "stalled"},
		{"just approved", live(posted("approve", 2*time.Second)), "approved"},
		{"just commented", live(posted("comment", 2*time.Second)), "commented"},
		{"just requested changes", live(posted("request-changes", 2*time.Second)), "changes"},
		{"posted a while ago", live(posted("approve", time.Minute)), "idle"},
		{"posting doesn't hide a login problem", func() Status { s := live(posted("approve", time.Second)); s.Login.Error = "x"; return s }(), "login"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := pageState(tt.st).Mood; got != tt.want {
				t.Errorf("mood = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMascotOnPage(t *testing.T) {
	src := testSources(t, daemon.HealthStatus{LastPoll: time.Now()}, nil)
	src.Activity = activity.New(10)
	body := get(t, NewHandler(src), "/", "127.0.0.1").Body.String()
	if !strings.Contains(body, `id="mascot" data-mood="starting"`) {
		t.Error("page is missing the mascot with its mood")
	}
}
