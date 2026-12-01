// Package web serves pr-sentinel's read-only status page: daemon health, the
// claude CLI login, today's budget, PRs the daemon is failing on, and recent
// reviews. It only reads health.json, the config and the state store.
package web

import (
	"encoding/json"
	"fmt"
	"math"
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
	Now         func() time.Time // defaults to time.Now
}

// Status is everything the page shows; /api/status returns it as JSON.
type Status struct {
	GeneratedAt time.Time         `json:"generated_at"`
	HasLive     bool              `json:"has_live"`
	Live        activity.Snapshot `json:"live"`
	Daemon      DaemonStatus      `json:"daemon"`
	Login       LoginStatus       `json:"login"`
	Schedule    ScheduleStatus    `json:"schedule"`
	Today       TodayStatus       `json:"today"`
	Attention   []AttentionItem   `json:"attention"`
	Reviews     []ReviewItem      `json:"reviews"`
	Repos       []RepoItem        `json:"repos"`
	CanPoll     bool              `json:"-"`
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
	// Stale is set when the last poll is older than two poll intervals plus a
	// review timeout: the daemon is likely stuck or stopped.
	Stale bool `json:"stale"`
}

// LoginStatus reports a claude CLI login outage seen by the daemon.
type LoginStatus struct {
	Error string     `json:"error,omitempty"`
	Since *time.Time `json:"since,omitzero"`
	Hint  string     `json:"hint,omitempty"`
}

// ScheduleStatus reports the polling window.
type ScheduleStatus struct {
	Configured bool   `json:"configured"`
	Active     bool   `json:"active"`
	Window     string `json:"window,omitempty"`
	NextChange string `json:"next_change,omitempty"`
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
}

// History is the recent-days summary and its charts.
type History struct {
	Days        int              `json:"days"`
	Reviews     int              `json:"reviews"`
	Approved    int              `json:"approved"`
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
			Stale:      !h.LastPoll.IsZero() && now.Sub(h.LastPoll) > 2*cfg.PollInterval+cfg.ReviewTimeout,
		}
		if h.ClaudeAuthError != "" {
			st.Login = LoginStatus{Error: h.ClaudeAuthError, Since: h.ClaudeAuthErrorSince, Hint: reviewer.LoginHint}
		}
	}

	if !cfg.Schedule.IsEmpty() {
		st.Schedule = ScheduleStatus{
			Configured: true,
			Active:     cfg.Schedule.IsActive(now),
			Window:     fmt.Sprintf("%s %s–%s %s", strings.Join(cfg.Schedule.Days, ", "), cfg.Schedule.StartTime, cfg.Schedule.EndTime, cfg.Schedule.Timezone),
		}
		if !st.Schedule.Active {
			if next := cfg.Schedule.NextWindowOpen(now); !next.IsZero() {
				st.Schedule.NextChange = next.Format("Mon 15:04 MST")
			}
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
	maxRepo := 0
	for _, r := range st.Repos {
		maxRepo = max(maxRepo, r.Reviews)
	}
	for i := range st.Repos {
		if maxRepo > 0 {
			st.Repos[i].BarPct = st.Repos[i].Reviews * 100 / maxRepo
		}
	}

	return st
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
