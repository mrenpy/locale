package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// send makes a request with the given headers, follows no redirect, and
// returns the response with its body read.
func (a *app) send(c *http.Client, method, path string, headers map[string]string, form url.Values) (*http.Response, string) {
	a.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, a.url+path, body)
	if err != nil {
		a.t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	still := *c
	still.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := still.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	return resp, string(page)
}

func TestSecurityHeaders(t *testing.T) {
	a := newApp(t, nil)
	for _, path := range []string{"/login", "/Game/russian", "/static/app.js"} {
		resp, _ := a.send(a.client, "GET", path, nil, nil)
		h := resp.Header
		csp := h.Get("Content-Security-Policy")
		if !strings.Contains(csp, "script-src 'self';") || !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "form-action 'self'") ||
			h.Get("X-Content-Type-Options") != "nosniff" || h.Get("X-Frame-Options") != "DENY" || h.Get("Referrer-Policy") != "same-origin" {
			t.Errorf("%s: headers %v", path, h)
		}
		// plain HTTP is not told to be HTTPS
		if h.Get("Strict-Transport-Security") != "" {
			t.Errorf("%s: HSTS over plain HTTP", path)
		}
	}
	// the pages run no inline script, which the policy would block
	for _, page := range []string{a.get("/Game/russian/2"), a.get("/admin/server"), a.get("/Game/settings")} {
		tags := regexp.MustCompile(`<script[^>]*>`).FindAllString(page, -1)
		if len(tags) == 0 {
			t.Fatalf("a page with no scripts at all:\n%s", page)
		}
		for _, tag := range tags {
			if !strings.Contains(tag, "src=") {
				t.Errorf("an inline script: %s", tag)
			}
		}
	}
	_, page := a.send(anonymous(), "GET", "/login", nil, nil)
	if !strings.Contains(page, `/static/theme.js?v=`) || !strings.Contains(page, `"allowEval":false`) {
		t.Errorf("the theme script or the htmx settings are missing")
	}

	a.srv.SetNetwork(Network{Secure: true})
	if resp, _ := a.send(a.client, "GET", "/login", nil, nil); resp.Header.Get("Strict-Transport-Security") != "max-age=31536000" {
		t.Errorf("HSTS over HTTPS: %q", resp.Header.Get("Strict-Transport-Security"))
	}
}

// Over HTTPS the session cookie is Secure and bound to this host by the
// __Host- prefix; a cookie by the plain name no longer logs anyone in.
func TestCookiesOverHTTPS(t *testing.T) {
	a := newApp(t, nil)
	// a translator: an admin over HTTPS would be sent to turn codes on first
	a.translator()
	login := url.Values{"username": {"bob"}, "password": {"test-pass"}}

	// plain HTTP, as at home: the plain name, no Secure
	resp, _ := a.send(anonymous(), "POST", "/login", nil, login)
	if c := resp.Header.Get("Set-Cookie"); !strings.HasPrefix(c, "sid=") || strings.Contains(c, "Secure") || !strings.Contains(c, "HttpOnly") {
		t.Errorf("session cookie over HTTP: %q", c)
	}

	a.srv.SetNetwork(Network{Secure: true})
	resp, _ = a.send(anonymous(), "POST", "/login", nil, login)
	sid := ""
	for _, c := range resp.Cookies() {
		if c.Name == "__Host-sid" {
			sid = c.Value
			if !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" || c.SameSite != http.SameSiteLaxMode {
				t.Errorf("session cookie over HTTPS: %+v", c)
			}
		}
	}
	if sid == "" {
		t.Fatalf("no __Host-sid: %v", resp.Header.Values("Set-Cookie"))
	}
	// the browser sends it back over HTTPS (the test client would not send a
	// Secure cookie over plain HTTP, so it is set by hand)
	if resp, _ := a.send(anonymous(), "GET", "/Game/russian", map[string]string{"Cookie": "__Host-sid=" + sid}, nil); resp.StatusCode != http.StatusOK {
		t.Errorf("a page with __Host-sid: HTTP %d", resp.StatusCode)
	}
	if resp, _ := a.send(anonymous(), "GET", "/Game/russian", map[string]string{"Cookie": "sid=" + sid}, nil); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("a page with the plain name: HTTP %d", resp.StatusCode)
	}
	// the one-off messages travel the same way
	resp, _ = a.send(anonymous(), "POST", "/login", nil, url.Values{"username": {"ann"}, "password": {"wrong"}})
	if c := resp.Header.Get("Set-Cookie"); !strings.HasPrefix(c, "__Host-flash=") || !strings.Contains(c, "Secure") {
		t.Errorf("flash cookie over HTTPS: %q", c)
	}
	// logging out clears the cookie it set
	resp, _ = a.send(anonymous(), "POST", "/logout", map[string]string{"Cookie": "__Host-sid=" + sid}, url.Values{})
	if c := resp.Header.Get("Set-Cookie"); !strings.HasPrefix(c, "__Host-sid=;") || !strings.Contains(c, "Max-Age=0") {
		t.Errorf("logout: %q", c)
	}
	if resp, _ := a.send(anonymous(), "GET", "/Game/russian", map[string]string{"Cookie": "__Host-sid=" + sid}, nil); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("the session lives on after logout: HTTP %d", resp.StatusCode)
	}
}

// A login made before the switch to HTTPS went over plain HTTP, where it
// could be read on the way: it ends at the first request over HTTPS.
func TestLoginsFromBeforeHTTPSEnd(t *testing.T) {
	a := newApp(t, nil)
	a.translator() // not an admin, who over HTTPS turns codes on first
	resp, _ := a.send(anonymous(), "POST", "/login", nil, url.Values{"username": {"bob"}, "password": {"test-pass"}})
	old := ""
	for _, c := range resp.Cookies() {
		if c.Name == "sid" {
			old = c.Value
		}
	}
	if old == "" {
		t.Fatal("no session over plain HTTP")
	}

	// the browser that holds it may never come back: it ends on the server,
	// at the switch, and whoever read the token on the way cannot use it
	if err := a.srv.SetNetwork(Network{Secure: true}); err != nil {
		t.Fatal(err)
	}
	if resp, _ := a.send(anonymous(), "GET", "/Game/russian", map[string]string{"Cookie": "__Host-sid=" + old}, nil); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("the old session still works: HTTP %d", resp.StatusCode)
	}
	// logins over HTTPS live on through restarts over HTTPS
	resp, _ = a.send(anonymous(), "POST", "/login", nil, url.Values{"username": {"bob"}, "password": {"test-pass"}})
	fresh := ""
	for _, c := range resp.Cookies() {
		if c.Name == "__Host-sid" {
			fresh = c.Value
		}
	}
	a.srv.SetNetwork(Network{Secure: true})
	if resp, _ := a.send(anonymous(), "GET", "/Game/russian", map[string]string{"Cookie": "__Host-sid=" + fresh}, nil); resp.StatusCode != http.StatusOK {
		t.Errorf("a login over HTTPS ended at a restart: HTTP %d", resp.StatusCode)
	}
}

// A new password ends the account's other sessions: whoever had the old
// password, or a session, is out. The browser that changed it stays in.
func TestNewPasswordEndsOtherSessions(t *testing.T) {
	a := newApp(t, nil)
	other := anonymous()
	a.fetch(other, "POST", "/login", url.Values{"username": {"ann"}, "password": {"test-pass"}})
	if code, _, _ := a.fetch(other, "GET", "/Game/russian", nil); code != http.StatusOK {
		t.Fatalf("the second session: HTTP %d", code)
	}
	page := a.post("/account", url.Values{"username": {"ann"}, "current_password": {"test-pass"}, "new_password": {"another-pass"}})
	if msg := flashOf(page); !strings.Contains(msg, "Вход на других устройствах завершён") {
		t.Errorf("message: %q", msg)
	}
	if code, _, _ := a.fetch(other, "GET", "/Game/russian", nil); code != http.StatusSeeOther {
		t.Errorf("the other session lives on: HTTP %d", code)
	}
	if code, _, _ := a.fetch(a.client, "GET", "/Game/russian", nil); code != http.StatusOK {
		t.Errorf("the session that changed the password ended: HTTP %d", code)
	}
	// a change of name alone leaves the sessions be
	a.fetch(other, "POST", "/login", url.Values{"username": {"ann"}, "password": {"another-pass"}})
	a.post("/account", url.Values{"username": {"ann2"}, "current_password": {"another-pass"}})
	if code, _, _ := a.fetch(other, "GET", "/Game/russian", nil); code != http.StatusOK {
		t.Errorf("a new name ended a session: HTTP %d", code)
	}
}

// Over HTTPS a one-off message comes back on the next page and is then
// forgotten: the cookie that deletes it must carry the same attributes.
func TestMessagesOverHTTPS(t *testing.T) {
	a := newApp(t, nil)
	a.srv.SetNetwork(Network{Secure: true})
	resp, _ := a.send(anonymous(), "POST", "/login", nil, url.Values{"username": {"ann"}, "password": {"wrong"}})
	var flash *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "__Host-flash" {
			flash = c
		}
	}
	if flash == nil {
		t.Fatalf("no message: %v", resp.Header.Values("Set-Cookie"))
	}
	resp, page := a.send(anonymous(), "GET", "/login", map[string]string{"Cookie": "__Host-flash=" + flash.Value}, nil)
	if !strings.Contains(page, "Неверное имя пользователя или пароль.") {
		t.Errorf("the message is not shown")
	}
	forgotten := false
	for _, c := range resp.Cookies() {
		forgotten = forgotten || (c.Name == "__Host-flash" && c.MaxAge < 0 && c.Secure && c.Path == "/")
	}
	if !forgotten {
		t.Errorf("the message is not forgotten the way browsers accept for __Host-: %v", resp.Header.Values("Set-Cookie"))
	}
}

// A form sent from another site's page is refused: that is what a forged
// request looks like. Pages of this site, and reading, go through.
func TestCrossSiteFormsRefused(t *testing.T) {
	a := newApp(t, nil)
	notes := url.Values{"about": {"Все на «ты»."}}

	resp, page := a.send(a.client, "POST", "/Game/context", map[string]string{"Sec-Fetch-Site": "cross-site"}, notes)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(page, "с чужого сайта") {
		t.Errorf("a form from another site: HTTP %d", resp.StatusCode)
	}
	if p, _ := a.db.ProjectBySlug("Game"); p.Notes != "" {
		t.Errorf("the forged form was saved")
	}
	// an older browser says where the page was by Origin alone
	if resp, _ := a.send(a.client, "POST", "/Game/context", map[string]string{"Origin": "https://evil.example"}, notes); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a form with a foreign Origin: HTTP %d", resp.StatusCode)
	}
	// so is logging someone in to an account of the attacker's
	if resp, _ := a.send(anonymous(), "POST", "/login", map[string]string{"Sec-Fetch-Site": "cross-site"}, url.Values{"username": {"ann"}, "password": {"test-pass"}}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a login from another site: HTTP %d", resp.StatusCode)
	}
	// reading is not changing: a link from elsewhere opens the page
	if resp, _ := a.send(a.client, "GET", "/Game/russian", map[string]string{"Sec-Fetch-Site": "cross-site"}, nil); resp.StatusCode != http.StatusOK {
		t.Errorf("a link from another site: HTTP %d", resp.StatusCode)
	}
	// the site's own pages
	if resp, _ := a.send(a.client, "POST", "/Game/context", map[string]string{"Sec-Fetch-Site": "same-origin"}, notes); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("a form of this site: HTTP %d", resp.StatusCode)
	}
	// behind a proxy that passes another Host, the public address is still this site
	a.srv.SetNetwork(Network{PublicOrigin: "https://locale.example.com"})
	if resp, _ := a.send(a.client, "POST", "/Game/context", map[string]string{"Origin": "https://locale.example.com"}, notes); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("a form from the public address: HTTP %d", resp.StatusCode)
	}
}

func TestClientAddress(t *testing.T) {
	a := newApp(t, nil)
	proxies, err := ParseProxies("127.0.0.1, ::1, 10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	ip := func(remote string, xff ...string) string {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		for _, v := range xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		return a.srv.clientIP(r).String()
	}

	// no proxy trusted: whoever is connected, whatever they write
	if got := ip("203.0.113.7:5000", "1.2.3.4"); got != "203.0.113.7" {
		t.Errorf("no proxy: %s", got)
	}
	a.srv.SetNetwork(Network{TrustedProxies: proxies})
	for _, c := range []struct {
		remote string
		xff    []string
		want   string
	}{
		{"203.0.113.7:5000", []string{"1.2.3.4"}, "203.0.113.7"},                // not through the proxy: the header is the client's own
		{"127.0.0.1:5000", []string{"198.51.100.2"}, "198.51.100.2"},            // through Caddy on this machine
		{"[::1]:5000", []string{"198.51.100.2"}, "198.51.100.2"},                // the same over IPv6
		{"127.0.0.1:5000", []string{"6.6.6.6, 198.51.100.2"}, "198.51.100.2"},   // what the client wrote in itself is not believed
		{"127.0.0.1:5000", []string{"198.51.100.2, 10.1.2.3"}, "198.51.100.2"},  // two proxies of ours
		{"127.0.0.1:5000", []string{"6.6.6.6", "198.51.100.2"}, "198.51.100.2"}, // the header given twice
		{"127.0.0.1:5000", []string{"[2001:db8::5]:443"}, "2001:db8::5"},        // with a port
		{"127.0.0.1:5000", []string{"::ffff:198.51.100.2"}, "198.51.100.2"},     // IPv4 written as IPv6
		{"127.0.0.1:5000", []string{`fe80::1%x user="root"`}, "fe80::1"},        // a zone is any text: left out of ip= in the log
		{"127.0.0.1:5000", []string{"garbage"}, "127.0.0.1"},                    // unreadable: the proxy itself
		{"127.0.0.1:5000", nil, "127.0.0.1"},                                    // a request from this machine
	} {
		if got := ip(c.remote, c.xff...); got != c.want {
			t.Errorf("from %s, X-Forwarded-For %q: %s, want %s", c.remote, c.xff, got, c.want)
		}
	}
	if _, err := ParseProxies("10.0.0.0/8, caddy"); err == nil {
		t.Errorf("a word for a proxy was accepted")
	}
	if p, _ := ParseProxies("::1"); len(p) != 1 || p[0] != netip.MustParsePrefix("::1/128") {
		t.Errorf("one address: %v", p)
	}
}

func TestPublicURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://locale.example.com":        "https://locale.example.com",
		"https://locale.example.com/":       "https://locale.example.com",
		" https://locale.example.com:8443 ": "https://locale.example.com:8443",
		"http://192.168.1.5:8080":           "http://192.168.1.5:8080",
	} {
		if got, _, err := ParsePublicURL(raw); err != nil || got != want {
			t.Errorf("%q: %q, %v", raw, got, err)
		}
	}
	if _, secure, _ := ParsePublicURL("https://x.example"); !secure {
		t.Errorf("https is not secure")
	}
	for _, raw := range []string{"locale.example.com", "ftp://x.example", "https://", "https://x.example/locale", "https://x.example/?a=1", "https://u:p@x.example"} {
		if _, _, err := ParsePublicURL(raw); err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
}
