package reviewer

import (
	"testing"
	"time"
)

func TestUsageLimitResetAt(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no tz database:", err)
	}
	// Tuesday 2026-12-01 17:18 in New York.
	seen := time.Date(2026, 12, 1, 17, 18, 0, 0, ny)

	tests := []struct {
		name string
		msg  string
		want time.Time
		ok   bool
	}{
		{"later today with zone", "You've hit your 5-hour limit · resets 7:30pm (America/New_York)", time.Date(2026, 12, 1, 19, 30, 0, 0, ny), true},
		{"zone differs from seen", "resets 1am (UTC)", time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC), true},
		{"already passed today means tomorrow", "resets 9am", time.Date(2026, 12, 2, 9, 0, 0, 0, ny), true},
		{"no minutes", "limit · resets 11pm (America/New_York)", time.Date(2026, 12, 1, 23, 0, 0, 0, ny), true},
		{"weekday", "You've hit your weekly limit · resets Mon 9am (America/New_York)", time.Date(2026, 12, 7, 9, 0, 0, 0, ny), true},
		{"month and day", "resets Dec 5, 3pm (America/New_York)", time.Date(2026, 12, 5, 15, 0, 0, 0, ny), true},
		{"month day at", "resets Dec 3 at 3:15pm", time.Date(2026, 12, 3, 15, 15, 0, 0, ny), true},
		{"no reset time", "Claude AI usage limit reached", time.Time{}, false},
		{"unknown zone", "resets 7:30pm (Mars/Olympus)", time.Time{}, false},
		{"bad hour", "resets 13pm", time.Time{}, false},
		{"too far ahead", "resets Mar 1, 9am", time.Time{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := UsageLimitResetAt(tt.msg, seen)
			if ok != tt.ok || !got.Equal(tt.want) {
				t.Errorf("got %v, %v; want %v, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}
