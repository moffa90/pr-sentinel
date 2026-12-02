package reviewer

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// resetPattern matches the reset time in the CLI's usage-limit refusals:
// "resets 7:30pm (America/New_York)", "resets 9am", "resets Mon 9am (Europe/Paris)",
// "resets Dec 5, 3pm" or "resets Dec 5 at 3:15pm (UTC)".
var resetPattern = regexp.MustCompile(`(?i)resets\s+` +
	`(?:(mon|tue|wed|thu|fri|sat|sun)[a-z]*\.?\s+)?` +
	`(?:(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.?\s+(\d{1,2})(?:st|nd|rd|th)?,?\s+(?:at\s+)?)?` +
	`(\d{1,2})(?::(\d{2}))?\s*(am|pm)` +
	`(?:\s*\(([^)]+)\))?`)

// maxResetAhead bounds a parsed reset time; usage limits reset within a week,
// so anything further out is a misreading.
const maxResetAhead = 8 * 24 * time.Hour

// UsageLimitResetAt reads when a usage-limit refusal says the limit resets,
// as the first such moment after seen (when the refusal was received). A time
// without a zone is read in seen's location. It returns false when the message
// has no reset time it can read, so callers keep waiting for a run instead.
func UsageLimitResetAt(msg string, seen time.Time) (time.Time, bool) {
	m := resetPattern.FindStringSubmatch(msg)
	if m == nil {
		return time.Time{}, false
	}
	weekday, month, day, hour, minute, ampm, zone := m[1], m[2], m[3], m[4], m[5], m[6], m[7]

	loc := seen.Location()
	if zone = strings.TrimSpace(zone); zone != "" {
		l, err := time.LoadLocation(zone)
		if err != nil {
			return time.Time{}, false
		}
		loc = l
	}
	h, _ := strconv.Atoi(hour)
	mi := 0
	if minute != "" {
		mi, _ = strconv.Atoi(minute)
	}
	if h < 1 || h > 12 || mi > 59 {
		return time.Time{}, false
	}
	h %= 12
	if strings.EqualFold(ampm, "pm") {
		h += 12
	}

	local := seen.In(loc)
	var at time.Time
	switch {
	case month != "":
		mon, ok := monthOf(month)
		d, _ := strconv.Atoi(day)
		if !ok || d < 1 || d > 31 {
			return time.Time{}, false
		}
		at = time.Date(local.Year(), mon, d, h, mi, 0, 0, loc)
		if at.Month() != mon { // e.g. Feb 30
			return time.Time{}, false
		}
		if !at.After(seen) {
			// Feb 29 next year normalises to Mar 1; the month check
			// rejects it (and maxResetAhead would anyway).
			if at = at.AddDate(1, 0, 0); at.Month() != mon {
				return time.Time{}, false
			}
		}
	default:
		at = time.Date(local.Year(), local.Month(), local.Day(), h, mi, 0, 0, loc)
		for !at.After(seen) {
			at = at.AddDate(0, 0, 1)
		}
		if weekday != "" {
			wd, ok := weekdayOf(weekday)
			if !ok {
				return time.Time{}, false
			}
			for at.Weekday() != wd {
				at = at.AddDate(0, 0, 1)
			}
		}
	}
	if at.Sub(seen) > maxResetAhead {
		return time.Time{}, false
	}
	return at, true
}

func monthOf(s string) (time.Month, bool) {
	for m := time.January; m <= time.December; m++ {
		if strings.EqualFold(m.String()[:3], s[:3]) {
			return m, true
		}
	}
	return 0, false
}

func weekdayOf(s string) (time.Weekday, bool) {
	for d := time.Sunday; d <= time.Saturday; d++ {
		if strings.EqualFold(d.String()[:3], s[:3]) {
			return d, true
		}
	}
	return 0, false
}
