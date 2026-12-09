package web

import (
	"bytes"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/moffa90/pr-sentinel/internal/activity"
	"github.com/moffa90/pr-sentinel/internal/config"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/*.js
var staticFS embed.FS

// refreshSeconds is how often the page reloads itself when JavaScript is
// off; with it, static/live.js refreshes the content every few seconds.
const refreshSeconds = 30

var statusTemplate = template.Must(template.New("status.html").Funcs(template.FuncMap{
	"ago":      ago,
	"clock":    clock,
	"short":    shortSHA,
	"money":    func(v float64) string { return fmt.Sprintf("$%.2f", v) },
	"refresh":  func() int { return refreshSeconds },
	"hms":      func(t time.Time) string { return t.Local().Format("15:04:05") },
	"hm":       func(t time.Time) string { return t.Local().Format("15:04") },
	"stamp":    func(t time.Time) string { return t.Local().Format("Mon Jan 2 15:04:05 MST") },
	"dayKey":   func(t time.Time) string { return t.Local().Format("20060102") },
	"dayLabel": dayLabel,
	"build":    func() string { return buildID },
	"rfc":      func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"prurl":    prURL,
	"duration": shortDuration,
	"kindLabel": func(k string) string {
		if k == "follow-up" {
			return "Follow-up"
		}
		return "Review"
	},
	"modeLabel": modeLabel,
	"capFirst":  capFirst,
	"add":       func(a, b float64) float64 { return a + b },
	"sub":       func(a, b float64) float64 { return a - b },
	"first": func(n int, events []activity.Event) []activity.Event {
		if len(events) > n {
			return events[:n]
		}
		return events
	},
}).ParseFS(templateFS, "templates/status.html", "templates/repos.html", "templates/mascot.html"))

// NewHandler returns the status page's HTTP handler:
//
//	GET /                the HTML page
//	GET /partial         the page's content, which static/live.js swaps in
//	GET /api/status      the same data as JSON
//	GET /static/live.js  the live-refresh script
//
// Requests whose Host isn't a loopback name (or, with web.allow_lan, this
// machine's own address or name) are refused, so a web page on another origin
// can't read the status through DNS rebinding. Requests from another machine
// get a read-only page: no actions and no repository editor.
func NewHandler(src Sources) http.Handler {
	ro := src
	ro.ReadOnly, ro.RequestPoll, ro.ConfigPath = true, nil, ""
	// web.* needs a restart to change, so the startup config is the one that
	// applies; reloading it per request would read the file on every poll.
	web := src.Config().Web
	full, readOnly := newMux(src), newMux(ro)
	if web.APIToken != "" {
		// Token-authenticated, so it is served to other machines too.
		h := apiPoll(src, web.APIToken)
		full.Handle("POST /api/poll", h)
		readOnly.Handle("POST /api/poll", h)
	}
	return secure(newHostCheck(web), full, readOnly)
}

// bearerToken returns the credentials of an "Authorization: Bearer <token>"
// header; the scheme is case-insensitive (RFC 7235) and surrounding spaces
// are ignored. It returns "" for any other header.
func bearerToken(h string) string {
	scheme, cred, ok := strings.Cut(strings.TrimSpace(h), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(cred)
}

// apiPoll serves POST /api/poll: a poll cycle now (every repo, even outside
// the schedule window) for a caller holding web.api_token, such as an agent
// that just opened or pushed to a PR. It answers 202 with whether this call
// queued the cycle; false means one was already pending, which covers it.
func apiPoll(src Sources, token string) http.HandlerFunc {
	want := []byte(token)
	var lastWarn atomic.Int64 // unix seconds of the last refusal logged at Warn
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(bearerToken(r.Header.Get("Authorization"))), want) != 1 {
			// At most one warning a minute, so a LAN peer sending bad
			// requests can't flood the log; the rest go to Debug.
			level := slog.LevelDebug
			if now := time.Now().Unix(); now-lastWarn.Load() >= 60 {
				lastWarn.Store(now)
				level = slog.LevelWarn
			}
			slog.Log(r.Context(), level, "status page: API poll refused", "remote", r.RemoteAddr)
			w.Header().Set("WWW-Authenticate", `Bearer realm="pr-sentinel"`)
			http.Error(w, "missing or wrong bearer token", http.StatusUnauthorized)
			return
		}
		if src.RequestPoll == nil {
			http.Error(w, "polling is only available inside the daemon", http.StatusConflict)
			return
		}
		queued := src.RequestPoll()
		if queued {
			src.Activity.Note(activity.KindPoll, "", 0, "Poll requested by API")
		}
		slog.Info("poll requested by API", "remote", r.RemoteAddr, "queued", queued)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]bool{"queued": queued})
	}
}

func newMux(src Sources) *http.ServeMux {
	mux := http.NewServeMux()
	render := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var buf bytes.Buffer
			if err := statusTemplate.ExecuteTemplate(&buf, name, Collect(src)); err != nil {
				slog.Error("status page: rendering failed", "error", err)
				http.Error(w, "rendering failed", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = buf.WriteTo(w)
		}
	}
	mux.HandleFunc("GET /{$}", render("status.html"))
	mux.HandleFunc("GET /partial", render("content"))
	mux.Handle("GET /static/", http.FileServerFS(staticFS))
	registerRepoRoutes(mux, src)

	// Actions answer with the refreshed content, which htmx morphs in.
	mux.HandleFunc("POST /actions/poll", func(w http.ResponseWriter, r *http.Request) {
		if !allowAction(w, r) {
			return
		}
		if src.ReadOnly {
			http.Error(w, "the dashboard is read-only from other machines", http.StatusForbidden)
			return
		}
		if src.RequestPoll == nil {
			http.Error(w, "polling is only available inside the daemon", http.StatusConflict)
			return
		}
		if src.RequestPoll() {
			src.Activity.Note(activity.KindPoll, "", 0, "Poll requested from the dashboard")
		}
		render("content")(w, r)
	})
	mux.HandleFunc("POST /actions/retry", func(w http.ResponseWriter, r *http.Request) {
		if !allowAction(w, r) {
			return
		}
		if src.ReadOnly {
			http.Error(w, "the dashboard is read-only from other machines", http.StatusForbidden)
			return
		}
		repo, head := r.PostFormValue("repo"), r.PostFormValue("head")
		pr, err := strconv.ParseInt(r.PostFormValue("pr"), 10, 64)
		if err != nil || pr <= 0 || head == "" || !configuredRepo(src.Config(), repo) {
			http.Error(w, "unknown PR", http.StatusBadRequest)
			return
		}
		cleared, err := src.Store.ClearAttempt(repo, pr, head)
		if err != nil {
			slog.Error("status page: clearing attempts failed", "repo", repo, "pr", pr, "error", err)
			http.Error(w, "clearing failed", http.StatusInternalServerError)
			return
		}
		if cleared {
			slog.Info("failed review attempts cleared from the dashboard", "repo", repo, "pr", pr, "head", head)
			src.Activity.Note(activity.KindUnpark, repo, pr, "Unparked from the dashboard; it will be retried on the next cycle")
		}
		render("content")(w, r)
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(Collect(src)); err != nil {
			slog.Warn("status page: writing JSON failed", "error", err)
		}
	})
	return mux
}

// allowAction guards state-changing requests against other websites: the
// browser must say the request is same-origin, and it must carry htmx's
// HX-Request header, which a cross-site form can't set (no CORS is allowed).
func allowAction(w http.ResponseWriter, r *http.Request) bool {
	ok := r.Header.Get("HX-Request") == "true"
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		ok = false
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host {
		ok = false
	}
	if !ok {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
	}
	return ok
}

// configuredRepo reports whether repo is one of the configured repos.
func configuredRepo(cfg config.Config, repo string) bool {
	for _, r := range cfg.Repos {
		if r.Name == repo {
			return true
		}
	}
	return false
}

// secure refuses Host headers that don't name this machine, sets headers that
// keep the page from being framed, sniffed, cached, or loading anything
// external, and sends requests from other machines to the read-only handler.
func secure(allowed func(host string) bool, full, readOnly http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowed(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; connect-src 'self'; img-src data:; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		if fromThisMachine(r.RemoteAddr) {
			full.ServeHTTP(w, r)
		} else {
			readOnly.ServeHTTP(w, r)
		}
	})
}

// hostOf strips the port, IPv6 brackets and a trailing dot from a Host header.
func hostOf(hostport string) string {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	return strings.TrimSuffix(strings.Trim(host, "[]"), ".")
}

// isLoopbackHost reports whether a Host header names this machine's loopback.
func isLoopbackHost(hostport string) bool {
	host := hostOf(hostport)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// newHostCheck returns whether the page answers to a Host header: loopback
// always; with AllowLAN also this machine's interface addresses, its host
// name (with or without ".local") and the configured AllowedHosts. Names are
// collected once; interface addresses are checked per request.
func newHostCheck(web config.WebConfig) func(hostport string) bool {
	names := map[string]bool{}
	if web.AllowLAN {
		for _, a := range web.AllowedHosts {
			names[strings.ToLower(strings.TrimSuffix(a, "."))] = true
		}
		if name, err := os.Hostname(); err == nil && name != "" {
			name = strings.ToLower(strings.TrimSuffix(name, ".local"))
			names[name], names[name+".local"] = true, true
		}
	}
	return func(hostport string) bool {
		if isLoopbackHost(hostport) {
			return true
		}
		if !web.AllowLAN {
			return false
		}
		host := strings.ToLower(hostOf(hostport))
		if names[host] {
			return true
		}
		ip := net.ParseIP(host)
		return ip != nil && isLocalIP(ip)
	}
}

// isLocalIP reports whether ip is one of this machine's interface addresses;
// read on each request, since DHCP can change them while the daemon runs.
var isLocalIP = func(ip net.IP) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// fromThisMachine reports whether a request came from this machine: over
// loopback, or to the LAN URL from one of its own addresses (a TCP peer
// can't spoof its source address and still complete the handshake).
func fromThisMachine(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || isLocalIP(ip))
}

// Serve listens on addr and serves h until ctx is cancelled, then shuts down
// gracefully. It returns nil after a shutdown and an error if it couldn't
// listen or the server failed.
func Serve(ctx context.Context, addr string, h http.Handler) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", addr, err)
	}
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	slog.Info("status page listening", "url", "http://"+ln.Addr().String()+"/")

	select {
	case err := <-serveErr:
		return fmt.Errorf("status page server: %w", err)
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutting down status page: %w", err)
	}
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("status page server: %w", err)
	}
	return nil
}

// shortDuration renders seconds compactly: "45s", "15m", "1h30m". Above a
// minute it rounds down to whole minutes (90s is "1m"); it is used for
// configured timeouts, which are whole minutes.
func shortDuration(sec int) string {
	d := time.Duration(sec) * time.Second
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", sec)
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	h, m := int(d.Hours()), int(d.Minutes())%60
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%dm", h, m)
}

// ago renders the time since t, coarsely ("45s", "12m", "3h", "2d").
func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < 0:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// clock renders t in the daemon's local time zone.
func clock(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format("Mon Jan 2 15:04 MST")
}

// buildID changes on every daemon start. The page's styles and scripts load
// once, while polling only swaps the content, so live.js reloads a tab whose
// content comes from a newer build than the page it was opened with.
var buildID = strconv.FormatInt(time.Now().UnixNano(), 36)

// dayLabel names t's local day for the feed's day dividers, relative to now:
// "Today", "Yesterday", "Mon, Dec 7", or with the year when it isn't now's.
func dayLabel(t, now time.Time) string {
	t, now = t.Local(), now.Local()
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	switch {
	case !t.Before(today):
		return "Today"
	case !t.Before(today.AddDate(0, 0, -1)):
		return "Yesterday"
	case t.Year() == now.Year():
		return t.Format("Mon, Jan 2")
	default:
		return t.Format("Mon, Jan 2, 2006")
	}
}

// shortSHA abbreviates a commit ID.
func shortSHA(oid string) string {
	if len(oid) > 7 {
		return oid[:7]
	}
	return oid
}
