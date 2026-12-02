package web

import (
	"fmt"
	"sync"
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
	if s.StartTime == "" && s.EndTime == "" {
		o.Hours = "all day" // a days-only schedule
	}
	if next := s.NextWindowOpen(now); !next.IsZero() {
		o.NextOpen = &next
	}

	o.Window = daySegments(s, midnight)
	o.NowPct = float64(local.Sub(midnight)) / float64(24*time.Hour) * 100

	// A day is on if reviews run at any point of it, so the morning end of
	// an overnight window (Fri 22:00–06:00 runs into Saturday) counts.
	for i := 0; i < 7; i++ {
		d := midnight.AddDate(0, 0, i)
		on := len(o.Window) > 0
		if i > 0 {
			on = len(daySegments(s, d)) > 0
		}
		o.Week = append(o.Week, WeekDay{Label: d.Format("Mon"), On: on, Today: i == 0})
	}
	return o
}

// segCache keeps daySegments results: a day's segments only change with the
// schedule, and each IsActive call loads the time zone, so building the panel
// for every 3s refresh would otherwise cost ~10ms. Old days are dropped
// when the cache grows past a few weeks' worth.
var segCache = struct {
	sync.Mutex
	m map[string][]BarSegment
}{m: map[string][]BarSegment{}}

// daySegments is where the schedule is active on the day starting at
// midnight, in daySlots steps.
func daySegments(s schedule.Config, midnight time.Time) []BarSegment {
	key := fmt.Sprintf("%v|%s|%s|%s|%s", s.Days, s.StartTime, s.EndTime, s.Timezone, midnight.Format(time.RFC3339))
	segCache.Lock()
	defer segCache.Unlock()
	if segs, ok := segCache.m[key]; ok {
		return segs
	}
	if len(segCache.m) > 64 {
		clear(segCache.m)
	}
	segs := computeDaySegments(s, midnight)
	segCache.m[key] = segs
	return segs
}

func computeDaySegments(s schedule.Config, midnight time.Time) []BarSegment {
	var segs []BarSegment
	slot := 24 * time.Hour / daySlots
	start := -1
	for i := 0; i <= daySlots; i++ {
		on := i < daySlots && s.IsActive(midnight.Add(time.Duration(i)*slot+slot/2))
		switch {
		case on && start < 0:
			start = i
		case !on && start >= 0:
			segs = append(segs, BarSegment{Left: pct(start), Width: pct(i - start)})
			start = -1
		}
	}
	return segs
}

func pct(slots int) float64 { return float64(slots) * 100 / daySlots }
