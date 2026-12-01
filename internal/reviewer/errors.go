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

// cliErrorMessage returns the error text the claude CLI reports inside its
// JSON envelope on stdout (is_error with a result), or "" when stdout isn't
// such an envelope. With --output-format json the CLI writes failures there,
// not to stderr, and exits 1.
func cliErrorMessage(stdout string) string {
	var env claudeEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &env); err != nil {
		return ""
	}
	if !env.IsError {
		return ""
	}
	return strings.TrimSpace(env.Result)
}
