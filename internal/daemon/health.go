package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/moffa90/pr-sentinel/internal/config"
)

// HealthStatus represents the daemon's last known state.
type HealthStatus struct {
	LastPoll   time.Time `json:"last_poll"`
	CycleCount int       `json:"cycle_count"`
	LastErrors int       `json:"last_errors"`
	// LastFailures says what the last cycle's errors were.
	LastFailures     []CycleFailure `json:"last_failures,omitempty"`
	PID              int            `json:"pid"`
	ScheduleActive   bool           `json:"schedule_active"`
	NextWindowChange string         `json:"next_window_change,omitempty"`
	// ClaudeAuthError is set while the claude CLI is refusing runs because it
	// isn't logged in; ClaudeAuthErrorSince is when that was first seen.
	ClaudeAuthError      string     `json:"claude_auth_error,omitempty"`
	ClaudeAuthErrorSince *time.Time `json:"claude_auth_error_since,omitempty"`
	// ClaudeLimitError is set while the claude CLI is refusing runs because
	// the account hit its usage limit; ClaudeLimitResetsAt is when the
	// refusal said it resets, if it could be read. Readers treat the outage as
	// over once that passes, even before the daemon's next cycle.
	ClaudeLimitError      string     `json:"claude_limit_error,omitempty"`
	ClaudeLimitErrorSince *time.Time `json:"claude_limit_error_since,omitempty"`
	ClaudeLimitResetsAt   *time.Time `json:"claude_limit_resets_at,omitempty"`
}

// UsageLimited reports whether the usage-limit pause is still on at now: set,
// and its reset time (if known) not yet reached.
func (h HealthStatus) UsageLimited(now time.Time) bool {
	return h.ClaudeLimitError != "" && (h.ClaudeLimitResetsAt == nil || now.Before(*h.ClaudeLimitResetsAt))
}

// HealthPath returns the path to the health status file.
func HealthPath() string {
	return filepath.Join(config.ConfigDir(), "health.json")
}

// WriteHealth writes the current health status to disk.
func WriteHealth(h HealthStatus) error {
	data, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(HealthPath(), data, 0o600)
}

// ReadHealth reads the health status from disk.
func ReadHealth() (HealthStatus, error) {
	data, err := os.ReadFile(HealthPath())
	if err != nil {
		return HealthStatus{}, err
	}
	var h HealthStatus
	return h, json.Unmarshal(data, &h)
}
