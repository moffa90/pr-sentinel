package config

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/moffa90/pr-sentinel/internal/schedule"
)

// Mode constants
const (
	ModeDryRun = "dry-run"
	ModeLive   = "live"
)

// Default values
const (
	DefaultPollInterval       = 10 * time.Minute
	DefaultMaxReviewsCycle    = 5
	DefaultMaxReviewsDay      = 20
	DefaultReviewTimeout      = 10 * time.Minute
	DefaultDisclosureText     = "> AI-assisted review by [pr-sentinel](https://github.com/moffa90/pr-sentinel)"
	DefaultMaxParallelReviews = 3
	DefaultReviewModel        = "opus"
	DefaultWebListen          = "127.0.0.1:8787"
)

// Config is the top-level configuration.
type Config struct {
	PollInterval       time.Duration      `yaml:"poll_interval"`
	MaxReviewsPerCycle int                `yaml:"max_reviews_per_cycle"`
	MaxReviewsPerDay   int                `yaml:"max_reviews_per_day"`
	MaxParallelReviews int                `yaml:"max_parallel_reviews"`
	ReposDir           string             `yaml:"repos_dir"`
	ReviewTimeout      time.Duration      `yaml:"review_timeout"`
	GitHubUser         string             `yaml:"github_user"`
	Review             ReviewConfig       `yaml:"review"`
	Notifications      NotificationConfig `yaml:"notifications"`
	Repos              []RepoConfig       `yaml:"repos"`
	Schedule           schedule.Config    `yaml:"schedule"`
	Web                WebConfig          `yaml:"web"`
}

// WebConfig controls the status page the daemon serves. The page has no
// authentication, so Listen must be a loopback address unless AllowLAN is
// set; then other machines get a read-only page (actions and the repository
// editor stay loopback-only). Changes take effect when the daemon restarts,
// not on hot reload.
type WebConfig struct {
	Enabled bool   `yaml:"enabled"`
	Listen  string `yaml:"listen"` // host:port; default 127.0.0.1:8787
	// AllowLAN lets Listen be any address (e.g. 0.0.0.0:8787) and accepts
	// this machine's IPs and host name as Host, besides loopback. There is no
	// authentication: anyone on the network can then read PR titles, review
	// errors and failure messages (which may include local paths or CLI
	// output), and cost through /api/status. Only enable it on a network you
	// trust.
	AllowLAN bool `yaml:"allow_lan,omitempty"`
	// AllowedHosts adds Host names the page answers to with AllowLAN (a DNS
	// name or alias for this machine); anything else is refused, so DNS
	// rebinding still can't read the page.
	AllowedHosts []string `yaml:"allowed_hosts,omitempty"`
	// APIToken turns on POST /api/poll for scripts and agents (e.g. after a
	// push), from loopback or, with AllowLAN, the network. Callers send it as
	// "Authorization: Bearer <token>". At least 32 characters; generate one
	// with `openssl rand -hex 32`. Empty disables the endpoint.
	APIToken string `yaml:"api_token,omitempty"`
}

// ReviewConfig holds review behaviour settings.
type ReviewConfig struct {
	Instructions   string `yaml:"instructions"`
	AIDisclosure   bool   `yaml:"ai_disclosure"`
	DisclosureText string `yaml:"disclosure_text"`
	Model          string `yaml:"model"`
	FallbackModel  string `yaml:"fallback_model"`
}

// NotificationConfig holds notification channel settings.
type NotificationConfig struct {
	MacOS   bool          `yaml:"macos"`
	Log     bool          `yaml:"log"`
	Slack   SlackConfig   `yaml:"slack"`
	Teams   TeamsConfig   `yaml:"teams"`
	Webhook WebhookConfig `yaml:"webhook"`
}

// SlackConfig holds Slack notification settings.
type SlackConfig struct {
	Enabled    bool   `yaml:"enabled"`
	WebhookURL string `yaml:"webhook_url"`
}

// TeamsConfig holds Microsoft Teams notification settings.
type TeamsConfig struct {
	Enabled    bool   `yaml:"enabled"`
	WebhookURL string `yaml:"webhook_url"`
}

// WebhookConfig holds generic webhook notification settings.
type WebhookConfig struct {
	Enabled bool   `yaml:"enabled"`
	URL     string `yaml:"url"`
}

// AutoMergeConfig holds per-repo auto-merge settings.
type AutoMergeConfig struct {
	Enabled      bool   `yaml:"enabled"`
	Strategy     string `yaml:"strategy"`
	DeleteBranch bool   `yaml:"delete_branch"`
	RequireLabel string `yaml:"require_label"`
}

// IssuesConfig holds per-repo settings for opening GitHub issues from review findings.
type IssuesConfig struct {
	Enabled     bool     `yaml:"enabled"`
	MinSeverity string   `yaml:"min_severity"`
	Labels      []string `yaml:"labels"`
}

// Severity levels, lowest to highest.
var severityRank = map[string]int{"LOW": 1, "MEDIUM": 2, "HIGH": 3}

// DefaultIssueMinSeverity is used when issues.min_severity is empty.
const DefaultIssueMinSeverity = "HIGH"

// Qualifies reports whether a finding severity meets the configured minimum.
// Unknown severities never qualify.
func (ic IssuesConfig) Qualifies(severity string) bool {
	min := ic.MinSeverity
	if min == "" {
		min = DefaultIssueMinSeverity
	}
	rank, ok := severityRank[strings.ToUpper(severity)]
	if !ok {
		return false
	}
	return rank >= severityRank[strings.ToUpper(min)]
}

// RepoConfig holds per-repository settings.
type RepoConfig struct {
	Name               string          `yaml:"name"`
	Path               string          `yaml:"path"`
	Mode               string          `yaml:"mode"`
	ReviewOwnPRs       bool            `yaml:"review_own_prs"`
	ReviewInstructions string          `yaml:"review_instructions"`
	TeamsWebhook       string          `yaml:"teams_webhook"`
	AutoMerge          AutoMergeConfig `yaml:"auto_merge"`
	Issues             IssuesConfig    `yaml:"issues"`
}

// DefaultConfig returns a Config populated with default values.
func DefaultConfig() Config {
	return Config{
		PollInterval:       DefaultPollInterval,
		MaxReviewsPerCycle: DefaultMaxReviewsCycle,
		MaxReviewsPerDay:   DefaultMaxReviewsDay,
		MaxParallelReviews: DefaultMaxParallelReviews,
		ReposDir:           "~/Git",
		ReviewTimeout:      DefaultReviewTimeout,
		GitHubUser:         "",
		Review: ReviewConfig{
			Instructions:   "",
			AIDisclosure:   true,
			DisclosureText: DefaultDisclosureText,
			Model:          DefaultReviewModel,
		},
		Notifications: NotificationConfig{
			MacOS: true,
			Log:   true,
			Slack: SlackConfig{
				Enabled:    false,
				WebhookURL: "",
			},
			Teams: TeamsConfig{
				Enabled:    false,
				WebhookURL: "",
			},
			Webhook: WebhookConfig{
				Enabled: false,
				URL:     "",
			},
		},
		Repos: []RepoConfig{},
		Web: WebConfig{
			Enabled: false,
			Listen:  DefaultWebListen,
		},
	}
}

// ConfigDir returns the configuration directory path (~/.config/pr-sentinel).
func ConfigDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", ".config", "pr-sentinel")
	}
	return filepath.Join(home, ".config", "pr-sentinel")
}

// DefaultConfigPath returns the default configuration file path.
func DefaultConfigPath() string {
	return filepath.Join(ConfigDir(), "config.yaml")
}

// ExpandPath replaces a leading ~/ with the user's home directory.
func ExpandPath(path string) string {
	if !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	return filepath.Join(home, path[2:])
}

// Load reads a YAML config file from the given path.
// If the file does not exist it returns an error.
func Load(path string) (Config, error) {
	expanded := ExpandPath(path)

	data, err := os.ReadFile(expanded)
	if err != nil {
		return Config{}, fmt.Errorf("reading config file: %w", err)
	}
	restrictPermissions(expanded)

	cfg := DefaultConfig()
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parsing config file: %w", err)
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("invalid config: %w", err)
	}

	return cfg, nil
}

// restrictPermissions tightens a config file readable by group or others to
// 0600, since it can hold webhook URLs. A file edited by hand or by a script
// keeps whatever mode it had, so this runs on every load.
func restrictPermissions(path string) {
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0o077 == 0 {
		return
	}
	if err := os.Chmod(path, 0o600); err != nil {
		slog.Warn("config file is readable by other users and could not be restricted", "path", path, "mode", info.Mode().Perm(), "error", err)
		return
	}
	slog.Warn("config file was readable by other users, restricted to 0600", "path", path, "previous_mode", info.Mode().Perm())
}

// Validate checks that config values are sane and returns an error describing
// the first problem found.
func (c *Config) Validate() error {
	if c.PollInterval <= 0 {
		return fmt.Errorf("poll_interval must be positive, got %s", c.PollInterval)
	}
	if c.MaxReviewsPerCycle <= 0 {
		return fmt.Errorf("max_reviews_per_cycle must be positive, got %d", c.MaxReviewsPerCycle)
	}
	if c.MaxReviewsPerDay <= 0 {
		return fmt.Errorf("max_reviews_per_day must be positive, got %d", c.MaxReviewsPerDay)
	}
	if c.MaxParallelReviews <= 0 {
		return fmt.Errorf("max_parallel_reviews must be positive, got %d", c.MaxParallelReviews)
	}
	if c.ReviewTimeout <= 0 {
		return fmt.Errorf("review_timeout must be positive, got %s", c.ReviewTimeout)
	}
	if c.Review.FallbackModel != "" && strings.EqualFold(c.Review.FallbackModel, c.Review.Model) {
		return fmt.Errorf("review.fallback_model must differ from review.model, both are %q", c.Review.Model)
	}
	if c.ReposDir == "" {
		return fmt.Errorf("repos_dir must not be empty")
	}
	for i, r := range c.Repos {
		if r.Name == "" {
			return fmt.Errorf("repos[%d].name must not be empty", i)
		}
		if !strings.Contains(r.Name, "/") {
			return fmt.Errorf("repos[%d].name must be in owner/repo format, got %q", i, r.Name)
		}
		if r.Mode != "" && r.Mode != ModeDryRun && r.Mode != ModeLive {
			return fmt.Errorf("repos[%d].mode must be %q or %q, got %q", i, ModeDryRun, ModeLive, r.Mode)
		}
		if r.AutoMerge.Enabled {
			if r.AutoMerge.Strategy == "" {
				return fmt.Errorf("repos[%d].auto_merge.strategy must be set when enabled", i)
			}
			validStrategies := map[string]bool{"merge": true, "squash": true, "rebase": true}
			if !validStrategies[r.AutoMerge.Strategy] {
				return fmt.Errorf("repos[%d].auto_merge.strategy must be merge, squash, or rebase, got %q", i, r.AutoMerge.Strategy)
			}
		}
		if r.Issues.MinSeverity != "" {
			if _, ok := severityRank[strings.ToUpper(r.Issues.MinSeverity)]; !ok {
				return fmt.Errorf("repos[%d].issues.min_severity must be HIGH, MEDIUM, or LOW, got %q", i, r.Issues.MinSeverity)
			}
		}
	}
	if err := c.Schedule.Validate(); err != nil {
		return err
	}
	if c.Web.Enabled {
		if err := validateListen(c.Web.Listen, c.Web.AllowLAN); err != nil {
			return fmt.Errorf("web.listen: %w", err)
		}
		if t := c.Web.APIToken; t != "" && (len(t) < minAPITokenLen || strings.TrimSpace(t) != t) {
			return fmt.Errorf("web.api_token must be at least %d characters with no surrounding spaces (try `openssl rand -hex 32`)", minAPITokenLen)
		}
	}
	return nil
}

// minAPITokenLen keeps web.api_token from being guessable.
const minAPITokenLen = 32

// validateListen checks that addr is host:port, on a loopback interface
// unless lan is set. The status page shows PR titles and errors without any
// authentication, so it is only reachable from the network when asked for.
func validateListen(addr string, lan bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("must be host:port, got %q: %w", addr, err)
	}
	if p, err := net.LookupPort("tcp", port); err != nil || p <= 0 {
		return fmt.Errorf("invalid port in %q", addr)
	}
	if host == "localhost" || (lan && host == "") {
		return nil
	}
	ip := net.ParseIP(host)
	if lan && ip != nil {
		return nil
	}
	if ip == nil || !ip.IsLoopback() {
		if lan {
			return fmt.Errorf("must be an IP address, localhost or :port, got %q", host)
		}
		return fmt.Errorf("must be a loopback address (127.0.0.1, ::1 or localhost) unless web.allow_lan is set, got %q", host)
	}
	return nil
}

// Save writes the config as YAML to the given path, creating directories as needed.
func Save(cfg Config, path string) error {
	expanded := ExpandPath(path)

	dir := filepath.Dir(expanded)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}

	data, err := yaml.Marshal(&cfg)
	if err != nil {
		return fmt.Errorf("marshalling config: %w", err)
	}

	if err := os.WriteFile(expanded, data, 0o600); err != nil {
		return fmt.Errorf("writing config file: %w", err)
	}
	// WriteFile's mode only applies on create; tighten a file that already existed.
	if err := os.Chmod(expanded, 0o600); err != nil {
		return fmt.Errorf("restricting config file permissions: %w", err)
	}

	return nil
}

// FindRepo returns the RepoConfig for the given name and true if found,
// or a zero value and false otherwise.
func (c *Config) FindRepo(name string) (RepoConfig, bool) {
	for _, r := range c.Repos {
		if r.Name == name {
			return r, true
		}
	}
	return RepoConfig{}, false
}

// SetRepoMode sets the mode for the named repo. Returns an error if the
// repo is not found or the mode is invalid.
func (c *Config) SetRepoMode(name, mode string) error {
	if mode != ModeDryRun && mode != ModeLive {
		return fmt.Errorf("invalid mode %q: must be %q or %q", mode, ModeDryRun, ModeLive)
	}

	for i := range c.Repos {
		if c.Repos[i].Name == name {
			c.Repos[i].Mode = mode
			return nil
		}
	}

	return fmt.Errorf("repo %q not found", name)
}
