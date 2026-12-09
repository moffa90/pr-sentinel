package web

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/moffa90/pr-sentinel/internal/activity"
	"github.com/moffa90/pr-sentinel/internal/config"
	"github.com/moffa90/pr-sentinel/internal/daemon"
	"github.com/moffa90/pr-sentinel/internal/state"
)

func testSources(t *testing.T, health daemon.HealthStatus, healthErr error) Sources {
	t.Helper()
	store, err := state.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	cfg := config.DefaultConfig()
	cfg.MaxReviewsPerDay = 200
	cfg.Repos = []config.RepoConfig{
		{Name: "o/r", Mode: config.ModeLive, AutoMerge: config.AutoMergeConfig{Enabled: true, Strategy: "squash"}},
	}
	return Sources{
		Store:  store,
		Config: func() config.Config { return cfg },
		Health: func() (daemon.HealthStatus, error) { return health, healthErr },
	}
}

func get(t *testing.T, h http.Handler, path, host string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = host
	req.RemoteAddr = "127.0.0.1:50000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestStatusPage_ShowsDataAndEscapesIt(t *testing.T) {
	now := time.Now().UTC()
	since := now.Add(-time.Hour)
	src := testSources(t, daemon.HealthStatus{
		LastPoll: now, CycleCount: 4, PID: 42, ScheduleActive: true,
		ClaudeAuthError: "claude CLI is not logged in", ClaudeAuthErrorSince: &since,
	}, nil)

	day := now.Format("2006-01-02")
	if err := src.Store.IncrementDailyCount(day); err != nil {
		t.Fatal(err)
	}
	if err := src.Store.RecordReview(state.ReviewRecord{
		Repo: "o/r", PRNumber: 7, PRTitle: `<script>alert(1)</script>`, PRAuthor: "dev",
		ReviewOutput: `{"verdict":"approve","summary":"ok","findings":[]}`, FindingsSummary: "No issues found",
		Mode: "live", Posted: true, CostUSD: 1.5, Models: "claude-opus-5-5",
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < daemon.MaxAttemptsPerHead; i++ {
		if err := src.Store.BeginAttempt("o/r", 8, "abcdef1234"); err != nil {
			t.Fatal(err)
		}
	}
	if err := src.Store.FinishAttempt("o/r", 8, "abcdef1234", false, "claude exited with error: boom"); err != nil {
		t.Fatal(err)
	}

	rec := get(t, NewHandler(src), "/", "127.0.0.1:8787")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Claude CLI is not logged in",
		"https://github.com/o/r/pull/7",
		"o/r#8", "parked", "abcdef1", "claude exited with error: boom",
		"approved", "1 <small>/ 200", "✕ Claude login needed", "Auto-merge: squash",
		"&lt;script&gt;",
		"squash",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Error("PR title was not escaped")
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("CSP = %q", csp)
	}
}

func TestStatusAPI_JSON(t *testing.T) {
	src := testSources(t, daemon.HealthStatus{}, errors.New("no health file"))

	rec := get(t, NewHandler(src), "/api/status", "localhost:8787")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var st Status
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decoding: %v\n%s", err, rec.Body)
	}
	if st.Daemon.Known || len(st.Problems) != 1 || !strings.Contains(st.Problems[0], "no health file") {
		t.Errorf("daemon=%+v problems=%v, want unknown daemon and one problem", st.Daemon, st.Problems)
	}
	if len(st.Repos) != 1 || st.Today.Limit != 200 {
		t.Errorf("repos=%+v today=%+v", st.Repos, st.Today)
	}
}

func TestStatusPage_StaleDaemon(t *testing.T) {
	src := testSources(t, daemon.HealthStatus{LastPoll: time.Now().Add(-24 * time.Hour)}, nil)
	st := Collect(src)
	if !st.Daemon.Stale {
		t.Error("a daemon that last polled a day ago should be stale")
	}
}

func TestHandler_RefusesForeignHostsAndMethods(t *testing.T) {
	h := NewHandler(testSources(t, daemon.HealthStatus{}, nil))

	for _, host := range []string{"evil.example:8787", "192.168.1.5:8787", "attacker.localhost.example"} {
		if rec := get(t, h, "/", host); rec.Code != http.StatusForbidden {
			t.Errorf("Host %q: status = %d, want 403", host, rec.Code)
		}
	}
	for _, host := range []string{"127.0.0.1:8787", "localhost", "[::1]:8787"} {
		if rec := get(t, h, "/", host); rec.Code != http.StatusOK {
			t.Errorf("Host %q: status = %d, want 200", host, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Host = "127.0.0.1"
	req.RemoteAddr = "127.0.0.1:50000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: status = %d, want 405", rec.Code)
	}
	if rec := get(t, h, "/nope", "127.0.0.1"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown path: status = %d, want 404", rec.Code)
	}
}

func TestServe_StopsOnCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, addr, NewHandler(testSources(t, daemon.HealthStatus{}, nil))) }()

	var resp *http.Response
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err = http.Get("http://" + addr + "/api/status")
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("server never answered: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve returned %v after cancel, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
}

func TestServe_ListenErrorIsReturned(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	if err := Serve(context.Background(), ln.Addr().String(), http.NotFoundHandler()); err == nil {
		t.Error("expected an error when the port is taken")
	}
}

func TestLivePartialAndScript(t *testing.T) {
	src := testSources(t, daemon.HealthStatus{LastPoll: time.Now()}, nil)
	tr := activity.New(10)
	src.Activity = tr
	tr.CycleStarted()
	tr.Queued(2)
	tr.ReviewStarted(activity.Run{Repo: "o/r", PRNumber: 5, Title: "<b>live</b>", Kind: "follow-up"})
	tr.Add(activity.LevelOK, "o/r", 4, "posted review: comment")
	h := NewHandler(src)

	rec := get(t, h, "/partial", "127.0.0.1:8787")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Reviewing 1 PR", "2 queued", "o/r#5", "&lt;b&gt;live&lt;/b&gt;", "data-since=", "posted review: comment", "Recent reviews"} {
		if !strings.Contains(body, want) {
			t.Errorf("partial is missing %q", want)
		}
	}
	if strings.Contains(body, "<html") {
		t.Error("partial should be a fragment, not a full page")
	}

	page := get(t, h, "/", "127.0.0.1:8787")
	if !strings.Contains(page.Body.String(), `<script src="/static/live.js"`) || !strings.Contains(page.Body.String(), `id="live-root"`) {
		t.Error("page does not load the live script")
	}
	if csp := page.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe-eval") {
		t.Errorf("CSP = %q", csp)
	}

	js := get(t, h, "/static/live.js", "127.0.0.1:8787")
	if js.Code != http.StatusOK || !strings.HasPrefix(js.Header().Get("Content-Type"), "text/javascript") || !strings.Contains(js.Body.String(), "/partial") {
		t.Errorf("live.js: status=%d type=%q", js.Code, js.Header().Get("Content-Type"))
	}

	tr.ReviewEnded("o/r", 5)
	tr.CycleFinished("1 reviewed")
	tr.NextPollAt(time.Now().Add(5 * time.Minute))
	if body := get(t, h, "/partial", "127.0.0.1:8787").Body.String(); !strings.Contains(body, "Idle") || !strings.Contains(body, "data-until=") {
		t.Error("idle state not shown after the cycle finished")
	}
}

func TestNoLiveSectionWithoutTracker(t *testing.T) {
	src := testSources(t, daemon.HealthStatus{}, nil)
	if body := get(t, NewHandler(src), "/partial", "localhost").Body.String(); strings.Contains(body, "Live feed") {
		t.Error("live section shown without an activity tracker")
	}
}

func post(t *testing.T, h http.Handler, path string, form url.Values, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:50000"
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

var htmxSameOrigin = map[string]string{"HX-Request": "true", "Sec-Fetch-Site": "same-origin", "Origin": "http://127.0.0.1:8787"}

func TestActionPoll(t *testing.T) {
	src := testSources(t, daemon.HealthStatus{}, nil)
	src.Activity = activity.New(10)
	requests := 0
	src.RequestPoll = func() bool { requests++; return true }
	h := NewHandler(src)

	if rec := post(t, h, "/actions/poll", nil, htmxSameOrigin); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Poll requested") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	if requests != 1 {
		t.Errorf("RequestPoll called %d times, want 1", requests)
	}

	for name, hdr := range map[string]map[string]string{
		"no HX-Request":  {"Sec-Fetch-Site": "same-origin"},
		"cross-site":     {"HX-Request": "true", "Sec-Fetch-Site": "cross-site"},
		"foreign origin": {"HX-Request": "true", "Origin": "http://evil.example"},
	} {
		if rec := post(t, h, "/actions/poll", nil, hdr); rec.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403", name, rec.Code)
		}
	}
	if requests != 1 {
		t.Errorf("refused requests still triggered a poll (%d calls)", requests)
	}

	src.RequestPoll = nil
	if rec := post(t, NewHandler(src), "/actions/poll", nil, htmxSameOrigin); rec.Code != http.StatusConflict {
		t.Errorf("without a daemon: status = %d, want 409", rec.Code)
	}
}

func TestActionRetryClearsParkedAttempt(t *testing.T) {
	src := testSources(t, daemon.HealthStatus{}, nil)
	h := NewHandler(src)
	for i := 0; i < daemon.MaxAttemptsPerHead; i++ {
		if err := src.Store.BeginAttempt("o/r", 9, "abc"); err != nil {
			t.Fatal(err)
		}
	}
	if err := src.Store.FinishAttempt("o/r", 9, "abc", false, "boom"); err != nil {
		t.Fatal(err)
	}
	if body := get(t, h, "/partial", "127.0.0.1").Body.String(); !strings.Contains(body, "Unpark") {
		t.Fatal("parked PR has no Unpark button")
	}

	form := url.Values{"repo": {"o/r"}, "pr": {"9"}, "head": {"abc"}}
	if rec := post(t, h, "/actions/retry", form, map[string]string{"Sec-Fetch-Site": "same-origin"}); rec.Code != http.StatusForbidden {
		t.Errorf("without HX-Request: status = %d, want 403", rec.Code)
	}
	rec := post(t, h, "/actions/retry", form, htmxSameOrigin)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	if _, found, _ := src.Store.GetAttempt("o/r", 9, "abc"); found {
		t.Error("attempt record still present after unpark")
	}
	if strings.Contains(rec.Body.String(), "Unpark") {
		t.Error("the refreshed content still lists the PR")
	}

	for _, bad := range []url.Values{
		{"repo": {"other/repo"}, "pr": {"9"}, "head": {"abc"}},
		{"repo": {"o/r"}, "pr": {"x"}, "head": {"abc"}},
		{"repo": {"o/r"}, "pr": {"9"}},
	} {
		if rec := post(t, h, "/actions/retry", bad, htmxSameOrigin); rec.Code != http.StatusBadRequest {
			t.Errorf("%v: status = %d, want 400", bad, rec.Code)
		}
	}
}

func TestPageStateAndRepoColumns(t *testing.T) {
	src := testSources(t, daemon.HealthStatus{LastPoll: time.Now()}, nil)
	cfg := src.Config()
	cfg.Repos = append(cfg.Repos, config.RepoConfig{Name: "o/busy", Mode: config.ModeLive, AutoMerge: config.AutoMergeConfig{Enabled: true, Strategy: "squash"}, Issues: config.IssuesConfig{Enabled: true}})
	src.Config = func() config.Config { return cfg }
	if err := src.Store.RecordReview(state.ReviewRecord{Repo: "o/busy", PRNumber: 1, Mode: "live", ReviewOutput: `{"verdict":"comment"}`, ReviewedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	tr := activity.New(10)
	src.Activity = tr

	st := Collect(src)
	if st.Repos[0].Name != "o/busy" || st.Repos[0].LastReviewed.IsZero() {
		t.Errorf("repos = %+v, want the reviewed repo first with a last-review time", st.Repos)
	}
	if st.RepoColumns.Mode || st.RepoColumns.AutoMerge || !st.RepoColumns.Issues {
		t.Errorf("columns = %+v, want only Issues to differ", st.RepoColumns)
	}
	if st.State.Kind != "idle" {
		t.Errorf("state = %+v, want idle", st.State)
	}

	tr.CycleStarted()
	tr.ReviewStarted(activity.Run{Repo: "o/busy", PRNumber: 2, Kind: "review"})
	if st := Collect(src); st.State.Kind != "busy" || !strings.Contains(st.State.Title, "Reviewing 1") {
		t.Errorf("state = %+v, want busy", st.State)
	}
	if err := src.Store.BeginAttempt("o/busy", 3, "h"); err != nil {
		t.Fatal(err)
	}
	if err := src.Store.FinishAttempt("o/busy", 3, "h", false, "x"); err != nil {
		t.Fatal(err)
	}
	tr.ReviewEnded("o/busy", 2)
	tr.CycleFinished("")
	if st := Collect(src); st.State.Kind != "warn" || !strings.Contains(st.State.Title, "1 need attention") {
		t.Errorf("state = %+v, want warn", st.State)
	}

	body := get(t, NewHandler(src), "/", "127.0.0.1").Body.String()
	if !strings.Contains(body, "<title>⚠ 1 need attention · pr-sentinel</title>") {
		t.Error("initial tab title does not reflect the state")
	}
}

func TestTodayLevel(t *testing.T) {
	for _, tt := range []struct {
		runs, limit int
		want        string
	}{{10, 200, "ok"}, {160, 200, "warn"}, {200, 200, "bad"}, {0, 0, "ok"}} {
		if got := (TodayStatus{Runs: tt.runs, Limit: tt.limit}).Level(); got != tt.want {
			t.Errorf("%d/%d: level = %q, want %q", tt.runs, tt.limit, got, tt.want)
		}
	}
	if got := (TodayStatus{Date: "2026-12-01"}).ResetsAt(); !got.Equal(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("ResetsAt = %v", got)
	}
}

func TestDaemonCardListsLastCycleFailures(t *testing.T) {
	src := testSources(t, daemon.HealthStatus{
		LastPoll: time.Now(), LastErrors: 1,
		LastFailures: []daemon.CycleFailure{{Repo: "o/r", PRNumber: 7, Stage: "Publishing", Message: "post review failed: <HTTP 422>"}},
	}, nil)
	body := get(t, NewHandler(src), "/partial", "127.0.0.1").Body.String()
	for _, want := range []string{"1 error in the last cycle", "Show what failed", "Publishing", "o/r#7", "post review failed: &lt;HTTP 422&gt;"} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
}

func TestUsageLimitBanner(t *testing.T) {
	since := time.Now().Add(-time.Hour)
	src := testSources(t, daemon.HealthStatus{LastPoll: time.Now(), ClaudeLimitError: "claude usage limit reached: You've hit your 5-hour limit", ClaudeLimitErrorSince: &since}, nil)
	st := Collect(src)
	if st.State.Kind != "warn" || !strings.Contains(st.State.Title, "Usage limit") {
		t.Errorf("state = %+v", st.State)
	}
	body := get(t, NewHandler(src), "/", "127.0.0.1").Body.String()
	for _, want := range []string{"Claude usage limit reached. Reviews are paused", "resume by themselves", "❚❚ Usage limit reached"} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
}

func TestUsageLimitBannerEndsAtResetTime(t *testing.T) {
	since := time.Now().Add(-time.Hour)
	soon, passed := time.Now().Add(time.Hour), time.Now().Add(-time.Minute)

	src := testSources(t, daemon.HealthStatus{LastPoll: time.Now(), ClaudeLimitError: "limit", ClaudeLimitErrorSince: &since, ClaudeLimitResetsAt: &soon}, nil)
	body := get(t, NewHandler(src), "/", "127.0.0.1").Body.String()
	if !strings.Contains(body, "and resume at "+clock(soon)) {
		t.Error("banner should say when reviews resume")
	}

	src = testSources(t, daemon.HealthStatus{LastPoll: time.Now(), ClaudeLimitError: "limit", ClaudeLimitErrorSince: &since, ClaudeLimitResetsAt: &passed}, nil)
	if st := Collect(src); st.Limit.Error != "" || st.State.Kind == "warn" {
		t.Errorf("limit = %+v, state = %+v; want no warning once the reset time passed", st.Limit, st.State)
	}
}
