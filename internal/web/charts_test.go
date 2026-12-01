package web

import (
	"strings"
	"testing"
	"time"

	"github.com/moffa90/pr-sentinel/internal/state"
)

func TestNiceScale(t *testing.T) {
	tests := []struct{ max, top, step float64 }{
		{0, 4, 1}, {3, 3, 1}, {7, 8, 2}, {13, 15, 5}, {42, 60, 20}, {0.4, 1, 1},
	}
	for _, tt := range tests {
		if top, step := niceScale(tt.max); top != tt.top || step != tt.step {
			t.Errorf("niceScale(%v) = %v, %v; want %v, %v", tt.max, top, step, tt.top, tt.step)
		}
	}
}

func TestBuildCharts(t *testing.T) {
	today := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	stats := []state.DayStats{
		{Date: "2026-11-30", Approved: 2, Commented: 3, CostUSD: 4},
		{Date: "2026-12-01", ChangesRequest: 1, CostUSD: 1},
		{Date: "2026-10-01", Approved: 9}, // outside the window
	}
	reviews, _, table := buildCharts(stats, today)

	if len(reviews.Columns) != chartDays || len(table) != chartDays {
		t.Fatalf("columns=%d table=%d, want %d", len(reviews.Columns), len(table), chartDays)
	}
	if table[0].Date != "2026-12-01" || table[1].Total() != 5 {
		t.Errorf("table should be newest first: %+v", table[:2])
	}
	if len(reviews.Legend) != 3 {
		t.Errorf("legend = %+v, want the three verdicts", reviews.Legend)
	}
	nov30 := reviews.Columns[chartDays-2]
	if len(nov30.Segments) != 2 || nov30.Value != "5" || !strings.Contains(nov30.Title, "2 approved, 3 comment") {
		t.Errorf("Nov 30 column = %+v", nov30)
	}
	if nov30.Segments[0].Path != "" || nov30.Segments[1].Path == "" {
		t.Error("only the top segment should have the rounded path")
	}
	if last := reviews.Columns[chartDays-1]; last.Date != "Today" || last.Value != "" {
		t.Errorf("last column = %+v, want Today with no direct label", last)
	}
	for _, c := range reviews.Columns {
		if c.W > barMaxW {
			t.Errorf("bar width %v exceeds %v", c.W, barMaxW)
		}
	}
}

func TestShortDuration(t *testing.T) {
	for sec, want := range map[int]string{45: "45s", 600: "10m", 900: "15m", 3600: "1h", 5400: "1h30m"} {
		if got := shortDuration(sec); got != want {
			t.Errorf("shortDuration(%d) = %q, want %q", sec, got, want)
		}
	}
}
