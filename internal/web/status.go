// Package web serves pr-sentinel's read-only status page: daemon health, the
// claude CLI login, today's budget, PRs the daemon is failing on, and recent
// reviews. It only reads health.json, the config and the state store.
package web

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/moffa90/pr-sentinel/internal/activity"
	"github.com/moffa90/pr-sentinel/internal/config"
	"github.com/moffa90/pr-sentinel/internal/daemon"
	"github.com/moffa90/pr-sentinel/internal/reviewer"
	"github.com/moffa90/pr-sentinel/internal/state"
)

// Page sizes for the status tables.
const (
	recentReviewsLimit = 30
	attentionLimit     = 50
)

// Sources is where the status page reads from. Config and Health are
// functions so the page follows hot-reloaded config and each health write.
type Sources struct {
	Store  *state.Store
	Config func() config.Config
	Health func() (daemon.HealthStatus, error)
	// Activity is the daemon's in-memory activity; nil when the page runs
	// outside the daemon process, which hides the live section.
	Activity *activity.Tracker
	// RequestPoll asks the daemon for a poll cycle now; nil hides the
	// "Poll now" button (the page isn't running inside the daemon).
	RequestPoll func() bool
	// ConfigPath is the config file the repository editor writes; "" turns
	// editing off.
	ConfigPath string
	// ReadOnly serves another machine on the LAN: no actions, no editor.
	ReadOnly bool
	Now      func() time.Time // defaults to time.Now
}

// Status is everything the page shows; /api/status returns it as JSON.
type Status struct {
	GeneratedAt time.Time         `json:"generated_at"`
	HasLive     bool              `json:"has_live"`
	Live        activity.Snapshot `json:"live"`
	Daemon      DaemonStatus      `json:"daemon"`
	Login       LoginStatus       `json:"login"`
	// Limit is a usage-limit pause, shaped like Login.
	Limit     LoginStatus     `json:"limit"`
	Schedule  ScheduleStatus  `json:"schedule"`
	Today     TodayStatus     `json:"today"`
	Attention []AttentionItem `json:"attention"`
	Reviews   []ReviewItem    `json:"reviews"`
	Repos     []RepoItem      `json:"repos"`
	CanPoll   bool            `json:"-"`
	CanEdit   bool            `json:"-"`
	ReadOnly  bool            `json:"-"`
	// RepoColumns drives which repo settings get their own column.
	RepoColumns RepoColumns `json:"-"`
	State       PageState   `json:"state"`
	// ReviewTimeoutSeconds lets the page show how far a running review is
	// toward its timeout.
	ReviewTimeoutSeconds int `json:"review_timeout_seconds"`
	// History covers the last chartDays UTC days.
	History History `json:"history"`
	// Problems lists parts of the page that couldn't be loaded; the rest of
	// the page is still shown.
	Problems []string `json:"problems,omitempty"`
}

// DaemonStatus comes from health.json.
type DaemonStatus struct {
	Known      bool      `json:"known"` // a health file was read
	PID        int       `json:"pid,omitempty"`
	LastPoll   time.Time `json:"last_poll,omitzero"`
	Cycles     int       `json:"cycles"`
	LastErrors int       `json:"last_errors"`
	// Failures says what the last cycle's errors were.
	Failures []daemon.CycleFailure `json:"failures,omitempty"`
	// Stale is set when the last poll is older than two poll intervals plus a
	// review timeout: the daemon is likely stuck or stopped.
	Stale bool `json:"stale"`
}

// LoginStatus reports a claude CLI login outage seen by the daemon.
type LoginStatus struct {
	Error string     `json:"error,omitempty"`
	Since *time.Time `json:"since,omitzero"`
	Hint  string     `json:"hint,omitempty"`
	// ResetsAt is when a usage limit resets, when the CLI said so.
	ResetsAt *time.Time `json:"resets_at,omitzero"`
}

// ScheduleStatus reports the polling window.
type ScheduleStatus struct {
	Configured bool   `json:"configured"`
	Active     bool   `json:"active"`
	Window     string `json:"window,omitempty"`
	NextChange string `json:"next_change,omitempty"`
	// Off is set outside the window: what the page shows instead of live work.
	Off *OffHours `json:"off,omitempty"`
}

// TodayStatus is the daily budget. Days are UTC, as the daemon counts them.
type TodayStatus struct {
	Date    string  `json:"date"`
	Runs    int     `json:"runs"`
	Limit   int     `json:"limit"`
	CostUSD float64 `json:"cost_usd"`
}

// Percent is the share of the daily budget used, capped at 100.
func (t TodayStatus) Percent() int {
	if t.Limit <= 0 {
		return 0
	}
	p := t.Runs * 100 / t.Limit
	if p > 100 {
		p = 100
	}
	return p
}

// Level grades budget use for display: "bad" when spent, "warn" from 80%.
func (t TodayStatus) Level() string {
	switch {
	case t.Limit > 0 && t.Runs >= t.Limit:
		return "bad"
	case t.Percent() >= 80:
		return "warn"
	default:
		return "ok"
	}
}

// ResetsAt is when the daily budget resets: the next UTC midnight.
func (t TodayStatus) ResetsAt() time.Time {
	d, err := time.Parse("2006-01-02", t.Date)
	if err != nil {
		return time.Time{}
	}
	return d.AddDate(0, 0, 1)
}

// AttentionItem is a PR head whose last review run failed.
type AttentionItem struct {
	Repo        string    `json:"repo"`
	PRNumber    int64     `json:"pr_number"`
	URL         string    `json:"url"`
	Title       string    `json:"title,omitempty"`
	HeadOID     string    `json:"head_oid"`
	Attempts    int       `json:"attempts"`
	Parked      bool      `json:"parked"`
	Next        string    `json:"next"`
	LastError   string    `json:"last_error"`
	LastAttempt time.Time `json:"last_attempt"`
}

// ReviewItem is one stored review.
type ReviewItem struct {
	Repo       string    `json:"repo"`
	PRNumber   int64     `json:"pr_number"`
	URL        string    `json:"url"`
	Title      string    `json:"title"`
	Author     string    `json:"author"`
	Verdict    string    `json:"verdict,omitempty"`
	Findings   string    `json:"findings"`
	Mode       string    `json:"mode"`
	Posted     bool      `json:"posted"`
	CostUSD    float64   `json:"cost_usd"`
	Models     string    `json:"models,omitempty"`
	ReviewedAt time.Time `json:"reviewed_at"`
}

// RepoItem is one configured repository.
type RepoItem struct {
	Name      string `json:"name"`
	Mode      string `json:"mode"`
	AutoMerge string `json:"auto_merge"`
	Issues    string `json:"issues"`
	Reviews   int    `json:"reviews"` // stored reviews in the History window
	BarPct    int    `json:"-"`       // Reviews relative to the busiest repo
	// LastReviewed is the latest stored review in any window; zero if none.
	LastReviewed time.Time `json:"last_reviewed,omitzero"`
}

// RepoColumns says which per-repo settings differ between repos. A setting
// that is the same everywhere is shown once (Common) instead of per row.
type RepoColumns struct {
	Mode, AutoMerge, Issues bool
	Common                  []string
}

// PageState is the one-line state of the whole dashboard, for the browser
// tab title, the favicon and screen-reader announcements.
type PageState struct {
	Kind  string `json:"kind"`  // "bad", "warn", "busy", "off" or "idle"
	Title string `json:"title"` // the tab title
	Say   string `json:"say"`   // announced when it changes; no timers in it
	// Mood picks the mascot's animation: login, stalled, limit, approved,
	// commented, changes (a review was just posted), reviewing, attention,
	// polling, off, starting or idle. Disconnected is the page's own state
	// (body.offline), since the server can't report it.
	Mood string `json:"mood"`
}

// celebrateFor is how long the mascot celebrates a posted review.
const celebrateFor = 8 * time.Second

// justPosted returns the mood for a review posted in the last few seconds,
// or "" if there wasn't one.
func justPosted(st Status) string {
	if !st.HasLive {
		return ""
	}
	for _, e := range st.Live.Events { // newest first
		if st.GeneratedAt.Sub(e.At) > celebrateFor {
			return ""
		}
		switch e.Verdict {
		case "approve":
			return "approved"
		case "comment":
			return "commented"
		case "request-changes":
			return "changes"
		}
	}
	return ""
}

// History is the recent-days summary and its charts.
type History struct {
	Days        int              `json:"days"`
	Reviews     int              `json:"reviews"`
	Approved    int              `json:"approved"`
	Commented   int              `json:"commented"`
	ChangesReq  int              `json:"changes_requested"`
	CostUSD     float64          `json:"cost_usd"`
	PerDay      []state.DayStats `json:"per_day"` // newest first
	ReviewChart Chart            `json:"-"`
	SpendChart  Chart            `json:"-"`
}

// ApprovalPct is the share of reviews in the window that approved.
func (h History) ApprovalPct() int {
	if h.Reviews == 0 {
		return 0
	}
	return int(math.Round(float64(h.Approved) * 100 / float64(h.Reviews)))
}

// Collect builds the status from its sources. A source that fails is noted
// in Problems instead of failing the whole page.
func Collect(src Sources) Status {
	now := time.Now()
	if src.Now != nil {
		now = src.Now()
	}
	cfg := src.Config()
	st := Status{
		GeneratedAt:          now,
		HasLive:              src.Activity != nil,
		CanPoll:              src.RequestPoll != nil,
		CanEdit:              src.ConfigPath != "",
		ReadOnly:             src.ReadOnly,
		Live:                 src.Activity.Snapshot(),
		ReviewTimeoutSeconds: int(cfg.ReviewTimeout.Seconds()),
		History:              History{Days: chartDays},
	}
	windowStart := now.UTC().AddDate(0, 0, -(chartDays - 1))
	windowStart = time.Date(windowStart.Year(), windowStart.Month(), windowStart.Day(), 0, 0, 0, 0, time.UTC)
	if stats, err := src.Store.DailyReviewStats(windowStart); err != nil {
		st.Problems = append(st.Problems, fmt.Sprintf("review history unavailable: %v", err))
	} else {
		h := &st.History
		h.ReviewChart, h.SpendChart, h.PerDay = buildCharts(stats, now)
		for _, d := range h.PerDay {
			h.Reviews += d.Total()
			h.Approved += d.Approved
			h.Commented += d.Commented
			h.ChangesReq += d.ChangesRequest
			h.CostUSD += d.CostUSD
		}
	}
	repoCounts, err := src.Store.RepoReviewCounts(windowStart)
	if err != nil {
		st.Problems = append(st.Problems, fmt.Sprintf("per-repo counts unavailable: %v", err))
	}

	if h, err := src.Health(); err != nil {
		st.Problems = append(st.Problems, fmt.Sprintf("daemon health unavailable: %v", err))
	} else {
		st.Daemon = DaemonStatus{
			Known:      true,
			PID:        h.PID,
			LastPoll:   h.LastPoll,
			Cycles:     h.CycleCount,
			LastErrors: h.LastErrors,
			Failures:   h.LastFailures,
			Stale:      !h.LastPoll.IsZero() && now.Sub(h.LastPoll) > 2*cfg.PollInterval+cfg.ReviewTimeout,
		}
		if h.ClaudeAuthError != "" {
			st.Login = LoginStatus{Error: h.ClaudeAuthError, Since: h.ClaudeAuthErrorSince, Hint: reviewer.LoginHint}
		}
		if h.UsageLimited(now) {
			st.Limit = LoginStatus{Error: h.ClaudeLimitError, Since: h.ClaudeLimitErrorSince, Hint: reviewer.UsageLimitHint, ResetsAt: h.ClaudeLimitResetsAt}
		}
	}

	if !cfg.Schedule.IsEmpty() {
		st.Schedule = ScheduleStatus{
			Configured: true,
			Active:     cfg.Schedule.IsActive(now),
			Window:     fmt.Sprintf("%s, %s–%s (%s)", scheduleDays(cfg.Schedule.Days), cfg.Schedule.StartTime, cfg.Schedule.EndTime, cfg.Schedule.Timezone),
		}
		if !st.Schedule.Active {
			if next := cfg.Schedule.NextWindowOpen(now); !next.IsZero() {
				st.Schedule.NextChange = next.Format("Mon 15:04 MST")
			}
			st.Schedule.Off = buildOffHours(cfg.Schedule, now)
		}
	}

	day := now.UTC().Format("2006-01-02")
	st.Today = TodayStatus{Date: day, Limit: cfg.MaxReviewsPerDay}
	if n, err := src.Store.GetDailyCount(day); err != nil {
		st.Problems = append(st.Problems, fmt.Sprintf("daily count unavailable: %v", err))
	} else {
		st.Today.Runs = n
	}
	if c, err := src.Store.DailyCost(day); err != nil {
		st.Problems = append(st.Problems, fmt.Sprintf("daily cost unavailable: %v", err))
	} else {
		st.Today.CostUSD = c
	}

	if failing, err := src.Store.FailingAttempts(attentionLimit); err != nil {
		st.Problems = append(st.Problems, fmt.Sprintf("failing reviews unavailable: %v", err))
	} else {
		for _, a := range failing {
			st.Attention = append(st.Attention, AttentionItem{
				Repo:        a.Repo,
				PRNumber:    a.PRNumber,
				URL:         prURL(a.Repo, a.PRNumber),
				Title:       a.PRTitle,
				HeadOID:     a.HeadOID,
				Attempts:    a.Attempts,
				Parked:      a.Attempts >= daemon.MaxAttemptsPerHead,
				Next:        daemon.DescribeAttempt(a.Attempt, now),
				LastError:   a.LastError,
				LastAttempt: a.LastAttemptAt,
			})
		}
	}

	if recent, err := src.Store.RecentReviews(recentReviewsLimit); err != nil {
		st.Problems = append(st.Problems, fmt.Sprintf("recent reviews unavailable: %v", err))
	} else {
		for _, r := range recent {
			st.Reviews = append(st.Reviews, ReviewItem{
				Repo:       r.Repo,
				PRNumber:   r.PRNumber,
				URL:        prURL(r.Repo, r.PRNumber),
				Title:      r.PRTitle,
				Author:     r.PRAuthor,
				Verdict:    verdictOf(r.ReviewOutput),
				Findings:   r.FindingsSummary,
				Mode:       r.Mode,
				Posted:     r.Posted,
				CostUSD:    r.CostUSD,
				Models:     r.Models,
				ReviewedAt: r.ReviewedAt,
			})
		}
	}

	for _, r := range cfg.Repos {
		item := RepoItem{Name: r.Name, Mode: r.Mode, AutoMerge: "off", Issues: "off"}
		if item.Mode == "" {
			item.Mode = config.ModeDryRun
		}
		if r.AutoMerge.Enabled {
			item.AutoMerge = r.AutoMerge.Strategy
			if r.AutoMerge.RequireLabel != "" {
				item.AutoMerge += " (label " + r.AutoMerge.RequireLabel + ")"
			}
		}
		if r.Issues.Enabled {
			sev := r.Issues.MinSeverity
			if sev == "" {
				sev = config.DefaultIssueMinSeverity
			}
			item.Issues = sev + "+"
		}
		item.Reviews = repoCounts[r.Name]
		st.Repos = append(st.Repos, item)
	}
	if last, err := src.Store.RepoLastReviewed(); err != nil {
		st.Problems = append(st.Problems, fmt.Sprintf("last review times unavailable: %v", err))
	} else {
		for i := range st.Repos {
			st.Repos[i].LastReviewed = last[st.Repos[i].Name]
		}
	}
	maxRepo := 0
	for _, r := range st.Repos {
		maxRepo = max(maxRepo, r.Reviews)
	}
	for i := range st.Repos {
		if maxRepo > 0 {
			st.Repos[i].BarPct = st.Repos[i].Reviews * 100 / maxRepo
		}
	}
	// Busiest first; most recently reviewed breaks ties, then name.
	sort.SliceStable(st.Repos, func(i, j int) bool {
		a, b := st.Repos[i], st.Repos[j]
		if a.Reviews != b.Reviews {
			return a.Reviews > b.Reviews
		}
		if !a.LastReviewed.Equal(b.LastReviewed) {
			return a.LastReviewed.After(b.LastReviewed)
		}
		return a.Name < b.Name
	})
	st.RepoColumns = repoColumns(st.Repos)
	st.State = pageState(st)

	return st
}

// repoColumns finds the settings that differ between repos.
func repoColumns(repos []RepoItem) RepoColumns {
	var c RepoColumns
	if len(repos) == 0 {
		return c
	}
	first := repos[0]
	for _, r := range repos[1:] {
		c.Mode = c.Mode || r.Mode != first.Mode
		c.AutoMerge = c.AutoMerge || r.AutoMerge != first.AutoMerge
		c.Issues = c.Issues || r.Issues != first.Issues
	}
	if !c.Mode {
		c.Common = append(c.Common, "All "+strings.ToLower(modeLabel(first.Mode)))
	}
	if !c.AutoMerge {
		if first.AutoMerge == "off" {
			c.Common = append(c.Common, "Auto-merge off")
		} else {
			c.Common = append(c.Common, "Auto-merge: "+first.AutoMerge)
		}
	}
	if !c.Issues {
		if first.Issues == "off" {
			c.Common = append(c.Common, "Issues off")
		} else {
			c.Common = append(c.Common, "Issues for "+strings.TrimSuffix(first.Issues, "+")+" findings and above")
		}
	}
	return c
}

// pageState sums the page up in one line, worst news first.
func pageState(st Status) PageState {
	const suffix = " · pr-sentinel"
	switch {
	case st.Login.Error != "":
		return PageState{Kind: "bad", Title: "✕ Claude login needed" + suffix, Say: "Claude CLI is not logged in; reviews are paused.", Mood: "login"}
	case st.Daemon.Known && st.Daemon.Stale:
		return PageState{Kind: "bad", Title: "✕ Daemon stalled" + suffix, Say: "The daemon has stopped polling.", Mood: "stalled"}
	case st.Limit.Error != "":
		return PageState{Kind: "warn", Title: "❚❚ Usage limit reached" + suffix, Say: "Claude usage limit reached; reviews are paused until it resets.", Mood: "limit"}
	}
	ps := activeState(st, suffix)
	if mood := justPosted(st); mood != "" {
		ps.Mood = mood
	}
	return ps
}

// activeState is the page state when nothing blocks reviews.
func activeState(st Status, suffix string) PageState {
	parked := 0
	for _, a := range st.Attention {
		if a.Parked {
			parked++
		}
	}
	if st.HasLive && len(st.Live.Running) > 0 {
		n := len(st.Live.Running)
		t := fmt.Sprintf("● Reviewing %d", n)
		if parked > 0 {
			t += fmt.Sprintf(" · ⚠ %d parked", parked)
		}
		return PageState{Kind: "busy", Title: t + suffix, Say: fmt.Sprintf("Reviewing %d pull request%s.", n, plural(n)), Mood: "reviewing"}
	}
	if len(st.Attention) > 0 {
		n := len(st.Attention)
		return PageState{Kind: "warn", Title: fmt.Sprintf("⚠ %d need attention", n) + suffix, Say: fmt.Sprintf("%d pull request%s need attention.", n, plural(n)), Mood: "attention"}
	}
	if st.HasLive && st.Live.Cycle.Running {
		return PageState{Kind: "busy", Title: "● Polling" + suffix, Say: "Polling GitHub.", Mood: "polling"}
	}
	if st.Schedule.Off != nil {
		say := "Outside the schedule window; reviews are paused."
		if st.Schedule.NextChange != "" {
			say = "Outside the schedule window; reviews resume " + st.Schedule.NextChange + "."
		}
		return PageState{Kind: "off", Title: "☾ Off hours" + suffix, Say: say, Mood: "off"}
	}
	if st.HasLive && st.Live.Cycle.Number == 0 {
		return PageState{Kind: "idle", Title: "Starting · pr-sentinel", Say: "Starting up.", Mood: "starting"}
	}
	return PageState{Kind: "idle", Title: "Idle" + suffix, Say: "Idle.", Mood: "idle"}
}

// scheduleDays renders schedule days as "Mon–Fri" for a weekday run, or a
// capitalised list ("Mon, Wed, Fri") otherwise.
func scheduleDays(days []string) string {
	if strings.Join(days, ",") == "mon,tue,wed,thu,fri" {
		return "Mon–Fri"
	}
	out := make([]string, len(days))
	for i, d := range days {
		out[i] = capFirst(d)
	}
	return strings.Join(out, ", ")
}

// modeLabel is a repo mode as shown on the page.
func modeLabel(mode string) string {
	if mode == config.ModeLive {
		return "Live"
	}
	return "Dry run"
}

// capFirst upper-cases the first letter of s.
func capFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// prURL is the GitHub web URL of a pull request.
func prURL(repo string, number int64) string {
	return fmt.Sprintf("https://github.com/%s/pull/%d", repo, number)
}

// verdictOf reads the verdict from a stored review (the structured review as
// JSON); "" when the review wasn't structured.
func verdictOf(output string) string {
	var r reviewer.StructuredReview
	if err := json.Unmarshal([]byte(output), &r); err != nil {
		return ""
	}
	return string(r.Verdict)
}
