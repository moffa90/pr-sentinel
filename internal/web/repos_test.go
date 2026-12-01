package web

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moffa90/pr-sentinel/internal/activity"
	"github.com/moffa90/pr-sentinel/internal/config"
	"github.com/moffa90/pr-sentinel/internal/daemon"
	"github.com/moffa90/pr-sentinel/internal/discovery"
)

const editorConfig = `# keep me
github_user: u
repos_dir: /clones
repos:
    - name: o/a
      path: /clones/a
      mode: live
      teams_webhook: https://example.invalid/secret-token
`

// editorSources returns sources backed by a real config file, with clones
// resolved by a stub instead of git.
func editorSources(t *testing.T) Sources {
	t.Helper()
	src := testSources(t, daemon.HealthStatus{}, nil)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(editorConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	src.ConfigPath = path
	src.Config = func() config.Config {
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		return cfg
	}
	src.Activity = activity.New(10)

	clones := map[string]string{"/clones/a": "o/a", "/clones/b": "o/b", "/clones/other": "x/y"}
	origOrigin, origScan := originRepo, scanRepos
	originRepo = func(p string) string { return clones[p] }
	scanRepos = func(string) ([]discovery.DiscoveredRepo, error) {
		return []discovery.DiscoveredRepo{{Name: "o/a", Path: "/clones/a"}, {Name: "o/b", Path: "/clones/b"}}, nil
	}
	t.Cleanup(func() { originRepo, scanRepos = origOrigin, origScan })
	return src
}

func hashOf(t *testing.T, src Sources) string {
	t.Helper()
	h, err := config.FileHash(src.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestRepoForm_NeverSendsTheWebhook(t *testing.T) {
	src := editorSources(t)
	rec := get(t, NewHandler(src), "/repos/form?name=o%2Fa", "127.0.0.1")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Edit o/a") {
		t.Fatalf("status=%d body=%s", rec.Code, body)
	}
	if strings.Contains(body, "secret-token") {
		t.Error("the form leaked the webhook URL")
	}
	if !strings.Contains(body, "Keep the current webhook") {
		t.Error("the form doesn't say a webhook is set")
	}
	if rec := get(t, NewHandler(src), "/repos/form?name=nope%2Fnope", "127.0.0.1"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown repo: status = %d", rec.Code)
	}
}

func TestRepoAdd_ListsOnlyUnconfiguredClones(t *testing.T) {
	body := get(t, NewHandler(editorSources(t)), "/repos/add", "127.0.0.1").Body.String()
	if !strings.Contains(body, "o/b") || strings.Contains(body, "<strong>o/a</strong>") {
		t.Errorf("add list = %s", body)
	}
}

func TestRepoSave_EditKeepsWebhookAndComments(t *testing.T) {
	src := editorSources(t)
	h := NewHandler(src)
	form := url.Values{
		"hash": {hashOf(t, src)}, "name": {"o/a"}, "path": {"/clones/a"}, "mode": {"dry-run"},
		"review_instructions": {"Go."}, "issues_enabled": {"on"}, "issues_min_severity": {"MEDIUM"},
		"issues_labels": {"pr-sentinel, bot"}, "webhook_action": {"keep"}, "webhook_set": {"1"},
	}
	rec := post(t, h, "/repos/save", form, htmxSameOrigin)
	if rec.Code != http.StatusOK || rec.Header().Get("HX-Trigger") != "config-saved" {
		t.Fatalf("status=%d trigger=%q body=%s", rec.Code, rec.Header().Get("HX-Trigger"), rec.Body)
	}
	cfg := src.Config()
	r := cfg.Repos[0]
	if r.Mode != "dry-run" || r.ReviewInstructions != "Go." || !r.Issues.Enabled || r.Issues.MinSeverity != "MEDIUM" ||
		strings.Join(r.Issues.Labels, "|") != "pr-sentinel|bot" || r.TeamsWebhook != "https://example.invalid/secret-token" {
		t.Errorf("repo = %+v", r)
	}
	data, _ := os.ReadFile(src.ConfigPath)
	if !strings.Contains(string(data), "# keep me") {
		t.Error("comment lost")
	}
	if ev := src.Activity.Snapshot().Events; len(ev) != 1 || strings.Contains(ev[0].Message, "secret") || !strings.Contains(ev[0].Message, "mode → dry run") {
		t.Errorf("feed = %+v", ev)
	}
}

func TestRepoSave_Add(t *testing.T) {
	src := editorSources(t)
	form := url.Values{"hash": {hashOf(t, src)}, "new": {"1"}, "name": {"o/b"}, "path": {"/clones/b"}, "mode": {"dry-run"}}
	if rec := post(t, NewHandler(src), "/repos/save", form, htmxSameOrigin); rec.Header().Get("HX-Trigger") != "config-saved" {
		t.Fatalf("add failed: %s", rec.Body)
	}
	cfg := src.Config()
	if len(cfg.Repos) != 2 || cfg.Repos[1].Name != "o/b" || cfg.Repos[1].Mode != "dry-run" {
		t.Errorf("repos = %+v", cfg.Repos)
	}
}

func TestRepoSave_Refusals(t *testing.T) {
	src := editorSources(t)
	h := NewHandler(src)
	base := func() url.Values {
		return url.Values{"hash": {hashOf(t, src)}, "name": {"o/a"}, "path": {"/clones/a"}, "mode": {"live"}, "webhook_action": {"keep"}}
	}
	cases := map[string]struct {
		mutate func(url.Values)
		want   string
	}{
		"wrong clone":      {func(v url.Values) { v.Set("path", "/clones/other") }, "is a clone of x/y"},
		"not a clone":      {func(v url.Values) { v.Set("path", "/nowhere") }, "not a git clone"},
		"stale hash":       {func(v url.Values) { v.Set("hash", "old") }, "changed since this form was opened"},
		"bad mode":         {func(v url.Values) { v.Set("mode", "sometimes") }, "mode"},
		"no strategy":      {func(v url.Values) { v.Set("automerge_enabled", "on") }, "merge strategy"},
		"duplicate on add": {func(v url.Values) { v.Set("new", "1") }, "already configured"},
	}
	for name, c := range cases {
		form := base()
		c.mutate(form)
		rec := post(t, h, "/repos/save", form, htmxSameOrigin)
		if rec.Header().Get("HX-Trigger") != "" || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s: trigger=%q, body missing %q:\n%s", name, rec.Header().Get("HX-Trigger"), c.want, rec.Body)
		}
	}
	if rec := post(t, h, "/repos/save", base(), map[string]string{"Sec-Fetch-Site": "cross-site", "HX-Request": "true"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site save: status = %d", rec.Code)
	}
	if data, _ := os.ReadFile(src.ConfigPath); string(data) != editorConfig {
		t.Error("a refused save changed the file")
	}
}

func TestRepoRemove(t *testing.T) {
	src := editorSources(t)
	form := url.Values{"hash": {hashOf(t, src)}, "name": {"o/a"}}
	if rec := post(t, NewHandler(src), "/repos/remove", form, htmxSameOrigin); rec.Header().Get("HX-Trigger") != "config-saved" {
		t.Fatalf("remove failed: %s", rec.Body)
	}
	if cfg := src.Config(); len(cfg.Repos) != 0 {
		t.Errorf("repos = %+v", cfg.Repos)
	}
}

func TestEditingOffWithoutConfigPath(t *testing.T) {
	h := NewHandler(testSources(t, daemon.HealthStatus{}, nil))
	if rec := get(t, h, "/repos/add", "127.0.0.1"); rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404 when editing is off", rec.Code)
	}
	if strings.Contains(get(t, h, "/", "127.0.0.1").Body.String(), "/repos/add") {
		t.Error("Add button shown when editing is off")
	}
}
