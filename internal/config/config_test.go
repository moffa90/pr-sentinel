package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()

	if cfg.PollInterval != 10*time.Minute {
		t.Errorf("PollInterval = %v, want %v", cfg.PollInterval, 10*time.Minute)
	}
	if cfg.MaxReviewsPerCycle != 5 {
		t.Errorf("MaxReviewsPerCycle = %d, want 5", cfg.MaxReviewsPerCycle)
	}
	if cfg.MaxReviewsPerDay != 20 {
		t.Errorf("MaxReviewsPerDay = %d, want 20", cfg.MaxReviewsPerDay)
	}
	if cfg.ReviewTimeout != 10*time.Minute {
		t.Errorf("ReviewTimeout = %v, want %v", cfg.ReviewTimeout, 10*time.Minute)
	}
	if cfg.ReposDir != "~/Git" {
		t.Errorf("ReposDir = %q, want %q", cfg.ReposDir, "~/Git")
	}
	if cfg.GitHubUser != "" {
		t.Errorf("GitHubUser = %q, want empty", cfg.GitHubUser)
	}
	if !cfg.Review.AIDisclosure {
		t.Error("Review.AIDisclosure should be true by default")
	}
	if cfg.Review.DisclosureText != DefaultDisclosureText {
		t.Errorf("DisclosureText = %q, want %q", cfg.Review.DisclosureText, DefaultDisclosureText)
	}
	if !cfg.Notifications.MacOS {
		t.Error("Notifications.MacOS should be true by default")
	}
	if !cfg.Notifications.Log {
		t.Error("Notifications.Log should be true by default")
	}
	if cfg.Notifications.Slack.Enabled {
		t.Error("Slack should be disabled by default")
	}
	if cfg.Notifications.Teams.Enabled {
		t.Error("Teams should be disabled by default")
	}
	if cfg.Notifications.Webhook.Enabled {
		t.Error("Webhook should be disabled by default")
	}
	if cfg.Repos == nil || len(cfg.Repos) != 0 {
		t.Errorf("Repos should be an empty non-nil slice, got %v", cfg.Repos)
	}
}

func TestSaveAndLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	cfg := DefaultConfig()
	cfg.GitHubUser = "testuser"
	cfg.Repos = []RepoConfig{
		{
			Name: "owner/repo",
			Path: "/tmp/repo",
			Mode: ModeDryRun,
		},
	}

	if err := Save(cfg, path); err != nil {
		t.Fatalf("Save: %v", err)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if loaded.GitHubUser != "testuser" {
		t.Errorf("GitHubUser = %q, want %q", loaded.GitHubUser, "testuser")
	}
	if loaded.PollInterval != 10*time.Minute {
		t.Errorf("PollInterval = %v, want %v", loaded.PollInterval, 10*time.Minute)
	}
	if loaded.MaxReviewsPerCycle != 5 {
		t.Errorf("MaxReviewsPerCycle = %d, want 5", loaded.MaxReviewsPerCycle)
	}
	if len(loaded.Repos) != 1 {
		t.Fatalf("Repos length = %d, want 1", len(loaded.Repos))
	}
	if loaded.Repos[0].Name != "owner/repo" {
		t.Errorf("Repos[0].Name = %q, want %q", loaded.Repos[0].Name, "owner/repo")
	}
	if loaded.Repos[0].Mode != ModeDryRun {
		t.Errorf("Repos[0].Mode = %q, want %q", loaded.Repos[0].Mode, ModeDryRun)
	}
}

func TestLoadNonexistent(t *testing.T) {
	_, err := Load("/tmp/pr-sentinel-nonexistent-config-12345.yaml")
	if err == nil {
		t.Fatal("Load should return error for nonexistent file")
	}
}

func TestFindRepo(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Repos = []RepoConfig{
		{Name: "owner/repo-a", Path: "/a", Mode: ModeDryRun},
		{Name: "owner/repo-b", Path: "/b", Mode: ModeLive},
	}

	repo, ok := cfg.FindRepo("owner/repo-a")
	if !ok {
		t.Fatal("FindRepo should find owner/repo-a")
	}
	if repo.Path != "/a" {
		t.Errorf("Path = %q, want %q", repo.Path, "/a")
	}

	repo, ok = cfg.FindRepo("owner/repo-b")
	if !ok {
		t.Fatal("FindRepo should find owner/repo-b")
	}
	if repo.Mode != ModeLive {
		t.Errorf("Mode = %q, want %q", repo.Mode, ModeLive)
	}

	_, ok = cfg.FindRepo("nonexistent")
	if ok {
		t.Error("FindRepo should return false for nonexistent repo")
	}
}

func TestSetRepoMode(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Repos = []RepoConfig{
		{Name: "owner/repo", Path: "/r", Mode: ModeDryRun},
	}

	// Valid mode change
	if err := cfg.SetRepoMode("owner/repo", ModeLive); err != nil {
		t.Fatalf("SetRepoMode: %v", err)
	}
	if cfg.Repos[0].Mode != ModeLive {
		t.Errorf("Mode = %q, want %q", cfg.Repos[0].Mode, ModeLive)
	}

	// Switch back
	if err := cfg.SetRepoMode("owner/repo", ModeDryRun); err != nil {
		t.Fatalf("SetRepoMode: %v", err)
	}
	if cfg.Repos[0].Mode != ModeDryRun {
		t.Errorf("Mode = %q, want %q", cfg.Repos[0].Mode, ModeDryRun)
	}

	// Invalid mode
	if err := cfg.SetRepoMode("owner/repo", "invalid"); err == nil {
		t.Error("SetRepoMode should return error for invalid mode")
	}

	// Nonexistent repo
	if err := cfg.SetRepoMode("nonexistent", ModeLive); err == nil {
		t.Error("SetRepoMode should return error for nonexistent repo")
	}
}

func TestExpandPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("cannot determine home dir: %v", err)
	}

	tests := []struct {
		input string
		want  string
	}{
		{"~/Git", filepath.Join(home, "Git")},
		{"~/", home},
		{"/absolute/path", "/absolute/path"},
		{"relative/path", "relative/path"},
		{"~notahome", "~notahome"},
	}

	for _, tc := range tests {
		got := ExpandPath(tc.input)
		if got != tc.want {
			t.Errorf("ExpandPath(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestConfigDir(t *testing.T) {
	dir := ConfigDir()
	if !filepath.IsAbs(dir) {
		t.Errorf("ConfigDir should return absolute path, got %q", dir)
	}
	if filepath.Base(dir) != "pr-sentinel" {
		t.Errorf("ConfigDir base should be 'pr-sentinel', got %q", filepath.Base(dir))
	}
}

func TestDefaultConfigPath(t *testing.T) {
	path := DefaultConfigPath()
	if filepath.Base(path) != "config.yaml" {
		t.Errorf("DefaultConfigPath should end with config.yaml, got %q", path)
	}
}

func TestSaveCreatesDirectories(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "deep", "config.yaml")

	cfg := DefaultConfig()
	if err := Save(cfg, path); err != nil {
		t.Fatalf("Save should create nested directories: %v", err)
	}

	if _, err := os.Stat(path); os.IsNotExist(err) {
		t.Error("config file should exist after Save")
	}
}

func TestDefaultConfig_MaxParallelReviews(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.MaxParallelReviews != 3 {
		t.Errorf("MaxParallelReviews = %d, want 3", cfg.MaxParallelReviews)
	}
}

func TestSaveAndLoad_MaxParallelReviews(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	cfg := DefaultConfig()
	cfg.MaxParallelReviews = 5
	if err := Save(cfg, path); err != nil {
		t.Fatalf("Save: %v", err)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.MaxParallelReviews != 5 {
		t.Errorf("MaxParallelReviews = %d, want 5", loaded.MaxParallelReviews)
	}
}

func TestValidate_Schedule(t *testing.T) {
	cfg := DefaultConfig()
	cfg.GitHubUser = "testuser"
	cfg.Repos = []RepoConfig{
		{Name: "owner/repo", Path: "/tmp", Mode: ModeDryRun},
	}

	// Valid schedule
	cfg.Schedule.Days = []string{"mon", "tue", "wed", "thu", "fri"}
	cfg.Schedule.StartTime = "08:00"
	cfg.Schedule.EndTime = "17:00"
	cfg.Schedule.Timezone = "America/New_York"

	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid schedule should pass: %v", err)
	}

	// Invalid day
	cfg.Schedule.Days = []string{"monday"}
	if err := cfg.Validate(); err == nil {
		t.Error("invalid day should fail validation")
	}
}

func TestValidate_AutoMerge(t *testing.T) {
	base := DefaultConfig()
	base.GitHubUser = "testuser"

	t.Run("valid auto_merge config", func(t *testing.T) {
		cfg := base
		cfg.Repos = []RepoConfig{
			{
				Name: "owner/repo",
				Path: "/tmp",
				Mode: ModeLive,
				AutoMerge: AutoMergeConfig{
					Enabled:      true,
					Strategy:     "squash",
					DeleteBranch: true,
				},
			},
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("valid auto_merge should pass: %v", err)
		}
	})

	t.Run("invalid strategy", func(t *testing.T) {
		cfg := base
		cfg.Repos = []RepoConfig{
			{
				Name: "owner/repo",
				Path: "/tmp",
				Mode: ModeLive,
				AutoMerge: AutoMergeConfig{
					Enabled:  true,
					Strategy: "fast-forward",
				},
			},
		}
		if err := cfg.Validate(); err == nil {
			t.Error("invalid strategy should fail validation")
		}
	})

	t.Run("enabled without strategy", func(t *testing.T) {
		cfg := base
		cfg.Repos = []RepoConfig{
			{
				Name: "owner/repo",
				Path: "/tmp",
				Mode: ModeLive,
				AutoMerge: AutoMergeConfig{
					Enabled: true,
				},
			},
		}
		if err := cfg.Validate(); err == nil {
			t.Error("enabled without strategy should fail validation")
		}
	})

	t.Run("disabled auto_merge needs no strategy", func(t *testing.T) {
		cfg := base
		cfg.Repos = []RepoConfig{
			{
				Name: "owner/repo",
				Path: "/tmp",
				Mode: ModeDryRun,
				AutoMerge: AutoMergeConfig{
					Enabled: false,
				},
			},
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("disabled auto_merge should pass without strategy: %v", err)
		}
	})
}

func TestValidate_IssuesMinSeverity(t *testing.T) {
	tests := []struct {
		name    string
		min     string
		wantErr bool
	}{
		{"empty uses default", "", false},
		{"high", "HIGH", false},
		{"lowercase medium", "medium", false},
		{"low", "LOW", false},
		{"invalid", "CRITICAL", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Repos = []RepoConfig{{
				Name:   "owner/repo",
				Path:   "/tmp",
				Mode:   ModeLive,
				Issues: IssuesConfig{Enabled: true, MinSeverity: tt.min},
			}}
			err := cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestReviewModel(t *testing.T) {
	if got := DefaultConfig().Review.Model; got != DefaultReviewModel {
		t.Errorf("default Review.Model = %q, want %q", got, DefaultReviewModel)
	}

	cfg := DefaultConfig()
	cfg.Review.FallbackModel = "sonnet"
	if err := cfg.Validate(); err != nil {
		t.Errorf("distinct fallback should pass: %v", err)
	}

	cfg.Review.FallbackModel = "OPUS"
	if err := cfg.Validate(); err == nil {
		t.Error("fallback equal to model should fail validation")
	}
}

func TestConfigFilePermissionsTightened(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := DefaultConfig()
	if err := Save(cfg, path); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// A file loosened by hand is tightened on Load.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("after Load perm = %o, want 600", info.Mode().Perm())
	}

	// Save over an existing loose file tightens it too.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Save(cfg, path); err != nil {
		t.Fatalf("Save over existing: %v", err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("after Save perm = %o, want 600", info.Mode().Perm())
	}
}

func TestValidate_Web(t *testing.T) {
	tests := []struct {
		name    string
		web     WebConfig
		wantErr bool
	}{
		{name: "disabled ignores listen", web: WebConfig{Enabled: false, Listen: "0.0.0.0:80"}},
		{name: "default", web: WebConfig{Enabled: true, Listen: DefaultWebListen}},
		{name: "localhost", web: WebConfig{Enabled: true, Listen: "localhost:9000"}},
		{name: "ipv6 loopback", web: WebConfig{Enabled: true, Listen: "[::1]:9000"}},
		{name: "all interfaces", web: WebConfig{Enabled: true, Listen: "0.0.0.0:8787"}, wantErr: true},
		{name: "empty host", web: WebConfig{Enabled: true, Listen: ":8787"}, wantErr: true},
		{name: "lan address", web: WebConfig{Enabled: true, Listen: "192.168.1.10:8787"}, wantErr: true},
		{name: "no port", web: WebConfig{Enabled: true, Listen: "127.0.0.1"}, wantErr: true},
		{name: "bad port", web: WebConfig{Enabled: true, Listen: "127.0.0.1:http-ish"}, wantErr: true},
		{name: "empty", web: WebConfig{Enabled: true, Listen: ""}, wantErr: true},
		{name: "lan all interfaces", web: WebConfig{Enabled: true, Listen: "0.0.0.0:8787", AllowLAN: true}},
		{name: "lan empty host", web: WebConfig{Enabled: true, Listen: ":8787", AllowLAN: true}},
		{name: "lan specific address", web: WebConfig{Enabled: true, Listen: "192.168.1.10:8787", AllowLAN: true}},
		{name: "lan loopback", web: WebConfig{Enabled: true, Listen: DefaultWebListen, AllowLAN: true}},
		{name: "lan host name", web: WebConfig{Enabled: true, Listen: "mac.local:8787", AllowLAN: true}, wantErr: true},
		{name: "lan bad port", web: WebConfig{Enabled: true, Listen: "0.0.0.0:x", AllowLAN: true}, wantErr: true},
		{name: "api token", web: WebConfig{Enabled: true, Listen: DefaultWebListen, APIToken: "0123456789abcdef0123456789abcdef"}},
		{name: "short api token", web: WebConfig{Enabled: true, Listen: DefaultWebListen, APIToken: "secret"}, wantErr: true},
		{name: "api token with spaces", web: WebConfig{Enabled: true, Listen: DefaultWebListen, APIToken: " 0123456789abcdef0123456789abcdef"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Web = tt.web
			err := cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestLoad_WebDefaultsWhenAbsent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("github_user: u\nweb:\n  enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Web.Enabled || cfg.Web.Listen != DefaultWebListen {
		t.Errorf("web = %+v, want enabled on %s", cfg.Web, DefaultWebListen)
	}
}
