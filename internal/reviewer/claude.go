package reviewer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"time"
)

const DefaultTimeout = 5 * time.Minute

// claudeBinary is the CLI that RunReview executes. It is a variable, not a
// constant, so tests can point it at a stub: every call here spawns a real
// model run, and a test suite that bills money and needs an authenticated
// CLI is a test suite that gets skipped.
var claudeBinary = "claude"

type ReviewParams struct {
	Repo     string
	PRNumber int64
	PRTitle  string
	PRAuthor string
	Files    int
	Adds     int
	Dels     int
	HeadOID  string // head commit the review is pinned to; omitted from the prompt when ""
}

type ReviewResult struct {
	Output   string            // raw result text from Claude
	Review   *StructuredReview // parsed structured review (nil if parsing failed)
	Duration time.Duration
	CostUSD  float64  // from Claude CLI envelope
	Models   []string // model IDs reported in the CLI envelope's modelUsage
	Error    error
}

// ModelOptions selects the model for a claude CLI invocation. Empty fields
// leave the CLI default in place.
type ModelOptions struct {
	Model         string // alias ("opus", "sonnet", "fable") or full model ID
	FallbackModel string
}

// BuildReviewPrompt builds a prompt for Claude to review a pull request.
// The output must be valid JSON matching the StructuredReview schema.
func BuildReviewPrompt(p ReviewParams) string {
	var b strings.Builder

	fmt.Fprintf(&b, "Review pull request %s#%d\n", p.Repo, p.PRNumber)
	fmt.Fprintf(&b, "Title: %s\n", p.PRTitle)
	fmt.Fprintf(&b, "Author: @%s\n", p.PRAuthor)
	fmt.Fprintf(&b, "Stats: %d files changed, %d additions, %d deletions\n", p.Files, p.Adds, p.Dels)
	if p.HeadOID != "" {
		fmt.Fprintf(&b, "Head commit: %s (the review is posted against this commit)\n", p.HeadOID)
	}
	b.WriteString("\n")

	b.WriteString("Instructions:\n")
	b.WriteString("- Focus on correctness, error handling, performance, security, and conventions\n")
	b.WriteString("- For each finding, specify the severity (HIGH, MEDIUM, or LOW), the file path, line number if applicable, and a clear description\n")
	b.WriteString("- Set verdict to \"approve\" if no issues found, \"comment\" for minor observations, or \"request-changes\" for issues that must be fixed\n")
	b.WriteString("- Provide a concise summary (1-3 sentences) of the overall review\n\n")

	b.WriteString("Use `gh pr diff " + fmt.Sprintf("%d", p.PRNumber) + " -R " + p.Repo + "` to fetch the diff and review the changes.\n")
	b.WriteString("You are running inside the repo directory with full access to the codebase.\n")

	return b.String()
}

// FollowUpParams holds parameters for building a follow-up review prompt.
type FollowUpParams struct {
	Repo           string
	PRNumber       int64
	PRTitle        string
	PRAuthor       string
	Files          int
	Adds           int
	Dels           int
	PreviousReview string
	NewCommitCount int
	// HeadOID is the commit this review is pinned to; PreviousHeadOID the one
	// the previous review was written against. Either may be "" if unknown.
	HeadOID         string
	PreviousHeadOID string
	// Rewritten means PreviousHeadOID is not in the PR's fetched history
	// (force-push, rebase, or more than 100 commits since), so commits cannot
	// be counted.
	Rewritten bool
}

// BuildFollowUpPrompt builds a prompt for Claude to do a follow-up review.
// It includes the previous review output and asks Claude to check if the
// new commits address the previously raised issues.
func BuildFollowUpPrompt(p FollowUpParams) string {
	var b strings.Builder

	fmt.Fprintf(&b, "Follow-up review for pull request %s#%d\n", p.Repo, p.PRNumber)
	fmt.Fprintf(&b, "Title: %s\n", p.PRTitle)
	fmt.Fprintf(&b, "Author: @%s\n", p.PRAuthor)
	fmt.Fprintf(&b, "Stats: %d files changed, %d additions, %d deletions\n", p.Files, p.Adds, p.Dels)
	switch {
	case p.Rewritten:
		b.WriteString("New activity: the previously reviewed commit is no longer in the PR's recent history (force-push, rebase, or more than 100 commits since)\n")
	case p.NewCommitCount > 0:
		fmt.Fprintf(&b, "New activity: %d new commit(s) since last review\n", p.NewCommitCount)
	default:
		b.WriteString("New activity: manual re-review requested\n")
	}
	if p.HeadOID != "" {
		fmt.Fprintf(&b, "Head commit: %s (the review is posted against this commit)\n", p.HeadOID)
	}
	if p.PreviousHeadOID != "" {
		fmt.Fprintf(&b, "Previous review was written against: %s\n", p.PreviousHeadOID)
	}
	b.WriteString("\n")

	b.WriteString("## Previous Review\n\n")
	b.WriteString(p.PreviousReview)
	b.WriteString("\n\n")

	b.WriteString("## Instructions\n\n")
	b.WriteString("This is a follow-up review. A previous review was already posted (shown above).\n")
	switch {
	case p.Rewritten:
		b.WriteString("The commit that review covered is no longer in the PR's recent history: the branch was force-pushed or rebased, or more than 100 commits landed since. Review the full current diff, not only recent commits.\n\n")
	case p.NewCommitCount > 0:
		b.WriteString("The PR author has pushed new commits since that review.\n\n")
	default:
		b.WriteString("A re-review was requested manually; there may or may not be new commits since that review.\n\n")
	}
	b.WriteString("Your task:\n")
	b.WriteString("1. Determine whether the current changes address the issues raised in the previous review\n")
	b.WriteString("2. For each previous finding, state whether it was RESOLVED or UNRESOLVED\n")
	b.WriteString("3. Note any NEW issues introduced since the previous review\n")
	b.WriteString("4. If all previous issues are resolved and no new issues found, approve the changes\n\n")

	b.WriteString("Use `gh pr diff " + fmt.Sprintf("%d", p.PRNumber) + " -R " + p.Repo + "` to fetch the diff and review the changes.\n")
	b.WriteString("You are running inside the repo directory with full access to the codebase.\n")

	return b.String()
}

// BuildClaudeArgs returns the argument list for the claude CLI invocation
// using the CLI's default model.
func BuildClaudeArgs(prompt string, globalInstructions string, repoInstructions string) []string {
	return BuildClaudeArgsWithModel(prompt, globalInstructions, repoInstructions, ModelOptions{})
}

// BuildClaudeArgsWithModel returns the argument list for the claude CLI
// invocation, adding --model/--fallback-model when set.
func BuildClaudeArgsWithModel(prompt string, globalInstructions string, repoInstructions string, m ModelOptions) []string {
	args := []string{
		"-p", prompt,
		"--output-format", "json",
		"--json-schema", ReviewJSONSchema,
		"--allowedTools", "Read,Glob,Grep,Bash(gh pr diff:*),Bash(gh pr view:*),Bash(git log:*),Bash(git diff:*),Bash(git show:*)",
	}

	if m.Model != "" {
		args = append(args, "--model", m.Model)
	}
	if m.FallbackModel != "" {
		args = append(args, "--fallback-model", m.FallbackModel)
	}
	if globalInstructions != "" {
		args = append(args, "--append-system-prompt", globalInstructions)
	}
	if repoInstructions != "" {
		args = append(args, "--append-system-prompt", repoInstructions)
	}

	return args
}

// RunReview executes the claude CLI to review a pull request diff using the
// CLI's default model.
func RunReview(ctx context.Context, repoPath string, prompt string, globalInstructions string, repoInstructions string, timeout time.Duration) ReviewResult {
	return RunReviewWithModel(ctx, repoPath, prompt, globalInstructions, repoInstructions, timeout, ModelOptions{})
}

// RunReviewWithModel executes the claude CLI to review a pull request diff
// with the given model selection. Warns when the models reported by the CLI
// don't match the requested model.
func RunReviewWithModel(ctx context.Context, repoPath string, prompt string, globalInstructions string, repoInstructions string, timeout time.Duration, m ModelOptions) ReviewResult {
	start := time.Now()

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := BuildClaudeArgsWithModel(prompt, globalInstructions, repoInstructions, m)
	cmd := exec.CommandContext(ctx, claudeBinary, args...)
	cmd.Dir = repoPath
	slog.Debug("starting claude", "dir", repoPath, "timeout", timeout, "prompt_bytes", len(prompt), "arg_count", len(args))

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	// Heartbeat goroutine — logs progress every 30s
	heartbeatCtx, heartbeatCancel := context.WithCancel(context.Background())
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-ticker.C:
				slog.Info("review in progress", "dir", repoPath, "elapsed", time.Since(start).Round(time.Second))
			}
		}
	}()

	err := cmd.Run()
	heartbeatCancel() // stop heartbeat
	duration := time.Since(start)

	outStr := stdout.String()
	errStr := strings.TrimSpace(stderr.String())

	slog.Debug("claude finished", "stdout_bytes", len(outStr), "stderr_bytes", len(errStr), "duration", duration.Round(time.Second))

	if err != nil {
		// Log stderr for visibility on any failure
		if errStr != "" {
			slog.Error("claude stderr", "output", truncate(errStr, 500))
		}

		if errors.Is(ctx.Err(), context.Canceled) {
			return ReviewResult{
				Output:   outStr,
				Duration: duration,
				Error:    fmt.Errorf("review cancelled: %w", ctx.Err()),
			}
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			detail := "no output captured"
			if errStr != "" {
				detail = truncate(errStr, 200)
			} else if outStr != "" {
				detail = truncate(outStr, 200)
			}
			return ReviewResult{
				Output:   outStr,
				Duration: duration,
				Error:    fmt.Errorf("review timed out after %s (%s)", timeout, detail),
			}
		}

		// With --output-format json the CLI reports its own failures (e.g.
		// "Not logged in · Please run /login") in the envelope on stdout.
		env := parseCLIEnvelope(outStr)
		detail := err.Error()
		if env.Message != "" {
			detail = fmt.Sprintf("%s: %s", detail, truncate(env.Message, 200))
		}
		if errStr != "" {
			detail = fmt.Sprintf("%s: %s", detail, truncate(errStr, 200))
		}
		return ReviewResult{
			Output:   outStr,
			Duration: duration,
			CostUSD:  env.CostUSD,
			Models:   env.Models,
			Error:    cliError(detail, env.Message, errStr, env.spent()),
		}
	}

	// Parse the structured output from claude CLI JSON envelope
	parsed, parseErr := ParseCLIOutput(outStr)
	if parsed.IsError {
		// The CLI flagged its own run as failed: its result is an error
		// message, not a review, and must not be published as one.
		return ReviewResult{
			Output:   parsed.Raw,
			Duration: duration,
			CostUSD:  parsed.CostUSD,
			Models:   parsed.Models,
			Error:    cliError(truncate(parsed.Raw, 200), parsed.Raw, "", parsed.CostUSD > 0 || len(parsed.Models) > 0),
		}
	}
	if parseErr != nil {
		slog.Warn("failed to parse structured review, using raw output", "error", parseErr)
	}

	if m.Model != "" && len(parsed.Models) > 0 && !ModelMatches(m.Model, parsed.Models) {
		slog.Warn("review ran on unexpected model", "dir", repoPath, "requested", m.Model, "used", strings.Join(parsed.Models, ","))
	}

	return ReviewResult{
		Output:   parsed.Raw,
		Review:   parsed.Review,
		Duration: duration,
		CostUSD:  parsed.CostUSD,
		Models:   parsed.Models,
	}
}

// cliError builds the error for a run the claude CLI reported as failed. It
// wraps ErrNotLoggedIn or ErrUsageLimit only for a refusal: the message says
// so and the run spent nothing. A run that reached a model is a real attempt
// whatever its message, so it stays in the budget and counts toward parking.
func cliError(detail, cliMsg, stderr string, spent bool) error {
	if spent {
		return fmt.Errorf("claude exited with error: %s", detail)
	}
	if IsAuthMessage(cliMsg) || IsAuthMessage(stderr) {
		return fmt.Errorf("%w (%s): %s", ErrNotLoggedIn, LoginHint, detail)
	}
	if IsUsageLimitMessage(cliMsg) || IsUsageLimitMessage(stderr) {
		return fmt.Errorf("%w (%s): %s", ErrUsageLimit, UsageLimitHint, detail)
	}
	return fmt.Errorf("claude exited with error: %s", detail)
}

// ModelMatches reports whether any used model ID corresponds to the requested
// model. Aliases match by family ("opus" matches "claude-opus-5-5"); full IDs
// match by prefix so date-suffixed IDs still match.
func ModelMatches(requested string, used []string) bool {
	req := strings.ToLower(requested)
	for _, u := range used {
		u = strings.ToLower(u)
		if strings.HasPrefix(u, req) || strings.Contains(u, "-"+req+"-") || strings.HasSuffix(u, "-"+req) {
			return true
		}
	}
	return false
}

// truncate returns the first n bytes of s, appending "..." if truncated.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
