package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/moffa90/pr-sentinel/internal/activity"
)

//go:embed templates/status.html
var templateFS embed.FS

//go:embed static/live.js
var liveJS []byte

// refreshSeconds is how often the page reloads itself when JavaScript is
// off; with it, static/live.js refreshes the content every few seconds.
const refreshSeconds = 30

var statusTemplate = template.Must(template.New("status.html").Funcs(template.FuncMap{
	"ago":     ago,
	"clock":   clock,
	"short":   shortSHA,
	"money":   func(v float64) string { return fmt.Sprintf("$%.2f", v) },
	"refresh": func() int { return refreshSeconds },
	"hms":     func(t time.Time) string { return t.Local().Format("15:04:05") },
	"rfc":     func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"prurl":   prURL,
	"first": func(n int, events []activity.Event) []activity.Event {
		if len(events) > n {
			return events[:n]
		}
		return events
	},
}).ParseFS(templateFS, "templates/status.html"))

// NewHandler returns the status page's HTTP handler:
//
//	GET /                the HTML page
//	GET /partial         the page's content, which static/live.js swaps in
//	GET /api/status      the same data as JSON
//	GET /static/live.js  the live-refresh script
//
// Requests whose Host isn't a loopback name are refused, so a web page on
// another origin can't read the status through DNS rebinding.
func NewHandler(src Sources) http.Handler {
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
	mux.HandleFunc("GET /static/live.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(liveJS)
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(Collect(src)); err != nil {
			slog.Warn("status page: writing JSON failed", "error", err)
		}
	})
	return secure(mux)
}

// secure refuses non-loopback Host headers and sets headers that keep the
// page from being framed, sniffed, cached, or loading anything external.
func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; connect-src 'self'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// isLoopbackHost reports whether a Host header names this machine.
func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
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

// shortSHA abbreviates a commit ID.
func shortSHA(oid string) string {
	if len(oid) > 7 {
		return oid[:7]
	}
	return oid
}
