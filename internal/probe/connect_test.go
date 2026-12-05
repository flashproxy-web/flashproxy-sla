package probe

import (
	"bufio"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/flashproxy/flashproxy-status/internal/model"
)

// tinyConnectProxy is a minimal HTTP CONNECT proxy that requires Basic
// Proxy-Authorization, used to exercise ConnectScenario end-to-end.
func tinyConnectProxy(t *testing.T, wantAuth string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveConnect(c, wantAuth)
		}
	}()
	return ln.Addr().String()
}

func serveConnect(c net.Conn, wantAuth string) {
	defer c.Close()
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil || req.Method != http.MethodConnect {
		io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
		return
	}
	if got := req.Header.Get("Proxy-Authorization"); got != wantAuth {
		io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\n\r\n")
		return
	}
	up, err := net.Dial("tcp", req.Host)
	if err != nil {
		io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer up.Close()
	io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
	// Pump any buffered client bytes first, then splice both directions.
	go func() {
		if n := br.Buffered(); n > 0 {
			b, _ := br.Peek(n)
			up.Write(b)
			br.Discard(n)
		}
		io.Copy(up, br)
	}()
	io.Copy(c, up)
}

func TestConnectScenarioSuccess(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/connect" {
			io.WriteString(w, "ok")
			return
		}
		http.NotFound(w, r)
	}))
	defer origin.Close()
	target := strings.TrimPrefix(origin.URL, "http://") // host:port

	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))
	proxyAddr := tinyConnectProxy(t, auth)
	proxy, _ := url.Parse("http://user:pass@" + proxyAddr)

	r := ConnectScenario(proxy, target, "/connect", 5*time.Second)
	if r.Success != 1 {
		t.Fatalf("expected success, got err=%q", r.ErrorType)
	}
	if r.ErrorType != "" {
		t.Fatalf("unexpected error type: %q", r.ErrorType)
	}
	if r.Bytes == 0 {
		t.Errorf("expected body bytes from origin GET, got 0")
	}
	if r.Scenario != "connect" || r.Proto != "http" {
		t.Errorf("unexpected labels: %+v", r)
	}
}

func TestConnectScenarioBadAuth(t *testing.T) {
	proxyAddr := tinyConnectProxy(t, "Basic "+base64.StdEncoding.EncodeToString([]byte("right:creds")))
	proxy, _ := url.Parse("http://wrong:creds@" + proxyAddr)

	r := ConnectScenario(proxy, "example.com:80", "", 5*time.Second)
	if r.Success == 1 {
		t.Fatal("expected failure on bad proxy auth")
	}
	if r.ErrorType != "proxy_status_407" {
		t.Errorf("expected proxy_status_407, got %q", r.ErrorType)
	}
}

func TestConnectScenarioDialRefused(t *testing.T) {
	// Port 1 on loopback should refuse quickly.
	proxy, _ := url.Parse("http://127.0.0.1:1")
	r := ConnectScenario(proxy, "example.com:80", "", 2*time.Second)
	if r.Success == 1 {
		t.Fatal("expected dial failure")
	}
	if !strings.HasPrefix(r.ErrorType, "dial_") {
		t.Errorf("expected dial_* error, got %q", r.ErrorType)
	}
}

// redirectOrigin is an origin that answers every GET with status and the given
// Location header values (none when locs is empty).
func redirectOrigin(t *testing.T, status int, locs ...string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(locs) > 0 {
			w.Header()["Location"] = locs
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func testProxy(t *testing.T) *url.URL {
	t.Helper()
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("u:p"))
	px, _ := url.Parse("http://u:p@" + tinyConnectProxy(t, auth))
	return px
}

// End to end through the tunnel: which redirects the option accepts.
func TestConnectScenarioHTTPSRedirect(t *testing.T) {
	px := testProxy(t)
	const path = "/success.txt"
	cases := []struct {
		name   string
		status int
		loc    func(host string) []string // host = hostOnly(target)
		accept bool
	}{
		{"301 same host+path", 301, func(h string) []string { return []string{"https://" + h + path} }, true},
		{"302 same host+path", 302, func(h string) []string { return []string{"https://" + h + path} }, true},
		{"307 same host+path", 307, func(h string) []string { return []string{"https://" + h + path} }, true},
		{"308 same host+path", 308, func(h string) []string { return []string{"https://" + h + path} }, true},
		{"explicit :443", 301, func(h string) []string { return []string{"https://" + h + ":443" + path} }, true},
		{"upper-case scheme", 301, func(h string) []string { return []string{"HTTPS://" + h + path} }, true},
		{"http scheme", 301, func(h string) []string { return []string{"http://" + h + path} }, false},
		{"other host", 301, func(h string) []string { return []string{"https://example.com" + path} }, false},
		{"other path", 301, func(h string) []string { return []string{"https://" + h + "/other.txt"} }, false},
		{"query added", 301, func(h string) []string { return []string{"https://" + h + path + "?x=1"} }, false},
		{"relative", 301, func(h string) []string { return []string{path} }, false},
		{"protocol-relative", 301, func(h string) []string { return []string{"//" + h + path} }, false},
		{"missing Location", 301, func(h string) []string { return nil }, false},
		{"other port", 301, func(h string) []string { return []string{"https://" + h + ":8443" + path} }, false},
		{"two Location headers", 301, func(h string) []string {
			return []string{"https://" + h + path, "https://" + h + path}
		}, false},
		{"userinfo", 301, func(h string) []string { return []string{"https://a:b@" + h + path} }, false},
		{"fragment", 301, func(h string) []string { return []string{"https://" + h + path + "#f"} }, false},
		{"303 not accepted", 303, func(h string) []string { return []string{"https://" + h + path} }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// The Location must name the target's host; build the server first
			// with a placeholder and learn the address, then point Location at it.
			var target string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if locs := c.loc(hostOnly(target)); len(locs) > 0 {
					w.Header()["Location"] = locs
				}
				w.WriteHeader(c.status)
			}))
			defer srv.Close()
			target = strings.TrimPrefix(srv.URL, "http://")

			r, _ := connectScenario(px, target, path, 3*time.Second, connectOpts{AcceptHTTPSRedirect: true})
			if c.accept {
				if r.Success != 1 || r.ErrorType != ErrRedirectHTTPS {
					t.Fatalf("want success=1 %s, got success=%d err=%q", ErrRedirectHTTPS, r.Success, r.ErrorType)
				}
				return
			}
			want := "origin_status_" + strconv.Itoa(c.status)
			if r.Success != 0 || r.ErrorType != want {
				t.Fatalf("want success=0 %s, got success=%d err=%q", want, r.Success, r.ErrorType)
			}
		})
	}
}

// Option off: the same 301 is still origin_status_301 (regression).
func TestConnectScenarioRedirectOptionOff(t *testing.T) {
	px := testProxy(t)
	target := redirectOrigin(t, 301, "https://127.0.0.1/success.txt")
	r := ConnectScenario(px, target, "/success.txt", 3*time.Second)
	if r.Success != 0 || r.ErrorType != "origin_status_301" {
		t.Fatalf("option off must keep origin_status_301, got success=%d err=%q", r.Success, r.ErrorType)
	}
}

// Pure rule checks that need a real hostname (case folding) or a query.
func TestHTTPSRedirectOK(t *testing.T) {
	const host = "detectportal.firefox.com"
	cases := []struct {
		status       int
		loc, reqPath string
		want         bool
	}{
		{301, "https://DETECTPORTAL.Firefox.COM/success.txt", "/success.txt", true},
		{301, "https://detectportal.firefox.com:443/success.txt", "/success.txt", true},
		{301, "https://detectportal.firefox.com/success.txt?a=1", "/success.txt?a=1", true},
		{301, "https://detectportal.firefox.com/success.txt?a=2", "/success.txt?a=1", false},
		{301, "https://detectportal.firefox.com/success.txt", "/success.txt?a=1", false},
		{301, "https://detectportal.firefox.com/success.txt?", "/success.txt", false},
		{301, "https://detectportal.firefox.com//health/check", "//health/check", true},
		{301, "https://detectportal.firefox.com/check", "//health/check", false},
		{301, "https://detectportal.firefox.com/SUCCESS.txt", "/success.txt", false},
		{301, "https://detectportal.firefox.com", "/", false},
		{301, "https://detectportal.firefox.com.evil.com/success.txt", "/success.txt", false},
		{301, "https://detectportal.firefox.com:8443/success.txt", "/success.txt", false},
		{301, "", "/success.txt", false},
		{301, "https:detectportal.firefox.com/success.txt", "/success.txt", false},
		{200, "https://detectportal.firefox.com/success.txt", "/success.txt", false},
	}
	for _, c := range cases {
		if got := httpsRedirectOK(c.status, c.loc, host, c.reqPath); got != c.want {
			t.Errorf("httpsRedirectOK(%d, %q, %q) = %v, want %v", c.status, c.loc, c.reqPath, got, c.want)
		}
	}
}

// SLO safety: an accepted redirect never becomes the connect row. With another
// success it loses; with only failures besides it the connect row is a failure
// (an origin outage stays Down). The connect_probe rows keep it as success=1.
func TestConnectBestRedirectNeverWins(t *testing.T) {
	px := testProxy(t)
	var redirTarget string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://"+hostOnly(redirTarget)+"/success.txt")
		w.WriteHeader(301)
	}))
	defer srv.Close()
	redirTarget = strings.TrimPrefix(srv.URL, "http://")

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond) // slower than the redirect, so only the rule can stop it winning
		io.WriteString(w, "ok")
	}))
	defer slow.Close()
	okTarget := strings.TrimPrefix(slow.URL, "http://")

	dead := "127.0.0.1:1" // CONNECT upstream refused -> proxy_status_502
	redirEP := Endpoint{Target: redirTarget, Path: "/success.txt", Group: "mozilla", AcceptHTTPSRedirect: true}

	findRedirect := func(t *testing.T, probes []model.ProbeResult) {
		t.Helper()
		for _, p := range probes {
			if p.Target == redirTarget {
				if p.Success != 1 || p.ErrorType != ErrRedirectHTTPS || p.Scenario != "connect_probe" {
					t.Fatalf("redirect probe row = %+v, want success=1 %s connect_probe", p, ErrRedirectHTTPS)
				}
				return
			}
		}
		t.Fatalf("no connect_probe row for the redirect target in %+v", probes)
	}

	t.Run("another success wins", func(t *testing.T) {
		best, probes := ConnectBest(px, []Endpoint{{Target: okTarget, Path: "/", Group: "origin"}, redirEP}, 3*time.Second)
		if best.Success != 1 || best.Target != okTarget || best.ErrorType != "" {
			t.Fatalf("connect row must be the real success, got %+v", best)
		}
		findRedirect(t, probes)
	})
	t.Run("only failures besides it", func(t *testing.T) {
		best, probes := ConnectBest(px, []Endpoint{{Target: dead, Path: "/", Group: "origin"}, redirEP}, 3*time.Second)
		if best.Success != 0 || best.Scenario != "connect" || best.ErrorType != "proxy_status_502" {
			t.Fatalf("connect row must be the first failure (Down), got %+v", best)
		}
		findRedirect(t, probes)
	})
	t.Run("only the redirect", func(t *testing.T) {
		best, probes := ConnectBest(px, []Endpoint{redirEP}, 3*time.Second)
		if best.Success != 0 || best.ErrorType != "origin_status_301" {
			t.Fatalf("connect row must be the pre-option failure origin_status_301, got %+v", best)
		}
		findRedirect(t, probes)
	})
}

// The ledger serialization of a row is unchanged by this feature (frozen order).
func TestCanonicalUnchangedForRedirectRow(t *testing.T) {
	r := model.ProbeResult{
		TS: time.Unix(1763900000, 0).UTC(), Vantage: "v1", Package: "mobile",
		Scenario: "connect_probe", Proto: "http", Target: "detectportal.firefox.com:80",
		IPVersion: 4, Success: 1, ErrorType: ErrRedirectHTTPS,
		DialMS: 1, ConnectMS: 2, TTFBMS: 3, TotalMS: 4, Bytes: 5, ThroughputMbps: 0,
	}
	want := "1763900000|v1|mobile|connect_probe|http|detectportal.firefox.com:80|4|1|redirect_https|1|2|3|4|5|0.000"
	if got := r.Canonical(); got != want {
		t.Fatalf("Canonical changed:\n got %s\nwant %s", got, want)
	}
}

// Rule edge cases not covered above: IPv6 literal host, explicit non-443 port,
// userinfo without a password.
func TestHTTPSRedirectOKEdgeCases(t *testing.T) {
	cases := []struct {
		name, target, loc, reqPath string
		want                       bool
	}{
		{"ipv6 literal same host", "[::1]:80", "https://[::1]/path", "/path", true},
		{"ipv6 literal :443", "[::1]:80", "https://[::1]:443/path", "/path", true},
		{"ipv6 literal other host", "[::1]:80", "https://[::2]/path", "/path", false},
		{"explicit :8443", "example.com:80", "https://example.com:8443/path", "/path", false},
		{"userinfo no password", "example.com:80", "https://user@example.com/path", "/path", false},
	}
	for _, c := range cases {
		if got := httpsRedirectOK(301, c.loc, hostOnly(c.target), c.reqPath); got != c.want {
			t.Errorf("%s: httpsRedirectOK(301, %q, %q, %q) = %v, want %v", c.name, c.loc, hostOnly(c.target), c.reqPath, got, c.want)
		}
	}
}

// getOverTunnelLoc reports more than one Location header as errMultipleLocation
// (and no location), without turning it into a GET error.
func TestGetOverTunnelLocMultipleLocation(t *testing.T) {
	for _, c := range []struct {
		name    string
		locs    []string
		wantLoc string
		wantErr error
	}{
		{"none", nil, "", nil},
		{"one", []string{"https://a/x"}, "https://a/x", nil},
		{"two", []string{"https://a/x", "https://a/x"}, "", errMultipleLocation},
	} {
		t.Run(c.name, func(t *testing.T) {
			target := redirectOrigin(t, 301, c.locs...)
			conn, err := net.DialTimeout("tcp", target, 2*time.Second)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			_, _, _, status, loc, locErr, et := getOverTunnelLoc(conn, bufio.NewReader(conn), hostOnly(target), "/x", 2*time.Second)
			if et != "" || status != 301 || loc != c.wantLoc || locErr != c.wantErr {
				t.Fatalf("got status=%d loc=%q locErr=%v et=%q, want 301 %q %v \"\"", status, loc, locErr, et, c.wantLoc, c.wantErr)
			}
		})
	}
}

// Option OFF: a same-host https 301 is exactly the pre-option failure on both
// the connect row and its connect_probe row, and the connect row keeps the
// first sampled failure as Target. Fails if the option check is removed or
// inverted (the probe row would become success=1 redirect_https).
func TestConnectBestRedirectOptionOff(t *testing.T) {
	px := testProxy(t)
	var redirTarget string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://"+hostOnly(redirTarget)+"/success.txt")
		w.WriteHeader(301)
	}))
	defer srv.Close()
	redirTarget = strings.TrimPrefix(srv.URL, "http://")
	dead := "127.0.0.1:1"

	// Both in the always-probed "origin" group, so the sample order is the input order.
	redirEP := Endpoint{Target: redirTarget, Path: "/success.txt", Group: "origin"}
	deadEP := Endpoint{Target: dead, Path: "/", Group: "origin"}

	// Pre-option reference for the redirect target.
	ref := ConnectScenario(px, redirTarget, "/success.txt", 3*time.Second)
	if ref.Success != 0 || ref.ErrorType != "origin_status_301" {
		t.Fatalf("reference row = success=%d err=%q, want 0 origin_status_301", ref.Success, ref.ErrorType)
	}

	for _, c := range []struct {
		name       string
		eps        []Endpoint
		wantTarget string
		wantErr    string
	}{
		{"redirect first", []Endpoint{redirEP, deadEP}, redirTarget, "origin_status_301"},
		{"dead first", []Endpoint{deadEP, redirEP}, dead, "proxy_status_502"},
		{"redirect only", []Endpoint{redirEP}, redirTarget, "origin_status_301"},
	} {
		t.Run(c.name, func(t *testing.T) {
			best, probes := ConnectBest(px, c.eps, 3*time.Second)
			if best.Scenario != "connect" || best.Success != 0 || best.ErrorType != c.wantErr || best.Target != c.wantTarget {
				t.Fatalf("connect row = %+v, want success=0 %s target %s", best, c.wantErr, c.wantTarget)
			}
			found := false
			for _, p := range probes {
				if p.Target != redirTarget {
					continue
				}
				found = true
				if p.Scenario != "connect_probe" || p.Success != ref.Success || p.ErrorType != ref.ErrorType {
					t.Fatalf("redirect connect_probe row = %+v, want success=%d %s", p, ref.Success, ref.ErrorType)
				}
			}
			if !found {
				t.Fatalf("no connect_probe row for the redirect target in %+v", probes)
			}
		})
	}
}
