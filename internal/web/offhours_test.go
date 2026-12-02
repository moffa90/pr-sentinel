package web

import (
	"strings"
	"testing"
	"time"

	"github.com/moffa90/pr-sentinel/internal/config"
	"github.com/moffa90/pr-sentinel/internal/daemon"
	"github.com/moffa90/pr-sentinel/internal/schedule"
)

func TestBuildOffHours(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no tz database:", err)
	}
	s := schedule.Config{Days: []string{"mon", "tue", "wed", "thu", "fri"}, StartTime: "08:00", EndTime: "18:00", Timezone: "America/New_York"}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, ny) // Saturday noon

	o := buildOffHours(s, now)
	if o.NextOpen == nil || !o.NextOpen.Equal(time.Date(2026, 12, 7, 8, 0, 0, 0, ny)) {
		t.Errorf("next open = %v, want Mon 08:00", o.NextOpen)
	}
	if len(o.Window) != 0 {
		t.Errorf("window = %+v, want none on a Saturday", o.Window)
	}
	if o.NowPct != 50 {
		t.Errorf("now = %v%%, want 50", o.NowPct)
	}
	if len(o.Week) != 7 || o.Week[0].Label != "Sat" || o.Week[0].On || !o.Week[0].Today || !o.Week[2].On {
		t.Errorf("week = %+v", o.Week)
	}

	// Tuesday evening: today's bar shows 08:00–18:00.
	o = buildOffHours(s, time.Date(2026, 12, 1, 20, 0, 0, 0, ny))
	if len(o.Window) != 1 || o.Window[0].Left != 100.0*8/24 || o.Window[0].Width != 100.0*10/24 {
		t.Errorf("window = %+v, want 08:00–18:00", o.Window)
	}

	// An overnight window shows as two segments.
	s.StartTime, s.EndTime = "22:00", "02:00"
	o = buildOffHours(s, time.Date(2026, 12, 1, 12, 0, 0, 0, ny))
	if len(o.Window) != 2 || o.Window[0].Left != 0 || o.Window[1].Left != 100.0*22/24 {
		t.Errorf("window = %+v, want 00:00–02:00 and 22:00–24:00", o.Window)
	}
}

func TestBuildOffHours_OvernightAndDaysOnly(t *testing.T) {
	// Fri 22:00–06:00 runs into Saturday morning, so Saturday is on.
	s := schedule.Config{Days: []string{"fri"}, StartTime: "22:00", EndTime: "06:00", Timezone: "UTC"}
	o := buildOffHours(s, time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)) // Thursday
	on := map[string]bool{}
	for _, d := range o.Week {
		on[d.Label] = d.On
	}
	if !on["Fri"] || !on["Sat"] || on["Thu"] || on["Sun"] {
		t.Errorf("week = %+v, want Fri and Sat on", o.Week)
	}

	s = schedule.Config{Days: []string{"mon"}, Timezone: "UTC"}
	if o := buildOffHours(s, time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)); o.Hours != "all day" {
		t.Errorf("hours = %q, want all day", o.Hours)
	}
}

func BenchmarkBuildOffHours(b *testing.B) {
	s := schedule.Config{Days: []string{"mon", "tue", "wed", "thu", "fri"}, StartTime: "08:00", EndTime: "19:00", Timezone: "America/New_York"}
	now := time.Now()
	for i := 0; i < b.N; i++ {
		buildOffHours(s, now)
	}
}

func TestOffHoursPanel(t *testing.T) {
	src := testSources(t, daemon.HealthStatus{LastPoll: time.Now()}, nil)
	cfg := src.Config()
	cfg.Schedule = schedule.Config{Days: []string{"sun"}, StartTime: "00:00", EndTime: "00:01", Timezone: "UTC"}
	src.Config = func() config.Config { return cfg }
	src.Now = func() time.Time { return time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC) } // a Wednesday

	st := Collect(src)
	if st.Schedule.Off == nil || st.State.Kind != "off" || !strings.Contains(st.State.Title, "Off hours") {
		t.Fatalf("off = %+v, state = %+v", st.Schedule.Off, st.State)
	}
	body := get(t, NewHandler(src), "/", "127.0.0.1").Body.String()
	for _, want := range []string{`id="off-hours"`, "Off hours · reviews paused", `aria-current="date"`} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}

	cfg.Schedule = schedule.Config{}
	if st := Collect(src); st.Schedule.Off != nil {
		t.Error("no schedule means no off-hours panel")
	}
}
