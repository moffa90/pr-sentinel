package web

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/moffa90/pr-sentinel/internal/activity"
	"github.com/moffa90/pr-sentinel/internal/config"
	"github.com/moffa90/pr-sentinel/internal/daemon"
)

func TestAllowedHost(t *testing.T) {
	orig := isLocalIP
	isLocalIP = func(ip net.IP) bool { return ip.Equal(net.ParseIP("192.168.1.20")) }
	t.Cleanup(func() { isLocalIP = orig })
	name, _ := os.Hostname()
	name = strings.TrimSuffix(name, ".local")

	lan := config.WebConfig{AllowLAN: true, AllowedHosts: []string{"sentinel.home.arpa"}}
	tests := []struct {
		host string
		web  config.WebConfig
		want bool
	}{
		{"127.0.0.1:8787", config.WebConfig{}, true},
		{"192.168.1.20:8787", config.WebConfig{}, false},
		{"192.168.1.20:8787", lan, true},
		{"192.168.1.99:8787", lan, false}, // not this machine
		{"sentinel.home.arpa:8787", lan, true},
		{"SENTINEL.home.arpa.:8787", lan, true},
		{name + ".local:8787", lan, true},
		{name + ":8787", lan, true},
		{"evil.example:8787", lan, false},
		{"192.168.1.20.nip.io:8787", lan, false},
	}
	for _, tt := range tests {
		if got := newHostCheck(tt.web)(tt.host); got != tt.want {
			t.Errorf("hostCheck(%q, lan=%v) = %v, want %v", tt.host, tt.web.AllowLAN, got, tt.want)
		}
	}
}

func TestLANVisitorsGetAReadOnlyPage(t *testing.T) {
	orig := isLocalIP
	isLocalIP = func(ip net.IP) bool { return ip.Equal(net.ParseIP("192.168.1.20")) }
	t.Cleanup(func() { isLocalIP = orig })

	src := testSources(t, daemon.HealthStatus{}, nil)
	cfg := src.Config()
	cfg.Web = config.WebConfig{Enabled: true, Listen: "0.0.0.0:8787", AllowLAN: true}
	src.Config = func() config.Config { return cfg }
	src.Activity = activity.New(10)
	polls := 0
	src.RequestPoll = func() bool { polls++; return true }
	src.ConfigPath = "/nonexistent/config.yaml"
	h := NewHandler(src)

	do := func(method, path, remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(url.Values{"repo": {"o/r"}, "pr": {"1"}, "head": {"abc"}}.Encode()))
		req.Host = "192.168.1.20:8787"
		req.RemoteAddr = remote
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for k, v := range htmxSameOrigin {
			req.Header.Set(k, v)
		}
		req.Header.Set("Origin", "http://192.168.1.20:8787")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	const lanPeer = "192.168.1.31:51000"
	page := do(http.MethodGet, "/", lanPeer)
	if page.Code != http.StatusOK {
		t.Fatalf("GET / from the LAN: status = %d", page.Code)
	}
	body := page.Body.String()
	if strings.Contains(body, "/actions/poll") || strings.Contains(body, "/repos/") {
		t.Error("read-only page shows actions or the editor")
	}
	if !strings.Contains(body, `id="view-only"`) {
		t.Error("read-only page doesn't say it is view only")
	}
	if rec := do(http.MethodGet, "/api/status", lanPeer); rec.Code != http.StatusOK {
		t.Errorf("GET /api/status from the LAN: status = %d", rec.Code)
	}
	for _, path := range []string{"/actions/poll", "/actions/retry"} {
		if rec := do(http.MethodPost, path, lanPeer); rec.Code != http.StatusForbidden {
			t.Errorf("POST %s from the LAN: status = %d, want 403", path, rec.Code)
		}
	}
	for _, path := range []string{"/repos/form?name=o/r", "/repos/add"} {
		if rec := do(http.MethodGet, path, lanPeer); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s from the LAN: status = %d, want 404", path, rec.Code)
		}
	}
	if polls != 0 {
		t.Errorf("a LAN visitor triggered %d polls", polls)
	}

	// The same Host from this machine keeps the full page, over loopback or
	// from its own LAN address.
	for i, remote := range []string{"127.0.0.1:51000", "192.168.1.20:51000"} {
		if rec := do(http.MethodPost, "/actions/poll", remote); rec.Code != http.StatusOK || polls != i+1 {
			t.Errorf("POST /actions/poll from %s: status = %d, polls = %d", remote, rec.Code, polls)
		}
	}
}
