package web

import (
	"strings"
	"time"

	"github.com/moffa90/pr-sentinel/internal/schedule"
)

// OffHours is the panel shown instead of live work while the daemon is
// outside its schedule window.
type OffHours struct {
	NextOpen *time.Time   `json:"next_open,omitzero"`
	Zone     string       `json:"zone"`
	Hours    string       `json:"hours"` // "08:00–18:00"
	Week     []WeekDay    `json:"week"`  // the next 7 days, today first
	Window   []BarSegment `json:"window"`
	NowPct   float64      `json:"now_pct"` // where now falls on today's 24h bar
}

// WeekDay is one chip of the week strip.
type WeekDay struct {
	Label string `json:"label"`
	On    bool   `json:"on"`
	Today bool   `json:"today"`
}

// BarSegment is a part of the 24h bar, in percent of the day.
type BarSegment struct {
	Left  float64 `json:"left"`
	Width float64 `json:"width"`
}

// daySlots is the 24h bar's resolution (15 minutes).
const daySlots = 96

// buildOffHours describes the schedule around now. The window is found by
// asking the schedule itself (IsActive) slot by slot, so overnight windows
// and the schedule's own rules need no second implementation here.
func buildOffHours(s schedule.Config, now time.Time) *OffHours {
	loc := time.Local // the schedule's own default for an empty timezone
	if s.Timezone != "" {
		if l, err := time.LoadLocation(s.Timezone); err == nil {
			loc = l
		}
	}
	local := now.In(loc)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)

	o := &OffHours{Zone: local.Format("MST"), Hours: s.StartTime + "–" + s.EndTime}
	if next := s.NextWindowOpen(now); !next.IsZero() {
		o.NextOpen = &next
	}

	slot := 24 * time.Hour / daySlots
	start := -1
	for i := 0; i <= daySlots; i++ {
		on := i < daySlots && s.IsActive(midnight.Add(time.Duration(i)*slot+slot/2))
		switch {
		case on && start < 0:
			start = i
		case !on && start >= 0:
			o.Window = append(o.Window, BarSegment{Left: pct(start), Width: pct(i - start)})
			start = -1
		}
	}
	o.NowPct = float64(local.Sub(midnight)) / float64(24*time.Hour) * 100

	days := map[string]bool{}
	for _, d := range s.Days {
		days[strings.ToLower(d)] = true
	}
	for i := 0; i < 7; i++ {
		d := midnight.AddDate(0, 0, i)
		o.Week = append(o.Week, WeekDay{
			Label: d.Format("Mon"),
			On:    days[strings.ToLower(d.Format("Mon"))],
			Today: i == 0,
		})
	}
	return o
}

func pct(slots int) float64 { return float64(slots) * 100 / daySlots }
