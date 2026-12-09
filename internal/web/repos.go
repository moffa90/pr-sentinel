package web

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/moffa90/pr-sentinel/internal/activity"
	"github.com/moffa90/pr-sentinel/internal/config"
	"github.com/moffa90/pr-sentinel/internal/discovery"
)

// RepoForm is the add/edit dialog for one repository.
type RepoForm struct {
	New      bool
	Hash     string // config file hash the form was rendered from
	Repo     config.RepoConfig
	Labels   string // issues.labels, comma-separated
	Webhook  bool   // a per-repo Teams webhook is set (its URL is never sent)
	Problems []string
}

// AddList is the "Add repo" dialog: local clones not configured yet.
type AddList struct {
	ReposDir string
	Repos    []discovery.DiscoveredRepo
	Problem  string
}

// originRepo reports the GitHub repo of a local clone; a variable for tests.
var originRepo = discovery.OriginRepo

// scanRepos lists local clones under a directory; a variable for tests.
var scanRepos = discovery.ScanDirectory

// registerRepoRoutes adds the repository editor endpoints. Editing is off
// (no routes) when the page doesn't know the config file's path.
func registerRepoRoutes(mux *http.ServeMux, src Sources) {
	if src.ConfigPath == "" {
		return
	}
	fragment := func(w http.ResponseWriter, name string, data any) {
		var buf bytes.Buffer
		if err := statusTemplate.ExecuteTemplate(&buf, name, data); err != nil {
			slog.Error("status page: rendering failed", "template", name, "error", err)
			http.Error(w, "rendering failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = buf.WriteTo(w)
	}

	mux.HandleFunc("GET /repos/form", func(w http.ResponseWriter, r *http.Request) {
		hash, err := config.FileHash(src.ConfigPath)
		if err != nil {
			http.Error(w, "reading config failed", http.StatusInternalServerError)
			return
		}
		cfg := src.Config()
		q := r.URL.Query()
		form := RepoForm{Hash: hash}
		if q.Get("new") == "1" {
			form.New = true
			form.Repo = config.RepoConfig{
				Name:   q.Get("name"),
				Path:   q.Get("path"),
				Mode:   config.ModeDryRun, // nothing is posted until someone switches it to live
				Issues: config.IssuesConfig{MinSeverity: config.DefaultIssueMinSeverity},
			}
		} else {
			repo, ok := cfg.FindRepo(q.Get("name"))
			if !ok {
				http.Error(w, "unknown repository", http.StatusNotFound)
				return
			}
			form.Repo = repo
			form.Labels = strings.Join(repo.Issues.Labels, ", ")
			form.Webhook = repo.TeamsWebhook != ""
		}
		form.Repo.TeamsWebhook = "" // never sent to the browser
		fragment(w, "repo-form", form)
	})

	mux.HandleFunc("GET /repos/add", func(w http.ResponseWriter, r *http.Request) {
		cfg := src.Config()
		list := AddList{ReposDir: cfg.ReposDir}
		found, err := scanRepos(config.ExpandPath(cfg.ReposDir))
		if err != nil {
			list.Problem = err.Error()
		}
		configured := map[string]bool{}
		for _, r := range cfg.Repos {
			configured[r.Name] = true
		}
		for _, d := range found {
			if !configured[d.Name] {
				list.Repos = append(list.Repos, d)
			}
		}
		sort.Slice(list.Repos, func(i, j int) bool { return list.Repos[i].Name < list.Repos[j].Name })
		fragment(w, "repo-add", list)
	})

	mux.HandleFunc("POST /repos/save", func(w http.ResponseWriter, r *http.Request) {
		if !allowAction(w, r) {
			return
		}
		form, webhookAction, webhookURL := parseRepoForm(r)
		repo := form.Repo
		if problems := checkRepo(repo); len(problems) > 0 {
			form.Problems = problems
			fragment(w, "repo-form", form)
			return
		}

		var changed []string
		_, err := config.UpdateRepos(src.ConfigPath, form.Hash, func(repos []config.RepoConfig) ([]config.RepoConfig, error) {
			i := indexOf(repos, repo.Name)
			if form.New {
				if i >= 0 {
					return nil, fmt.Errorf("%s is already configured", repo.Name)
				}
				repo.TeamsWebhook = webhookURL
				changed = []string{"added in " + strings.ToLower(modeLabel(repo.Mode))}
				return append(repos, repo), nil
			}
			if i < 0 {
				return nil, fmt.Errorf("%s is no longer configured", repo.Name)
			}
			switch webhookAction {
			case "replace":
				repo.TeamsWebhook = webhookURL
			case "clear":
				repo.TeamsWebhook = ""
			default:
				repo.TeamsWebhook = repos[i].TeamsWebhook
			}
			changed = diffRepo(repos[i], repo)
			repos[i] = repo
			return repos, nil
		})
		if err != nil {
			form.Problems = []string{saveProblem(err)}
			fragment(w, "repo-form", form)
			return
		}
		if len(changed) > 0 {
			msg := "Settings changed: " + strings.Join(changed, ", ")
			if form.New {
				msg = "Repository " + changed[0]
			}
			slog.Info("repository config changed from the dashboard", "repo", repo.Name, "changed", strings.Join(changed, ","))
			src.Activity.Note(activity.KindConfig, repo.Name, 0, msg)
		}
		w.Header().Set("HX-Trigger", "config-saved")
		fragment(w, "repo-saved", repo.Name)
	})

	mux.HandleFunc("POST /repos/remove", func(w http.ResponseWriter, r *http.Request) {
		if !allowAction(w, r) {
			return
		}
		name, hash := r.PostFormValue("name"), r.PostFormValue("hash")
		_, err := config.UpdateRepos(src.ConfigPath, hash, func(repos []config.RepoConfig) ([]config.RepoConfig, error) {
			i := indexOf(repos, name)
			if i < 0 {
				return nil, fmt.Errorf("%s is no longer configured", name)
			}
			return append(repos[:i], repos[i+1:]...), nil
		})
		if err != nil {
			// Re-render the form with the problem, from the current file.
			cfg := src.Config()
			repo, _ := cfg.FindRepo(name)
			repo.TeamsWebhook = ""
			h, _ := config.FileHash(src.ConfigPath)
			fragment(w, "repo-form", RepoForm{Hash: h, Repo: repo, Problems: []string{saveProblem(err)}})
			return
		}
		slog.Info("repository removed from the dashboard", "repo", name)
		src.Activity.Add(activity.LevelWarn, name, 0, "Repository removed; its review history is kept")
		w.Header().Set("HX-Trigger", "config-saved")
		fragment(w, "repo-saved", name)
	})
}

// parseRepoForm reads the editor's fields. The webhook URL is returned
// separately so it never ends up in a form that is rendered back.
func parseRepoForm(r *http.Request) (form RepoForm, webhookAction, webhookURL string) {
	v := func(k string) string { return strings.TrimSpace(r.PostFormValue(k)) }
	on := func(k string) bool { return r.PostFormValue(k) == "on" }
	form = RepoForm{
		New:     r.PostFormValue("new") == "1",
		Hash:    r.PostFormValue("hash"),
		Labels:  v("issues_labels"),
		Webhook: r.PostFormValue("webhook_set") == "1",
		Repo: config.RepoConfig{
			Name:               v("name"),
			Path:               v("path"),
			Mode:               v("mode"),
			ReviewOwnPRs:       on("review_own_prs"),
			ReviewInstructions: strings.TrimSpace(strings.ReplaceAll(r.PostFormValue("review_instructions"), "\r\n", "\n")),
			AutoMerge: config.AutoMergeConfig{
				Enabled:      on("automerge_enabled"),
				Strategy:     v("automerge_strategy"),
				DeleteBranch: on("automerge_delete_branch"),
				RequireLabel: v("automerge_require_label"),
			},
			Issues: config.IssuesConfig{
				Enabled:     on("issues_enabled"),
				MinSeverity: v("issues_min_severity"),
			},
		},
	}
	for _, l := range strings.Split(form.Labels, ",") {
		if l = strings.TrimSpace(l); l != "" {
			form.Repo.Issues.Labels = append(form.Repo.Issues.Labels, l)
		}
	}
	webhookAction, webhookURL = r.PostFormValue("webhook_action"), v("webhook_url")
	if form.New && webhookURL != "" {
		webhookAction = "replace"
	}
	if webhookAction != "replace" {
		webhookURL = ""
	}
	return form, webhookAction, webhookURL
}

// checkRepo validates what config.Validate can't: the path must be a clone of
// the named repo, because the daemon runs Claude inside it.
func checkRepo(r config.RepoConfig) []string {
	var problems []string
	if r.Name == "" || strings.Count(r.Name, "/") != 1 {
		problems = append(problems, "Name must be owner/repo.")
	}
	if r.Path == "" {
		problems = append(problems, "Path is required.")
	} else if got := originRepo(config.ExpandPath(r.Path)); got == "" {
		problems = append(problems, fmt.Sprintf("%s is not a git clone with a GitHub origin.", r.Path))
	} else if !strings.EqualFold(got, r.Name) {
		problems = append(problems, fmt.Sprintf("%s is a clone of %s, not %s.", r.Path, got, r.Name))
	}
	if r.AutoMerge.Enabled && r.AutoMerge.Strategy == "" {
		problems = append(problems, "Pick a merge strategy to enable auto-merge.")
	}
	return problems
}

// saveProblem turns a save error into a message for the form.
func saveProblem(err error) string {
	if errors.Is(err, config.ErrConfigChanged) {
		return "The config file changed since this form was opened (from the CLI or an editor). Close and reopen the form to edit the latest version."
	}
	return err.Error()
}

func indexOf(repos []config.RepoConfig, name string) int {
	for i, r := range repos {
		if r.Name == name {
			return i
		}
	}
	return -1
}

// diffRepo names the settings that differ, for the activity feed. It never
// includes values, so a webhook URL can't leak into the feed.
func diffRepo(a, b config.RepoConfig) []string {
	var d []string
	add := func(changed bool, label string) {
		if changed {
			d = append(d, label)
		}
	}
	add(a.Path != b.Path, "path")
	add(a.Mode != b.Mode, "mode → "+strings.ToLower(modeLabel(b.Mode)))
	add(a.ReviewOwnPRs != b.ReviewOwnPRs, "review own PRs")
	add(a.ReviewInstructions != b.ReviewInstructions, "review instructions")
	add(a.TeamsWebhook != b.TeamsWebhook, "Teams webhook")
	add(a.AutoMerge != b.AutoMerge, "auto-merge")
	add(a.Issues.Enabled != b.Issues.Enabled || a.Issues.MinSeverity != b.Issues.MinSeverity ||
		strings.Join(a.Issues.Labels, ",") != strings.Join(b.Issues.Labels, ","), "issues")
	return d
}
