package web

import (
	"strings"
	"testing"
	"time"

	"github.com/moffa90/pr-sentinel/internal/activity"
	"github.com/moffa90/pr-sentinel/internal/daemon"
)

func TestDayLabel(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.Local)
	tests := []struct {
		at   time.Time
		want string
	}{
		{now.Add(-time.Hour), "Today"},
		{time.Date(2026, 12, 9, 0, 0, 0, 0, time.Local), "Today"},
		{time.Date(2026, 12, 8, 23, 59, 0, 0, time.Local), "Yesterday"},
		{time.Date(2026, 12, 8, 0, 0, 0, 0, time.Local), "Yesterday"},
		{time.Date(2026, 12, 7, 23, 59, 0, 0, time.Local), "Mon, Dec 7"},
		{time.Date(2025, 12, 30, 9, 0, 0, 0, time.Local), "Tue, Dec 30, 2025"},
	}
	for _, tt := range tests {
		if got := dayLabel(tt.at, now); got != tt.want {
			t.Errorf("dayLabel(%v) = %q, want %q", tt.at, got, tt.want)
		}
	}
}

func TestFeedHasOneDividerPerDay(t *testing.T) {
	src := testSources(t, daemon.HealthStatus{}, nil)
	src.Activity = activity.New(10)
	src.Activity.Add(activity.LevelInfo, "", 0, "first")
	src.Activity.Add(activity.LevelInfo, "", 0, "second")
	body := get(t, NewHandler(src), "/", "127.0.0.1:8787").Body.String()
	if n := strings.Count(body, `class="day"`); n != 1 {
		t.Errorf("%d day dividers for one day of events, want 1", n)
	}
	if !strings.Contains(body, ">Today</li>") {
		t.Error("today's events have no Today divider")
	}
}

func TestFeedIconFollowsEventKind(t *testing.T) {
	src := testSources(t, daemon.HealthStatus{}, nil)
	src.Activity = activity.New(10)
	src.Activity.Note(activity.KindPoll, "", 0, "Poll requested")
	src.Activity.Note(activity.KindScheduleClosed, "", 0, "Schedule window closed")
	src.Activity.Add(activity.LevelInfo, "", 0, "something else")
	src.Activity.AddReview("o/r", 1, "approve", "Posted review")
	body := get(t, NewHandler(src), "/", "127.0.0.1:8787").Body.String()
	for _, label := range []string{`aria-label="poll"`, `aria-label="schedule closed"`, `aria-label="info"`, `aria-label="approved"`} {
		if !strings.Contains(body, label) {
			t.Errorf("feed has no %s icon", label)
		}
	}
}

func TestPageCarriesItsBuildForReload(t *testing.T) {
	body := get(t, NewHandler(testSources(t, daemon.HealthStatus{}, nil)), "/", "127.0.0.1:8787").Body.String()
	if !strings.Contains(body, `<meta name="pr-sentinel-build" content="`+buildID+`">`) || !strings.Contains(body, `data-build="`+buildID+`"`) {
		t.Error("page and content don't both carry the build id live.js compares")
	}
}
