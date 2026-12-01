package reviewer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeClaudeEnv switches this test binary into stub-claude mode. TestMain
// checks it before running any test, so RunReview can exec os.Args[0] and get
// a predictable `claude` back without a network call, an API key, or a bill.
const fakeClaudeEnv = "PR_SENTINEL_FAKE_CLAUDE"

const fakeEnvelope = `{"type":"result","subtype":"success","is_error":false,` +
	`"result":"ignored when structured_output is present",` +
	`"structured_output":{"verdict":"approve","summary":"Looks fine.","findings":[]},` +
	`"total_cost_usd":0.0123,"modelUsage":{"claude-opus-5-5":{}}}`

const loggedOutEnvelope = `{"type":"result","subtype":"success","is_error":true,` +
	`"result":"Not logged in · Please run /login","total_cost_usd":0,"terminal_reason":"api_error"}`

func TestMain(m *testing.M) {
	switch os.Getenv(fakeClaudeEnv) {
	case "":
		os.Exit(m.Run())
	case "ok":
		fmt.Println(fakeEnvelope)
	case "slow":
		// Longer than any timeout a test sets, so the deadline always wins.
		time.Sleep(time.Minute)
	case "fail":
		fmt.Fprintln(os.Stderr, "Invalid API key - not authenticated")
		os.Exit(1)
	case "logged-out":
		// What the real CLI prints with --output-format json when it has no
		// credentials: the reason is on stdout, stderr is empty.
		fmt.Println(loggedOutEnvelope)
		os.Exit(1)
	case "spent-limit":
		// A 429 partway through a run that already spent tokens.
		fmt.Println(`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"You've hit your 5-hour limit · resets 2:30pm","total_cost_usd":0.42,"modelUsage":{"claude-opus-5-5":{}}}`)
		os.Exit(1)
	case "crash":
		fmt.Println(`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"boom"}`)
		os.Exit(1)
	case "error-exit-zero":
		fmt.Println(`{"type":"result","subtype":"success","is_error":true,"result":"API Error: overloaded"}`)
	default:
		fmt.Fprintln(os.Stderr, "unknown fake claude mode")
		os.Exit(2)
	}
	os.Exit(0)
}

// useFakeClaude points RunReview at this test binary in the given stub mode
// for the duration of the test.
func useFakeClaude(t *testing.T, mode string) {
	t.Helper()
	original := claudeBinary
	claudeBinary = os.Args[0]
	t.Cleanup(func() { claudeBinary = original })
	t.Setenv(fakeClaudeEnv, mode)
}

// waitForGoroutines fails if the goroutine count has not fallen back to want.
// RunReview cancels its heartbeat after cmd.Run returns, so the goroutine may
// still be winding down for an instant; a single sample would be racy.
func waitForGoroutines(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := runtime.NumGoroutine()
		if got <= want {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("goroutines did not settle: %d running, %d before the review", got, want)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDefaultTimeout(t *testing.T) {
	expected := 5 * time.Minute
	if DefaultTimeout != expected {
		t.Errorf("DefaultTimeout = %v, want %v", DefaultTimeout, expected)
	}
}

func TestBuildReviewPrompt(t *testing.T) {
	p := ReviewParams{
		Repo:     "owner/repo",
		PRNumber: 42,
		PRTitle:  "Add feature X",
		PRAuthor: "johndoe",
		Files:    3,
		Adds:     10,
		Dels:     5,
	}

	result := BuildReviewPrompt(p)

	checks := []struct {
		name     string
		contains string
	}{
		{"PR reference", "owner/repo#42"},
		{"title", "Add feature X"},
		{"author", "@johndoe"},
		{"files stat", "3 files changed"},
		{"additions stat", "10 additions"},
		{"deletions stat", "5 deletions"},
		{"severity HIGH", "HIGH"},
		{"severity MEDIUM", "MEDIUM"},
		{"severity LOW", "LOW"},
		{"verdict instruction", "verdict"},
		{"gh pr diff command", "gh pr diff"},
	}

	for _, c := range checks {
		t.Run(c.name, func(t *testing.T) {
			if !strings.Contains(result, c.contains) {
				t.Errorf("prompt missing %q", c.contains)
			}
		})
	}
}

func TestBuildClaudeArgs_BothInstructions(t *testing.T) {
	args := BuildClaudeArgs("review this", "global rules", "repo rules")

	if args[0] != "-p" || args[1] != "review this" {
		t.Errorf("expected -p flag with prompt, got %v", args[:2])
	}

	hasOutputFormat := false
	hasJSONSchema := false
	hasAllowedTools := false
	appendCount := 0
	for i, a := range args {
		if a == "--output-format" && i+1 < len(args) && args[i+1] == "json" {
			hasOutputFormat = true
		}
		if a == "--json-schema" {
			hasJSONSchema = true
		}
		if a == "--allowedTools" {
			hasAllowedTools = true
		}
		if a == "--append-system-prompt" {
			appendCount++
		}
	}

	if !hasOutputFormat {
		t.Error("expected --output-format json flag")
	}
	if !hasJSONSchema {
		t.Error("expected --json-schema flag")
	}
	if !hasAllowedTools {
		t.Error("expected --allowedTools flag")
	}
	if appendCount != 2 {
		t.Errorf("expected 2 --append-system-prompt flags, got %d", appendCount)
	}
}

func TestRunReview_CompletesWithoutLeak(t *testing.T) {
	useFakeClaude(t, "ok")
	before := runtime.NumGoroutine()

	result := RunReview(context.Background(), t.TempDir(), "review this", "", "", 30*time.Second)

	if result.Error != nil {
		t.Fatalf("unexpected error: %v", result.Error)
	}
	if result.Duration <= 0 {
		t.Error("duration should be positive")
	}
	if result.Review == nil {
		t.Fatalf("envelope was not parsed, raw output: %q", result.Output)
	}
	if result.Review.Verdict != VerdictApprove {
		t.Errorf("verdict = %q, want %q", result.Review.Verdict, VerdictApprove)
	}
	if result.CostUSD != 0.0123 {
		t.Errorf("CostUSD = %v, want 0.0123", result.CostUSD)
	}

	waitForGoroutines(t, before)
}

func TestRunReview_TimeoutIsReportedAndLeavesNothingRunning(t *testing.T) {
	useFakeClaude(t, "slow")
	before := runtime.NumGoroutine()

	result := RunReview(context.Background(), t.TempDir(), "review this", "", "", 200*time.Millisecond)

	if result.Error == nil {
		t.Fatal("expected a timeout error, got none")
	}
	if !strings.Contains(result.Error.Error(), "timed out") {
		t.Errorf("error = %q, want it to say the review timed out", result.Error)
	}

	waitForGoroutines(t, before)
}

func TestRunReview_NonZeroExitCarriesStderr(t *testing.T) {
	useFakeClaude(t, "fail")

	result := RunReview(context.Background(), t.TempDir(), "review this", "", "", 30*time.Second)

	if result.Error == nil {
		t.Fatal("expected an error from a failing claude, got none")
	}
	if !strings.Contains(result.Error.Error(), "not authenticated") {
		t.Errorf("error = %q, want it to carry claude's stderr", result.Error)
	}
}

func TestBuildClaudeArgs_EmptyInstructions(t *testing.T) {
	args := BuildClaudeArgs("review this", "", "")

	// Should have: -p, prompt, --output-format, json, --json-schema, <schema>, --allowedTools, <tools>
	if len(args) != 8 {
		t.Errorf("expected 8 args, got %d: %v", len(args), args)
	}

	for _, a := range args {
		if a == "--append-system-prompt" {
			t.Error("unexpected --append-system-prompt flag with empty instructions")
		}
	}
}

func TestBuildFollowUpPrompt(t *testing.T) {
	p := FollowUpParams{
		Repo:           "owner/repo",
		PRNumber:       51,
		PRTitle:        "fix: update auth",
		PRAuthor:       "bob",
		Files:          3,
		Adds:           10,
		Dels:           5,
		PreviousReview: "HIGH: Missing error handling in auth.go:42",
		NewCommitCount: 2,
	}

	result := BuildFollowUpPrompt(p)

	checks := []struct {
		name     string
		contains string
	}{
		{"PR reference", "owner/repo#51"},
		{"title", "fix: update auth"},
		{"author", "@bob"},
		{"follow-up label", "Follow-up review"},
		{"previous review", "Missing error handling"},
		{"new commit count", "2 new commit"},
		{"gh pr diff command", "gh pr diff"},
		{"addresses instruction", "whether the current changes address"},
	}

	for _, c := range checks {
		t.Run(c.name, func(t *testing.T) {
			if !strings.Contains(result, c.contains) {
				t.Errorf("prompt missing %q", c.contains)
			}
		})
	}
}

func TestParseCLIOutput_StructuredOutput(t *testing.T) {
	input := `{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"verdict":"comment","summary":"Minor issues found","findings":[{"severity":"LOW","file":"main.go","line":10,"message":"unused import"}]},"total_cost_usd":0.05}`

	parsed, err := ParseCLIOutput(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.Review == nil {
		t.Fatal("expected non-nil review")
	}
	if parsed.Review.Verdict != VerdictComment {
		t.Errorf("verdict = %q, want %q", parsed.Review.Verdict, VerdictComment)
	}
	if parsed.Review.Summary != "Minor issues found" {
		t.Errorf("summary = %q", parsed.Review.Summary)
	}
	if len(parsed.Review.Findings) != 1 {
		t.Fatalf("expected 1 finding, got %d", len(parsed.Review.Findings))
	}
	if parsed.CostUSD != 0.05 {
		t.Errorf("CostUSD = %f, want 0.05", parsed.CostUSD)
	}
	if parsed.Raw == "" {
		t.Error("raw should not be empty")
	}
}

func TestParseCLIOutput_FallbackResultField(t *testing.T) {
	input := `{"type":"result","subtype":"success","is_error":false,"result":"{\"verdict\":\"approve\",\"summary\":\"Looks good\",\"findings\":[]}","total_cost_usd":0.12}`

	parsed, err := ParseCLIOutput(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.Review == nil {
		t.Fatal("expected non-nil review")
	}
	if parsed.Review.Verdict != VerdictApprove {
		t.Errorf("verdict = %q, want %q", parsed.Review.Verdict, VerdictApprove)
	}
	if parsed.CostUSD != 0.12 {
		t.Errorf("CostUSD = %f, want 0.12", parsed.CostUSD)
	}
}

func TestParseCLIOutput_NotJSON(t *testing.T) {
	parsed, err := ParseCLIOutput("just some text")
	if err == nil {
		t.Error("expected error for non-JSON input")
	}
	if parsed.Review != nil {
		t.Error("expected nil review")
	}
	if parsed.Raw != "just some text" {
		t.Errorf("raw = %q, want original text", parsed.Raw)
	}
}

func TestParseCLIOutput_EnvelopeError(t *testing.T) {
	input := `{"type":"result","subtype":"error","is_error":true,"result":"something went wrong","total_cost_usd":0}`

	parsed, err := ParseCLIOutput(input)
	if err == nil {
		t.Error("expected error for error envelope")
	}
	if parsed.Review != nil {
		t.Error("expected nil review on error")
	}
}

func TestStructuredReview_FindingsSummary(t *testing.T) {
	r := StructuredReview{
		Findings: []Finding{
			{Severity: "HIGH", File: "a.go", Message: "bad"},
			{Severity: "HIGH", File: "b.go", Message: "bad"},
			{Severity: "LOW", File: "c.go", Message: "minor"},
		},
	}
	got := r.FindingsSummary()
	if got != "2 HIGH, 1 LOW" {
		t.Errorf("FindingsSummary = %q", got)
	}
}

func TestStructuredReview_FindingsSummary_Empty(t *testing.T) {
	r := StructuredReview{}
	got := r.FindingsSummary()
	if got != "No issues found" {
		t.Errorf("FindingsSummary = %q", got)
	}
}

func TestStructuredReview_FormatMarkdown(t *testing.T) {
	r := StructuredReview{
		Verdict: VerdictRequestChanges,
		Summary: "Two issues need fixing",
		Findings: []Finding{
			{Severity: "HIGH", File: "auth.go", Line: 42, Message: "Missing nil check"},
			{Severity: "LOW", File: "util.go", Message: "Consider renaming"},
		},
	}
	md := r.FormatMarkdown()

	checks := []string{
		"Changes Requested",
		"Two issues need fixing",
		"HIGH",
		"`auth.go:42`",
		"Missing nil check",
		"LOW",
		"`util.go`",
	}
	for _, c := range checks {
		if !strings.Contains(md, c) {
			t.Errorf("markdown missing %q", c)
		}
	}
}

func argValue(args []string, flag string) (string, bool) {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

func TestBuildClaudeArgsWithModel(t *testing.T) {
	tests := []struct {
		name         string
		m            ModelOptions
		wantModel    string
		wantFallback string
	}{
		{"none", ModelOptions{}, "", ""},
		{"model only", ModelOptions{Model: "opus"}, "opus", ""},
		{"model and fallback", ModelOptions{Model: "opus", FallbackModel: "sonnet"}, "opus", "sonnet"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := BuildClaudeArgsWithModel("p", "", "", tt.m)
			got, ok := argValue(args, "--model")
			if ok != (tt.wantModel != "") || got != tt.wantModel {
				t.Errorf("--model = %q (present=%v), want %q", got, ok, tt.wantModel)
			}
			got, ok = argValue(args, "--fallback-model")
			if ok != (tt.wantFallback != "") || got != tt.wantFallback {
				t.Errorf("--fallback-model = %q (present=%v), want %q", got, ok, tt.wantFallback)
			}
		})
	}

	// BuildClaudeArgs keeps the CLI default model.
	if _, ok := argValue(BuildClaudeArgs("p", "", ""), "--model"); ok {
		t.Error("BuildClaudeArgs should not pass --model")
	}
}

func TestModelMatches(t *testing.T) {
	tests := []struct {
		requested string
		used      []string
		want      bool
	}{
		{"opus", []string{"claude-opus-5-5"}, true},
		{"opus", []string{"claude-haiku-4-5-20251001", "claude-opus-5-5"}, true},
		{"opus", []string{"claude-sonnet-5"}, false},
		{"sonnet", []string{"claude-sonnet-5"}, true},
		{"claude-opus-5-5", []string{"claude-opus-5-5[1m]"}, true},
		{"claude-opus-5-5", []string{"claude-opus-4-7"}, false},
		{"OPUS", []string{"claude-opus-5-5"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.requested+"/"+strings.Join(tt.used, ","), func(t *testing.T) {
			if got := ModelMatches(tt.requested, tt.used); got != tt.want {
				t.Errorf("ModelMatches(%q, %v) = %v, want %v", tt.requested, tt.used, got, tt.want)
			}
		})
	}
}

func TestParseCLIOutput_Models(t *testing.T) {
	data := `{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"verdict":"approve","summary":"ok","findings":[]},"total_cost_usd":0.1,"modelUsage":{"claude-opus-5-5":{"inputTokens":10},"claude-haiku-4-5-20251001":{"inputTokens":1}}}`
	res, err := ParseCLIOutput(data)
	if err != nil {
		t.Fatalf("ParseCLIOutput: %v", err)
	}
	want := []string{"claude-haiku-4-5-20251001", "claude-opus-5-5"}
	if strings.Join(res.Models, ",") != strings.Join(want, ",") {
		t.Errorf("Models = %v, want %v", res.Models, want)
	}

	noUsage, _ := ParseCLIOutput(`{"type":"result","structured_output":{"verdict":"approve","summary":"ok","findings":[]}}`)
	if len(noUsage.Models) != 0 {
		t.Errorf("Models without modelUsage = %v, want empty", noUsage.Models)
	}
}

func TestNeutralizeMentions(t *testing.T) {
	tests := []struct{ in, want string }{
		{"ping @bob now", "ping @\u200bbob now"},
		{"see #12", "see #\u200b12"},
		{"@alice at start", "@\u200balice at start"},
		{"email a@b.com stays", "email a@b.com stays"},
		{"url https://x.io/a#frag stays", "url https://x.io/a#frag stays"},
		{"owner/repo#3", "owner/repo#3"},
		{"no mentions", "no mentions"},
	}
	for _, tt := range tests {
		if got := NeutralizeMentions(tt.in); got != tt.want {
			t.Errorf("NeutralizeMentions(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestBuildFollowUpPrompt_ManualRereview(t *testing.T) {
	prompt := BuildFollowUpPrompt(FollowUpParams{Repo: "o/r", PRNumber: 1, PreviousReview: "prev"})
	if !strings.Contains(prompt, "manual re-review requested") {
		t.Errorf("prompt missing manual re-review note:\n%s", prompt)
	}
	if strings.Contains(prompt, "has pushed new commits") {
		t.Errorf("manual prompt should not claim new commits:\n%s", prompt)
	}
}

func TestBuildFollowUpPrompt_OIDs(t *testing.T) {
	rewritten := BuildFollowUpPrompt(FollowUpParams{Repo: "o/r", PRNumber: 1, HeadOID: "bbb", PreviousHeadOID: "aaa", Rewritten: true})
	for _, want := range []string{"no longer in the PR's recent history", "Head commit: bbb", "written against: aaa", "full current diff"} {
		if !strings.Contains(rewritten, want) {
			t.Errorf("rewritten prompt missing %q:\n%s", want, rewritten)
		}
	}
	if strings.Contains(rewritten, "manual re-review") {
		t.Error("rewritten prompt must not say manual re-review")
	}

	pushed := BuildFollowUpPrompt(FollowUpParams{Repo: "o/r", PRNumber: 1, NewCommitCount: 2, HeadOID: "ccc"})
	if !strings.Contains(pushed, "2 new commit(s)") || !strings.Contains(pushed, "Head commit: ccc") {
		t.Errorf("pushed prompt:\n%s", pushed)
	}

	initial := BuildReviewPrompt(ReviewParams{Repo: "o/r", PRNumber: 1, HeadOID: "ddd"})
	if !strings.Contains(initial, "Head commit: ddd") {
		t.Errorf("review prompt missing head:\n%s", initial)
	}
}

// The daemon tells a shutdown apart from a real failure with
// errors.Is(err, context.Canceled), so the cancelled error must wrap it.
func TestRunReview_CancelledWrapsContextCanceled(t *testing.T) {
	useFakeClaude(t, "slow")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)

	rr := RunReview(ctx, t.TempDir(), "p", "", "", time.Minute)
	if !errors.Is(rr.Error, context.Canceled) {
		t.Fatalf("error = %v, want it to wrap context.Canceled", rr.Error)
	}
}

func TestRunReview_LoggedOutIsErrNotLoggedIn(t *testing.T) {
	useFakeClaude(t, "logged-out")

	rr := RunReview(context.Background(), t.TempDir(), "p", "", "", 30*time.Second)
	if !errors.Is(rr.Error, ErrNotLoggedIn) {
		t.Fatalf("error = %v, want it to wrap ErrNotLoggedIn", rr.Error)
	}
	if !strings.Contains(rr.Error.Error(), "Not logged in") {
		t.Errorf("error = %q, want it to carry the CLI's message from stdout", rr.Error)
	}
}

func TestRunReview_NonZeroExitCarriesStdoutError(t *testing.T) {
	useFakeClaude(t, "crash")

	rr := RunReview(context.Background(), t.TempDir(), "p", "", "", 30*time.Second)
	if rr.Error == nil || !strings.Contains(rr.Error.Error(), "boom") {
		t.Fatalf("error = %v, want it to carry the CLI's message from stdout", rr.Error)
	}
	if errors.Is(rr.Error, ErrNotLoggedIn) {
		t.Errorf("a non-auth failure must not be ErrNotLoggedIn: %v", rr.Error)
	}
}

// A run the CLI flags as failed is an error even when it exits 0: its result
// is an error message, and publishing it as a review would be wrong.
func TestRunReview_IsErrorWithExitZeroIsAnError(t *testing.T) {
	useFakeClaude(t, "error-exit-zero")

	rr := RunReview(context.Background(), t.TempDir(), "p", "", "", 30*time.Second)
	if rr.Error == nil || !strings.Contains(rr.Error.Error(), "overloaded") {
		t.Fatalf("error = %v, want the CLI's error", rr.Error)
	}
	if rr.Review != nil {
		t.Error("a failed run must not produce a review")
	}
}

func TestIsAuthMessage(t *testing.T) {
	tests := []struct {
		msg  string
		want bool
	}{
		{"Not logged in · Please run /login", true},
		{"Invalid API key · Please run /login", true},
		{"OAuth token has expired. Please obtain a new token or refresh your existing token.", true},
		{`API Error: 401 {"type":"error","error":{"type":"authentication_error"}}`, true},
		{"API Error: 529 overloaded", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := IsAuthMessage(tt.msg); got != tt.want {
			t.Errorf("IsAuthMessage(%q) = %v, want %v", tt.msg, got, tt.want)
		}
	}
}

func TestIsUsageLimitMessage(t *testing.T) {
	for msg, want := range map[string]bool{
		"You've hit your 5-hour limit · resets 2:30pm (America/New_York)":     true,
		`API Error: 429 {"type":"error","error":{"type":"rate_limit_error"}}`: false,
		"Claude AI usage limit reached|1764612000":                            true,
		"Context limit reached · /compact or /clear to continue":              false,
		"Prompt is too long":                false,
		"Not logged in · Please run /login": false,
		"failed review: the limit of 3 retries was used up in a test, not the API": false,
	} {
		if got := IsUsageLimitMessage(msg); got != want {
			t.Errorf("IsUsageLimitMessage(%q) = %v, want %v", msg, got, want)
		}
	}
}

func TestCliErrorWrapsUsageLimit(t *testing.T) {
	err := cliError("exit status 1: You've hit your 5-hour limit", "You've hit your 5-hour limit · resets 2:30pm", "", false)
	if !errors.Is(err, ErrUsageLimit) || !Blocked(err) || errors.Is(err, ErrNotLoggedIn) {
		t.Errorf("err = %v, want ErrUsageLimit only", err)
	}
	if Blocked(errors.New("review timed out")) {
		t.Error("a timeout is not a refusal")
	}
}

// A run that spent money is a real attempt even if its message reads like a
// refusal: it must stay in the budget and count toward parking.
func TestCliErrorSpentRunIsNotARefusal(t *testing.T) {
	for _, msg := range []string{"You've hit your 5-hour limit · resets 2:30pm", "Not logged in · Please run /login"} {
		if err := cliError("exit status 1: "+msg, msg, "", true); Blocked(err) {
			t.Errorf("%q with spend: err = %v, want a plain failure", msg, err)
		}
	}
}

func TestRunReview_SpentFailureKeepsCost(t *testing.T) {
	useFakeClaude(t, "spent-limit")
	rr := RunReview(context.Background(), t.TempDir(), "p", "", "", 30*time.Second)
	if rr.Error == nil || Blocked(rr.Error) {
		t.Fatalf("error = %v, want a plain failure", rr.Error)
	}
	if rr.CostUSD != 0.42 || len(rr.Models) != 1 {
		t.Errorf("cost=%v models=%v, want the envelope's spend", rr.CostUSD, rr.Models)
	}
}
