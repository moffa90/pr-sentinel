package web

import (
	"fmt"
	"math"
	"time"

	"github.com/moffa90/pr-sentinel/internal/state"
)

// chartDays is how many UTC days the charts cover, ending today.
const chartDays = 14

// Chart geometry, in SVG user units (the SVG scales to its container).
const (
	chartW      = 1100.0
	chartH      = 220.0
	chartLeft   = 34.0 // room for y-axis ticks
	chartRight  = 8.0
	chartTop    = 18.0 // room for the direct label above the tallest column
	chartBottom = 22.0 // room for date labels
	barMaxW     = 22.0
	barRadius   = 4.0
	segmentGap  = 2.0
)

// Chart is a column chart ready for the template: every coordinate is
// computed here so the template only draws.
type Chart struct {
	W, H     float64
	Baseline float64 // y of the zero line
	Left     float64
	Right    float64 // x where the plot ends
	Ticks    []Tick
	Columns  []Column
	Legend   []LegendItem
	Empty    bool
}

// Tick is a y-axis gridline with its label.
type Tick struct {
	Y     float64
	Label string
}

// Column is one day.
type Column struct {
	X, W     float64 // the bar
	HitX     float64 // the hover target spans the whole band
	HitW     float64
	LabelX   float64
	Date     string // axis label
	Title    string // tooltip text
	Segments []Segment
	// Value is the direct label drawn above the column ("" for none); only
	// the tallest column gets one.
	Value  string
	ValueY float64
}

// Segment is one stacked part of a column, bottom to top. The topmost one has
// rounded corners and is drawn as a path.
type Segment struct {
	Class string
	Y, H  float64
	Path  string // set on the top segment instead of a plain rect
}

// LegendItem names one series.
type LegendItem struct {
	Class string
	Label string
}

// series is one stacked series of a column chart.
type series struct {
	class, label string
	value        func(state.DayStats) float64
}

// buildCharts returns the reviews-per-day (stacked by verdict) and
// spend-per-day charts for the chartDays days ending on today (UTC).
func buildCharts(stats []state.DayStats, today time.Time) (reviews, spend Chart, table []state.DayStats) {
	byDate := map[string]state.DayStats{}
	for _, d := range stats {
		byDate[d.Date] = d
	}
	end := today.UTC()
	days := make([]state.DayStats, chartDays)
	for i := range days {
		date := end.AddDate(0, 0, i-chartDays+1).Format("2006-01-02")
		d := byDate[date]
		d.Date = date
		days[i] = d
	}

	verdicts := []series{
		{"s-approve", "Approved", func(d state.DayStats) float64 { return float64(d.Approved) }},
		{"s-comment", "Comment", func(d state.DayStats) float64 { return float64(d.Commented) }},
		{"s-changes", "Changes requested", func(d state.DayStats) float64 { return float64(d.ChangesRequest) }},
	}
	hasOther := false
	for _, d := range days {
		if d.Other > 0 {
			hasOther = true
		}
	}
	if hasOther {
		verdicts = append(verdicts, series{"s-other", "No verdict", func(d state.DayStats) float64 { return float64(d.Other) }})
	}
	reviews = columnChart(days, verdicts, func(v float64) string { return fmt.Sprintf("%.0f", v) },
		func(d state.DayStats) string {
			t := fmt.Sprintf("%s: %d review%s — %d approved, %d comment, %d changes requested",
				longDate(d.Date), d.Total(), plural(d.Total()), d.Approved, d.Commented, d.ChangesRequest)
			if d.Other > 0 {
				t += fmt.Sprintf(", %d without a verdict", d.Other)
			}
			return t
		})

	spend = columnChart(days, []series{{"s-spend", "Spend", func(d state.DayStats) float64 { return d.CostUSD }}},
		func(v float64) string { return fmt.Sprintf("$%.0f", v) },
		func(d state.DayStats) string { return fmt.Sprintf("%s: $%.2f", longDate(d.Date), d.CostUSD) })
	spend.Legend = nil // a single series is named by the chart's title
	for i := range spend.Columns {
		if spend.Columns[i].Value != "" {
			spend.Columns[i].Value = fmt.Sprintf("$%.2f", days[i].CostUSD)
		}
	}

	table = make([]state.DayStats, len(days))
	for i := range days {
		table[i] = days[len(days)-1-i] // newest first
	}
	return reviews, spend, table
}

// columnChart lays out stacked columns for the given series.
func columnChart(days []state.DayStats, ss []series, tickLabel func(float64) string, title func(state.DayStats) string) Chart {
	c := Chart{W: chartW, H: chartH, Left: chartLeft, Right: chartW - chartRight, Baseline: chartH - chartBottom}
	for _, s := range ss {
		c.Legend = append(c.Legend, LegendItem{Class: s.class, Label: s.label})
	}

	maxTotal, maxAt := 0.0, -1
	for i, d := range days {
		total := 0.0
		for _, s := range ss {
			total += s.value(d)
		}
		if total > maxTotal {
			maxTotal, maxAt = total, i
		}
	}
	c.Empty = maxTotal == 0

	top, step := niceScale(maxTotal)
	plotH := c.Baseline - chartTop
	scale := plotH / top
	for v := 0.0; v <= top+step/2; v += step {
		c.Ticks = append(c.Ticks, Tick{Y: round1(c.Baseline - v*scale), Label: tickLabel(v)})
	}

	band := (c.Right - c.Left) / float64(len(days))
	barW := math.Min(barMaxW, band*0.6)
	for i, d := range days {
		x := c.Left + band*float64(i)
		col := Column{
			X: round1(x + (band-barW)/2), W: round1(barW),
			HitX: round1(x), HitW: round1(band),
			LabelX: round1(x + band/2),
			Title:  title(d),
		}
		if i%2 == len(days)%2 || i == len(days)-1 {
			col.Date = shortDate(d.Date)
		}
		if i == len(days)-1 {
			col.Date = "Today"
		}

		y := c.Baseline
		var segs []Segment
		total := 0.0
		for _, s := range ss {
			v := s.value(d)
			if v <= 0 {
				continue
			}
			total += v
			h := v * scale
			segs = append(segs, Segment{Class: s.class, Y: y - h, H: h})
			y -= h
		}
		// A 2px surface gap between stacked segments: each segment above the
		// first gives up its bottom 2px.
		for j := 1; j < len(segs); j++ {
			if segs[j].H > segmentGap {
				segs[j].H -= segmentGap
			}
		}
		if n := len(segs); n > 0 {
			t := &segs[n-1]
			t.Path = roundedTop(col.X, t.Y, col.W, t.H, barRadius)
		}
		for j := range segs {
			segs[j].Y, segs[j].H = round1(segs[j].Y), round1(segs[j].H)
		}
		col.Segments = segs
		if i == maxAt {
			col.Value = tickLabel(total)
			col.ValueY = round1(c.Baseline - total*scale - 6)
		}
		c.Columns = append(c.Columns, col)
	}
	return c
}

// niceScale returns an axis top and tick step (1, 2 or 5 × 10^n) giving at
// most four intervals above max.
func niceScale(max float64) (top, step float64) {
	if max <= 0 {
		return 4, 1
	}
	raw := max / 4
	mag := math.Pow(10, math.Floor(math.Log10(raw)))
	step = mag * 10
	for _, m := range []float64{1, 2, 5, 10} {
		if mag*m >= raw {
			step = mag * m
			break
		}
	}
	if step < 1 {
		step = 1 // whole units only: counts and whole dollars
	}
	return math.Ceil(max/step) * step, step
}

// roundedTop is a bar path with rounded top corners and a square base.
func roundedTop(x, y, w, h, r float64) string {
	r = math.Min(r, math.Min(w/2, h))
	return fmt.Sprintf("M%.1f,%.1fV%.1fQ%.1f,%.1f %.1f,%.1fH%.1fQ%.1f,%.1f %.1f,%.1fV%.1fZ",
		x, y+h, y+r, x, y, x+r, y, x+w-r, x+w, y, x+w, y+r, y+h)
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

func shortDate(date string) string {
	t, err := time.Parse("2006-01-02", date)
	if err != nil {
		return date
	}
	return t.Format("Jan 2")
}

func longDate(date string) string {
	t, err := time.Parse("2006-01-02", date)
	if err != nil {
		return date
	}
	return t.Format("Mon Jan 2")
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
