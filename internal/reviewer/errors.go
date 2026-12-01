package reviewer

import (
	"encoding/json"
	"errors"
	"strings"
)

// ErrNotLoggedIn is wrapped by a review error when the claude CLI refused to
// run because it isn't authenticated. No model ran, so nothing was spent and
// nothing about the PR was learned; every other run fails the same way until
// someone logs in again.
var ErrNotLoggedIn = errors.New("claude CLI is not logged in")

// ErrUsageLimit is wrapped by a review error when the claude CLI refused to
// run because the account hit its usage limit (e.g. "You've hit your 5-hour
// limit · resets 2:30pm"). Like ErrNotLoggedIn, no model ran and every other
// run fails the same way until the limit resets.
var ErrUsageLimit = errors.New("claude usage limit reached")

// UsageLimitHint says what happens during a usage-limit pause.
const UsageLimitHint = "reviews resume by themselves once the limit resets"

// Blocked reports whether err means the claude CLI refused to run at all
// (logged out or usage limit), so the run cost nothing and said nothing about
// the PR.
func Blocked(err error) bool {
	return errors.Is(err, ErrNotLoggedIn) || errors.Is(err, ErrUsageLimit)
}

// usageLimitMarkers are lower-case fragments of the CLI's plan-quota
// refusals only. They are deliberately narrow: a broad "limit reached" would
// also match "Context limit reached", and an API rate_limit_error can arrive
// after a run already spent tokens. A miss reports the run as a generic
// failure, which still counts toward parking.
var usageLimitMarkers = []string{
	"you've hit your",
	"limit · resets",
	"claude ai usage limit reached",
}

// IsUsageLimitMessage reports whether msg is one of the claude CLI's
// usage-limit refusals.
func IsUsageLimitMessage(msg string) bool {
	m := strings.ToLower(msg)
	for _, marker := range usageLimitMarkers {
		if strings.Contains(m, marker) {
			return true
		}
	}
	return false
}

// LoginHint tells a human how to fix ErrNotLoggedIn.
const LoginHint = "run `claude` in a terminal as the user the daemon runs as, then /login"

// authErrorMarkers are lower-case fragments of the claude CLI's
// authentication failures ("Not logged in · Please run /login",
// "Invalid API key · Please run /login", an expired OAuth token, or an API
// 401). Matching text is fragile across CLI versions; a miss only means the
// error is reported as a generic failure, with the CLI's message attached.
var authErrorMarkers = []string{
	"not logged in",
	"please run /login",
	"invalid api key",
	"oauth token has expired",
	"oauth token has been revoked",
	"authentication_error",
}

// IsAuthMessage reports whether msg is one of the claude CLI's
// authentication failures.
func IsAuthMessage(msg string) bool {
	m := strings.ToLower(msg)
	for _, marker := range authErrorMarkers {
		if strings.Contains(m, marker) {
			return true
		}
	}
	return false
}

// cliEnvelope is what a failed run's JSON envelope on stdout says. With
// --output-format json the CLI writes failures there, not to stderr, and
// exits 1.
type cliEnvelope struct {
	Message string   // the error text; "" when stdout isn't an is_error envelope
	CostUSD float64  // what the run spent
	Models  []string // models that ran
}

// spent reports whether the run reached a model. Only a run that didn't can
// be a refusal (logged out, over the quota); anything that spent money counts
// as a real attempt.
func (e cliEnvelope) spent() bool { return e.CostUSD > 0 || len(e.Models) > 0 }

func parseCLIEnvelope(stdout string) cliEnvelope {
	var env claudeEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &env); err != nil {
		return cliEnvelope{}
	}
	out := cliEnvelope{CostUSD: env.CostUSD, Models: env.models()}
	if env.IsError {
		out.Message = strings.TrimSpace(env.Result)
	}
	return out
}
