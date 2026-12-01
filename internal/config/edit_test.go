package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const editFixture = `# pr-sentinel config — hand-written comment that must survive
poll_interval: 10m0s
github_user: u
repos:
    # first repo: its comment must survive when another repo changes
    - name: o/a
      path: /tmp/a
      mode: live
    - name: o/b
      path: /tmp/b
      mode: dry-run
schedule:
    days: [mon, tue]
    start_time: "08:00"
    end_time: "19:00"
    timezone: America/New_York
`

func writeFixture(t *testing.T) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(editFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := FileHash(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, h
}

func TestUpdateRepos_EditKeepsCommentsAndOtherRepos(t *testing.T) {
	path, h := writeFixture(t)

	newHash, err := UpdateRepos(path, h, func(rs []RepoConfig) ([]RepoConfig, error) {
		rs[1].Mode = ModeLive
		rs[1].ReviewInstructions = "Go. Check error wrapping."
		return rs, nil
	})
	if err != nil {
		t.Fatalf("UpdateRepos: %v", err)
	}
	data, _ := os.ReadFile(path)
	out := string(data)
	for _, want := range []string{
		"# pr-sentinel config — hand-written comment that must survive",
		"# first repo: its comment must survive",
		"review_instructions: Go. Check error wrapping.",
		"timezone: America/New_York",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output is missing %q:\n%s", want, out)
		}
	}
	if got, _ := FileHash(path); got != newHash {
		t.Error("returned hash doesn't match the file")
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load after edit: %v", err)
	}
	if cfg.Repos[1].Mode != ModeLive || cfg.Repos[0].Path != "/tmp/a" {
		t.Errorf("repos = %+v", cfg.Repos)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", info.Mode().Perm())
	}
	if bak, err := os.ReadFile(path + ".bak-web"); err != nil || string(bak) != editFixture {
		t.Errorf("backup missing or wrong: %v", err)
	}
}

func TestUpdateRepos_AddAndRemove(t *testing.T) {
	path, h := writeFixture(t)
	h, err := UpdateRepos(path, h, func(rs []RepoConfig) ([]RepoConfig, error) {
		return append(rs, RepoConfig{Name: "o/c", Path: "/tmp/c", Mode: ModeDryRun}), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateRepos(path, h, func(rs []RepoConfig) ([]RepoConfig, error) {
		return rs[1:], nil // drop o/a
	}); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 2 || cfg.Repos[0].Name != "o/b" || cfg.Repos[1].Name != "o/c" {
		t.Errorf("repos = %+v", cfg.Repos)
	}
}

func TestUpdateRepos_RefusesStaleHashAndInvalidConfig(t *testing.T) {
	path, h := writeFixture(t)

	if _, err := UpdateRepos(path, "stale", func(rs []RepoConfig) ([]RepoConfig, error) { return rs, nil }); !errors.Is(err, ErrConfigChanged) {
		t.Errorf("stale hash: err = %v, want ErrConfigChanged", err)
	}
	_, err := UpdateRepos(path, h, func(rs []RepoConfig) ([]RepoConfig, error) {
		rs[0].Mode = "sometimes"
		return rs, nil
	})
	if err == nil || !strings.Contains(err.Error(), "mode") {
		t.Errorf("invalid mode: err = %v, want a validation error", err)
	}
	if data, _ := os.ReadFile(path); string(data) != editFixture {
		t.Error("a refused edit changed the file")
	}
	editErr := errors.New("nope")
	if _, err := UpdateRepos(path, h, func(rs []RepoConfig) ([]RepoConfig, error) { return nil, editErr }); !errors.Is(err, editErr) {
		t.Errorf("edit error not returned: %v", err)
	}
}

func TestUpdateReposAs_SeparateBackups(t *testing.T) {
	path, h := writeFixture(t)
	if _, err := UpdateReposAs(path, h, "cli", func(rs []RepoConfig) ([]RepoConfig, error) {
		rs[0].Mode = ModeDryRun
		return rs, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".bak-cli"); err != nil {
		t.Errorf("cli backup missing: %v", err)
	}
	if _, err := os.Stat(path + ".bak-web"); !os.IsNotExist(err) {
		t.Errorf("a cli edit must not write the web backup (err=%v)", err)
	}
	if _, err := UpdateReposAs(path, h, "../x", func(rs []RepoConfig) ([]RepoConfig, error) { return rs, nil }); err == nil {
		t.Error("a path-like backup name must be refused")
	}
}
