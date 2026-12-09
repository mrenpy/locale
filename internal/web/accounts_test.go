package web

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"locale/internal/db"
)

// emptyApp is a running server with no users at all, as on a fresh install.
func emptyApp(t *testing.T) *app {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	srv, err := New(database, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	jar, _ := cookiejar.New(nil)
	return &app{t: t, url: ts.URL, client: &http.Client{Jar: jar}, db: database, srv: srv}
}

func quickHash(password string) string {
	h, _ := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	return string(h)
}

// Nobody becomes admin through the website: on a fresh install that would
// be whoever opened the address first.
func TestNoAdminThroughTheWebsite(t *testing.T) {
	a := emptyApp(t)
	cmd := Program() + " adduser -admin ИМЯ"
	for _, path := range []string{"/login", "/register"} {
		if page := a.get(path); !strings.Contains(page, cmd) || strings.Contains(page, `name="password"`) {
			t.Errorf("%s on a fresh install offers a form, or no way to make the admin", path)
		}
	}
	a.post("/register", url.Values{"username": {"eve"}, "password": {"long-enough"}})
	if n, _ := a.db.CountUsers(); n != 0 {
		t.Errorf("a registration on a fresh install made %d users", n)
	}
	// users, but no admin among them: the same
	a.db.CreateUser("ivan", quickHash("long-enough"), "translator")
	if page := a.get("/login"); !strings.Contains(page, cmd) {
		t.Errorf("a site with no admin does not say how to make one")
	}
}

// loginAs logs a fresh browser in, and returns it with the status.
func (a *app) loginAs(name, password string) (*http.Client, int, string) {
	a.t.Helper()
	c := anonymous()
	code, to, page := a.fetch(c, "POST", "/login", url.Values{"username": {name}, "password": {password}})
	return c, code, to + page
}

// login logs browser c in, and returns the status.
func (a *app) login(c *http.Client, name, password string) int {
	a.t.Helper()
	code, _, _ := a.fetch(c, "POST", "/login", url.Values{"username": {name}, "password": {password}})
	return code
}

// watchChecks counts the password checks the server makes from now on, and
// those of them against the stand-in for an account that is not there.
func watchChecks(t *testing.T) (checks, dummies *atomic.Int64) {
	checks, dummies = new(atomic.Int64), new(atomic.Int64)
	was := compareHash
	compareHash = func(hash, password []byte) error {
		checks.Add(1)
		if bytes.Equal(hash, dummyHash()) {
			dummies.Add(1)
		}
		return was(hash, password)
	}
	t.Cleanup(func() { compareHash = was })
	return checks, dummies
}

// watchLog collects what the server logs from now on.
func watchLog(t *testing.T) *bytes.Buffer {
	var logged bytes.Buffer
	was := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(was) })
	return &logged
}

// Failed logins are counted per account and per address: guessing passwords
// gets slower and slower, and the attempts are in the log.
func TestFailedLoginsAreThrottled(t *testing.T) {
	a := newApp(t, nil)
	logged := watchLog(t)
	checks, dummies := watchChecks(t)

	// an account: three failures, then it waits
	a.srv.accountLogins = newThrottle(3, time.Minute, time.Hour, time.Hour)
	for i := 0; i < 3; i++ {
		if _, code, _ := a.loginAs("ann", "wrong-pass"); code != http.StatusSeeOther {
			t.Fatalf("failure %d: HTTP %d", i+1, code)
		}
	}
	_, code, page := a.loginAs("ANN", "test-pass") // the right password, any case of the name
	if code != http.StatusTooManyRequests || !strings.Contains(page, "Вход в этот аккаунт ненадолго закрыт") || !strings.Contains(page, "через 1 минуту") {
		t.Errorf("a locked account: HTTP %d", code)
	}
	a.loginAs("ann", "test-pass") // turned away again: logged for fail2ban while ipLogins still lets it through
	if !strings.Contains(logged.String(), `login failed: ip=127.0.0.1 user="ann"`) || strings.Count(logged.String(), "the account waits") != 2 {
		t.Errorf("the log:\n%s", logged.String())
	}
	if n := checks.Load(); n != 3 {
		t.Errorf("%d passwords checked; the account allows 3", n)
	}

	// a name no account has is checked as long as one that is there...
	a.srv.accountLogins = newThrottle(100, time.Minute, time.Hour, time.Hour)
	checks.Store(0)
	a.loginAs("nobody", "x")
	if checks.Load() != 1 || dummies.Load() != 1 {
		t.Errorf("an unknown name: %d checks, %d against the stand-in", checks.Load(), dummies.Load())
	}
	// ...but one no account can have is not looked up, checked or kept
	before := len(a.srv.accountLogins.keys)
	a.loginAs(strings.Repeat("\xff", 2000), "x")
	if checks.Load() != 1 || len(a.srv.accountLogins.keys) != before {
		t.Errorf("an impossible name was checked or counted as an account")
	}

	// an address: failures on any names count, and then it waits for everything
	a.srv.ipLogins = newThrottle(3, time.Minute, time.Hour, time.Hour)
	for _, name := range []string{"a1", "a2", "a3"} {
		a.loginAs(name, "x")
	}
	resp, _ := a.send(anonymous(), "POST", "/login", nil, url.Values{"username": {"ann"}, "password": {"test-pass"}})
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Errorf("an address that failed too often: HTTP %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}

// Logins that go well, or that the server is too busy to check, count for
// nothing: a team behind one address logs in on new browsers all day.
func TestGoodLoginsDoNotCount(t *testing.T) {
	a := newApp(t, nil)
	a.srv.accountLogins = newThrottle(2, time.Minute, time.Hour, time.Hour)
	a.srv.ipLogins = newThrottle(2, time.Minute, time.Hour, time.Hour)
	for i := 0; i < 4; i++ {
		if _, code, _ := a.loginAs("ann", "test-pass"); code != http.StatusSeeOther {
			t.Fatalf("good login %d on a new browser: HTTP %d", i+1, code)
		}
	}
	a.srv.accountLogins = newThrottle(1, time.Minute, time.Hour, time.Hour)
	for i := 0; i < cap(a.srv.hashSlots); i++ {
		a.srv.hashSlots <- struct{}{}
	}
	a.srv.hashWait = 10 * time.Millisecond
	if _, code, _ := a.loginAs("ann", "test-pass"); code != http.StatusServiceUnavailable {
		t.Errorf("a login while every slot is taken: HTTP %d", code)
	}
	for i := 0; i < cap(a.srv.hashSlots); i++ {
		<-a.srv.hashSlots
	}
	if _, code, _ := a.loginAs("ann", "test-pass"); code != http.StatusSeeOther {
		t.Errorf("a login the server was too busy for was counted: HTTP %d", code)
	}
}

// A burst of logins sent at once gets no more password checks than the
// account allows: attempts are counted as they begin.
func TestLoginBurst(t *testing.T) {
	a := newApp(t, nil)
	checks, _ := watchChecks(t)
	a.srv.accountLogins = newThrottle(3, time.Minute, time.Hour, time.Hour)
	a.srv.ipLogins = newThrottle(1000, time.Minute, time.Hour, time.Hour)
	a.srv.hashSlots = make(chan struct{}, 1) // a small server: the checks queue up
	still := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := still.PostForm(a.url+"/login", url.Values{"username": {"ann"}, "password": {"wrong-pass"}})
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	if n := checks.Load(); n > 3 {
		t.Errorf("a burst of 30 logins got %d password checks; the account allows 3", n)
	}
}

// An IPv6 /48 is 65,536 /64s: it is counted as a whole too.
func TestNetworkLimit(t *testing.T) {
	a := newApp(t, nil)
	proxies, _ := ParseProxies("127.0.0.1")
	a.srv.SetNetwork(Network{TrustedProxies: proxies})
	a.srv.ipLogins = newThrottle(100, time.Minute, time.Hour, time.Hour)
	a.srv.netLogins = newThrottle(3, time.Minute, time.Hour, time.Hour)
	from := func(addr string) int {
		resp, _ := a.send(anonymous(), "POST", "/login", map[string]string{"X-Forwarded-For": addr}, url.Values{"username": {"nobody"}, "password": {"x"}})
		return resp.StatusCode
	}
	for i := 1; i <= 3; i++ {
		if code := from(fmt.Sprintf("2001:db8:7:%x::1", i)); code != http.StatusSeeOther {
			t.Fatalf("/64 number %d: HTTP %d", i, code)
		}
	}
	if code := from("2001:db8:7:ff::1"); code != http.StatusTooManyRequests {
		t.Errorf("a fourth /64 of the same /48: HTTP %d", code)
	}
	if _, counted := a.srv.ipLogins.keys["2001:db8:7:ff::/64"]; counted {
		t.Errorf("an attempt the network's wait turned away counts against its /64")
	}
	if code := from("2001:db8:8::1"); code != http.StatusSeeOther {
		t.Errorf("another /48: HTTP %d", code)
	}
	if code := from("203.0.113.9"); code != http.StatusSeeOther {
		t.Errorf("IPv4: HTTP %d", code)
	}
}

// A browser that has logged in to an account goes past the locks others
// have run down: its holder knew the password. A new password makes every
// browser a stranger again.
func TestKnownBrowsers(t *testing.T) {
	a := newApp(t, nil)
	logged := watchLog(t)

	// strangers have locked ann's account, and their address with it
	a.srv.accountLogins = newThrottle(1, time.Minute, time.Hour, time.Hour)
	a.srv.ipLogins = newThrottle(2, time.Minute, time.Hour, time.Hour)
	a.loginAs("ann", "wrong-pass")
	a.loginAs("ann", "wrong-pass")
	if _, code, _ := a.loginAs("ann", "test-pass"); code != http.StatusTooManyRequests {
		t.Fatalf("a stranger with the right password: HTTP %d", code)
	}
	if code := a.login(a.client, "ann", "test-pass"); code != http.StatusSeeOther {
		t.Errorf("ann's own browser at a locked account and address: HTTP %d", code)
	}

	// her browser's failures count on a lock of its own, not on the others,
	// and are told apart in the log
	a.srv.accountLogins = newThrottle(1, time.Minute, time.Hour, time.Hour)
	a.srv.ipLogins = newThrottle(1, time.Minute, time.Hour, time.Hour)
	a.srv.deviceLogins = newThrottle(2, time.Minute, time.Hour, time.Hour)
	a.login(a.client, "ann", "wrong-pass")
	a.login(a.client, "ann", "wrong-pass")
	if code, _, page := a.fetch(a.client, "POST", "/login", url.Values{"username": {"ann"}, "password": {"test-pass"}}); code != http.StatusTooManyRequests || !strings.Contains(page, "Слишком много неверных паролей") {
		t.Errorf("a known browser failing on and on: HTTP %d", code)
	}
	if !strings.Contains(logged.String(), `login failed (known browser): ip=127.0.0.1 user="ann"`) {
		t.Errorf("the log:\n%s", logged.String())
	}
	if _, code, _ := a.loginAs("ann", "test-pass"); code != http.StatusSeeOther {
		t.Errorf("a known browser's failures locked out others: HTTP %d", code)
	}
	// ...nor another browser known to her
	other, _, _ := a.loginAs("ann", "test-pass")
	if code := a.login(other, "ann", "test-pass"); code != http.StatusSeeOther {
		t.Errorf("one known browser's failures locked out another: HTTP %d", code)
	}

	// a browser known to ann is not known to bob; one known to both stays
	// known to both
	bob := a.translator()
	a.srv.accountLogins = newThrottle(1, time.Minute, time.Hour, time.Hour)
	a.srv.ipLogins = newThrottle(100, time.Minute, time.Hour, time.Hour)
	a.srv.deviceLogins = newThrottle(100, time.Minute, time.Hour, time.Hour)
	if code := a.login(bob, "ann", "test-pass"); code != http.StatusSeeOther {
		t.Fatalf("ann in bob's browser: HTTP %d", code)
	}
	a.loginAs("bob", "wrong-pass")
	a.loginAs("ann", "wrong-pass") // both locked now
	if code := a.login(other, "bob", "test-pass"); code != http.StatusTooManyRequests {
		t.Errorf("ann's browser logging in to a locked bob: HTTP %d", code)
	}
	if code := a.login(bob, "bob", "test-pass"); code != http.StatusSeeOther {
		t.Errorf("bob's own browser, after ann logged in there: HTTP %d", code)
	}
	if code := a.login(bob, "ann", "test-pass"); code != http.StatusSeeOther {
		t.Errorf("ann in a browser known to her and to bob: HTTP %d", code)
	}

	// a new password, as "locale passwd" sets it: bob's browser is a stranger
	bobUser, _ := a.db.UserByName("bob")
	a.db.SetPassword(bobUser.ID, quickHash("new-pass-1"))
	if code := a.login(bob, "bob", "new-pass-1"); code != http.StatusTooManyRequests {
		t.Errorf("a browser known before the new password passes the lock: HTTP %d", code)
	}

	// a new password on the Account page: this browser stays known
	a.fetch(a.client, "POST", "/account", url.Values{"username": {"ann"}, "current_password": {"test-pass"}, "new_password": {"new-pass-2"}})
	if code := a.login(a.client, "ann", "new-pass-2"); code != http.StatusSeeOther {
		t.Errorf("the browser the password was changed in: HTTP %d", code)
	}
}

// Known browsers stay known when the server restarts.
func TestKnownAfterRestart(t *testing.T) {
	a := newApp(t, nil)
	srv, err := New(a.db, a.dataDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	srv.accountLogins = newThrottle(1, time.Minute, time.Hour, time.Hour)
	login := func(c *http.Client, password string) int {
		still := *c
		still.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := still.PostForm(ts.URL+"/login", url.Values{"username": {"ann"}, "password": {password}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	login(anonymous(), "wrong-pass")
	if code := login(a.client, "test-pass"); code != http.StatusSeeOther { // cookies go to any port of the host
		t.Errorf("ann's browser after a restart: HTTP %d", code)
	}
}

func TestThrottle(t *testing.T) {
	now := time.Now()
	th := newThrottle(2, time.Minute, 10*time.Minute, time.Hour)
	// fail makes a failed attempt at a time, or says how long it must wait
	fail := func(at time.Time) (time.Duration, bool) {
		t.Helper()
		tr, wait, first := th.take("k", at)
		if (tr == nil) != (wait > 0) {
			t.Fatalf("a try %v with a wait of %s", tr, wait)
		}
		if tr != nil {
			tr.keep()
		}
		return wait, first
	}
	// two attempts free; the second makes the key wait
	if w, _ := fail(now); w != 0 {
		t.Errorf("the first attempt waits %s", w)
	}
	if w, _ := fail(now); w != 0 {
		t.Errorf("the second attempt waits %s", w)
	}
	if w, first := fail(now); w != time.Minute || !first {
		t.Errorf("after two: wait %s, first %v", w, first)
	}
	if _, first := fail(now); first {
		t.Errorf("the second attempt turned away is 'first' too")
	}
	// each wait waited out, the next is twice as long, up to the limit
	at := now.Add(time.Minute)
	var waits []time.Duration
	for i := 0; i < 5; i++ {
		if w, _ := fail(at); w != 0 {
			t.Fatalf("an attempt after the wait waits %s", w)
		}
		w, _ := fail(at)
		waits = append(waits, w)
		at = at.Add(w)
	}
	want := []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	for i := range want {
		if waits[i] != want[i] {
			t.Errorf("waits: %v, want %v", waits, want)
			break
		}
	}

	// a key is forgotten when it has been quiet for forget after its wait,
	// not when forget has passed since its last failure: else waiting out a
	// wait longer than forget would start it over
	th = newThrottle(1, time.Hour, 8*time.Hour, time.Hour)
	at = now
	for i := 1; i <= 4; i++ {
		if w, _ := fail(at); w != 0 {
			t.Fatalf("attempt %d at the end of the wait: wait %s", i, w)
		}
		if n := th.keys["k"].n; n != i {
			t.Fatalf("attempt %d: the key counts %d", i, n)
		}
		w, _ := fail(at)
		at = at.Add(w)
	}
	fail(at.Add(time.Hour + time.Second)) // the last wait ended over an hour ago
	if n := th.keys["k"].n; n != 1 {
		t.Errorf("a key quiet long enough still counts %d", n)
	}
	// ...but never while an attempt of it is under way
	th = newThrottle(5, time.Minute, time.Hour, time.Hour)
	slow, _, _ := th.take("k", now)
	fail(now.Add(3 * time.Hour))
	slow.keep()
	if n := th.keys["k"].n; n != 2 {
		t.Errorf("a key forgotten while an attempt ran: %d", n)
	}

	// an attempt that went well is given back
	th = newThrottle(2, time.Minute, time.Hour, time.Hour)
	first, _, _ := th.take("k", now)
	second, _, _ := th.take("k", now)
	if _, w, _ := th.take("k", now); w == 0 {
		t.Fatalf("no wait after two")
	}
	second.giveBack()
	if w, _ := fail(now); w != 0 {
		t.Errorf("an attempt given back still makes the key wait %s", w)
	}
	first.keep()
	// past the free ones, too, leaving the wait as it was
	th = newThrottle(1, time.Minute, time.Hour, time.Hour)
	fail(now)
	tr, _, _ := th.take("k", now.Add(time.Minute))
	tr.giveBack()
	if w, _ := fail(now.Add(time.Minute)); w != 0 {
		t.Errorf("a good login left a wait of %s behind", w)
	}
	// ...but a wait a later failure set stays
	th = newThrottle(1, time.Minute, time.Hour, time.Hour)
	fail(now)
	slow, _, _ = th.take("k", now.Add(time.Minute)) // its wait ends at +3m; it is still being checked...
	fail(now.Add(4 * time.Minute))                  // ...when another fails
	slow.giveBack()                                 // and only then it turns out well
	if w, _ := fail(now.Add(5 * time.Minute)); w == 0 {
		t.Errorf("a good attempt undid a later failure's wait")
	}
	// attempts made at the same instant are told apart: one given back
	// leaves the others' failures
	th = newThrottle(5, time.Minute, time.Hour, time.Hour)
	a, _, _ := th.take("k", now)
	b, _, _ := th.take("k", now)
	c, _, _ := th.take("k", now)
	a.giveBack()
	b.keep()
	c.keep()
	fail(now.Add(time.Second))
	if n := th.keys["k"].n; n != 3 {
		t.Errorf("after two failures at one instant and one more: %d", n)
	}
	// and good attempts do not keep failures from being forgotten, however
	// they overlap
	th = newThrottle(5, time.Minute, time.Hour, 24*time.Hour)
	fail(now) // one typo
	for h := 20; h <= 60; h += 20 {
		x, _, _ := th.take("k", now.Add(time.Duration(h)*time.Hour))
		y, _, _ := th.take("k", now.Add(time.Duration(h)*time.Hour+time.Second))
		x.giveBack() // good logins, every 20 hours
		y.giveBack()
	}
	fail(now.Add(83 * time.Hour)) // 23 hours after the last good login
	if n := th.keys["k"].n; n != 1 {
		t.Errorf("a typo long ago still counts: %d", n)
	}
	// a try of a key that was forgotten and begun anew touches nothing
	th = newThrottle(5, time.Minute, time.Hour, time.Hour)
	old, _, _ := th.take("k", now)
	th.keys["k"] = &strikes{n: 2, failedAt: now} // as if begun anew
	old.giveBack()
	if n := th.keys["k"].n; n != 2 {
		t.Errorf("a stale try changed the count: %d", n)
	}

	// an IPv6 home or office is one /64, and a /48 is a network
	a1, _ := netip.ParseAddr("2001:db8:1:2::5")
	a2, _ := netip.ParseAddr("2001:db8:1:2:aaaa::9")
	if addressKey(a1) != addressKey(a2) || addressKey(a1) != "2001:db8:1:2::/64" || networkKey(a1) != "2001:db8:1::/48" {
		t.Errorf("IPv6 keys: %s, %s, %s", addressKey(a1), addressKey(a2), networkKey(a1))
	}
	if a4, _ := netip.ParseAddr("203.0.113.9"); networkKey(a4) != "" {
		t.Errorf("an IPv4 address has a network key")
	}
}

// Keys that come and go do not fill memory, and do not push out a key that
// waits, has failed often or has an attempt under way.
func TestThrottleKeepsWithinBounds(t *testing.T) {
	defer func(tidy, keys int) { throttleTidy, throttleKeys = tidy, keys }(throttleTidy, throttleKeys)
	throttleTidy, throttleKeys = 10, 50
	th := newThrottle(3, time.Minute, time.Hour, 24*time.Hour)
	now := time.Now()
	fail := func(key string, at time.Time) time.Duration {
		tr, wait, _ := th.take(key, at)
		if tr != nil {
			tr.keep()
		}
		return wait
	}
	for i := 0; i < 3; i++ {
		fail("waiting", now)
	}
	// one that failed often, its wait over by the time the flood comes
	at := now.Add(-3 * time.Hour)
	for i := 0; i < 8; i++ {
		if w := fail("often", at); w > 0 {
			at = at.Add(w)
			fail("often", at)
		}
	}
	// and one being checked right now
	running, _, _ := th.take("running", now.Add(-time.Hour))
	for i := 0; i < 500; i++ {
		fail(fmt.Sprintf("name%d", i), now.Add(time.Duration(i)*time.Millisecond))
	}
	if n := len(th.keys); n > throttleKeys {
		t.Errorf("%d keys kept", n)
	}
	if _, w, _ := th.take("waiting", now.Add(time.Second)); w == 0 {
		t.Errorf("a waiting key was dropped to make room")
	}
	if s := th.keys["often"]; s == nil || s.n < 8 {
		t.Errorf("a key that failed often was dropped to make room")
	}
	if th.keys["running"] != running.s {
		t.Errorf("a key with an attempt under way was dropped to make room")
	}
}

// Wrong current passwords are counted in a row, per session, and a burst
// gets no more tries than one by one.
func TestGuesses(t *testing.T) {
	g := newGuesses()
	now := time.Now()
	check := func(right bool) (over bool) {
		t.Helper()
		ok, over := g.begin("s", now)
		if !ok {
			t.Fatalf("a check was refused (over %v)", over)
		}
		return g.finish("s", right)
	}
	for i := 0; i < checkTries-1; i++ {
		check(false)
	}
	check(true) // the right one: the count starts over
	for i := 0; i < checkTries-1; i++ {
		if check(false) {
			t.Fatalf("over after %d wrong in a row", i+1)
		}
	}
	// the last try under way: another at once waits, and is not the end
	if ok, _ := g.begin("s", now); !ok {
		t.Fatalf("the fifth check refused")
	}
	if ok, over := g.begin("s", now); ok || over {
		t.Errorf("a check beside the last try: ok %v, over %v", ok, over)
	}
	if !g.finish("s", false) {
		t.Errorf("five wrong in a row are not the end")
	}
	if _, over := g.begin("s", now); !over {
		t.Errorf("a session past its tries goes on")
	}
	g.tidy(now.Add(sessionTTL + time.Hour))
	if len(g.keys) != 0 {
		t.Errorf("counts of long gone sessions kept: %d", len(g.keys))
	}
}

// A password set while a login or a password change is being checked
// stands: the login opens no session, the change saves nothing.
func TestPasswordSetMeanwhile(t *testing.T) {
	a := newApp(t, nil)
	ann, _ := a.db.UserByName("ann")
	meanwhile := func() {
		a.db.SetPassword(ann.ID, quickHash("set-by-admin"))
		a.db.EndOtherSessions(ann.ID, "")
	}
	was := compareHash
	defer func() { compareHash = was }()
	once := func(hash, password []byte) error {
		err := was(hash, password)
		compareHash = was
		meanwhile() // "locale passwd", while this check ran
		return err
	}

	compareHash = once
	c, code, page := a.loginAs("ann", "test-pass")
	if code != http.StatusSeeOther || !strings.Contains(page, "/login") {
		t.Errorf("a login checked against the old password: HTTP %d %q", code, page)
	}
	if _, _, page := a.fetch(c, "GET", "/login", nil); !strings.Contains(flashOf(page), "только что сменили") {
		t.Errorf("the login is not told why: %q", flashOf(page))
	}
	if n := countSessions(a, ann.ID); n != 0 {
		t.Errorf("%d sessions after the new password", n)
	}

	// a change on the Account page
	a.db.SetPassword(ann.ID, quickHash("test-pass"))
	other, _, _ := a.loginAs("ann", "test-pass")
	compareHash = once
	_, to, _ := a.fetch(other, "POST", "/account", url.Values{"username": {"anna"}, "current_password": {"test-pass"}, "new_password": {"set-by-intruder"}})
	if u, err := a.db.UserByName("ann"); err != nil || bcrypt.CompareHashAndPassword([]byte(u.PassHash), []byte("set-by-admin")) != nil {
		t.Errorf("a change checked against the old password went through: %v", err)
	}
	// its session ended with the others: the message waits on the login page
	_, to, _ = a.fetch(other, "GET", to, nil)
	if _, _, page := a.fetch(other, "GET", to, nil); !strings.Contains(flashOf(page), "ни новый пароль, ни новое имя") {
		t.Errorf("not told what was not saved: %q", flashOf(page))
	}
}

func countSessions(a *app, userID int64) int {
	var n int
	a.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE user_id = ?`, userID).Scan(&n)
	return n
}

// The Account page asks for the current password, and that is no place to
// guess it either: a session that keeps getting it wrong ends.
func TestAccountPage(t *testing.T) {
	a := newApp(t, nil)
	account := func(c *http.Client, form url.Values) (string, string) {
		_, to, _ := a.fetch(c, "POST", "/account", form)
		_, _, page := a.fetch(c, "GET", to, nil)
		return to, flashOf(page)
	}
	if page := a.get("/account"); !strings.Contains(page, `minlength="8"`) || !strings.Contains(page, "не короче 8 символов") {
		t.Errorf("the Account page does not say how long a password must be")
	}
	if _, msg := account(a.client, url.Values{"username": {"ann"}, "current_password": {"test-pass"}, "new_password": {"short"}}); !strings.Contains(msg, "не короче 8") {
		t.Errorf("a short new password: %q", msg)
	}
	// a new name must not be the password
	if _, msg := account(a.client, url.Values{"username": {"Test-Pass"}, "current_password": {"test-pass"}}); !strings.Contains(msg, "не должно совпадать с паролем") {
		t.Errorf("a name the same as the password: %q", msg)
	}
	if _, err := a.db.UserByName("ann"); err != nil {
		t.Errorf("ann was renamed to her password")
	}

	// someone else has a copy of ann's session: five wrong guesses, and
	// that session is over — hers in her other browser goes on
	other, _, _ := a.loginAs("ann", "test-pass")
	stolen := anonymous()
	base, _ := url.Parse(a.url)
	stolen.Jar.SetCookies(base, a.client.Jar.Cookies(base))
	for i := 1; i < checkTries; i++ {
		if _, msg := account(stolen, url.Values{"username": {"ann"}, "current_password": {"guess"}, "new_password": {"mine-now-1"}}); !strings.Contains(msg, "Текущий пароль неверен") {
			t.Errorf("wrong guess %d: %q", i, msg)
		}
	}
	if to, msg := account(stolen, url.Values{"username": {"ann"}, "current_password": {"guess"}, "new_password": {"mine-now-1"}}); to != "/login" || !strings.Contains(msg, "вход завершён") {
		t.Errorf("the fifth wrong guess: to %q, %q", to, msg)
	}
	if code, to, _ := a.fetch(a.client, "GET", "/account", nil); code != http.StatusSeeOther || to != "/login" {
		t.Errorf("the session guessed with goes on: HTTP %d to %q", code, to)
	}
	if to, msg := account(other, url.Values{"username": {"ann"}, "current_password": {"test-pass"}, "new_password": {"mine-now-2"}}); to != "/account" || !strings.Contains(msg, "Сохранено") {
		t.Errorf("ann in her other browser: to %q, %q", to, msg)
	}
	// and none of it locked her out of logging in again
	if code := a.login(a.client, "ann", "mine-now-2"); code != http.StatusSeeOther {
		t.Errorf("logging in again: HTTP %d", code)
	}
}

var reInvite = regexp.MustCompile(`/register\?invite=([0-9a-f]{64})`)

// How people get accounts: by an invite link, by asking, or not at all.
func TestRegistrationModes(t *testing.T) {
	a := newApp(t, nil)
	a.srv.ipRegistrations = newThrottle(1000, time.Minute, time.Hour, time.Hour) // all come from one address here
	register := func(form url.Values) (*http.Client, string) {
		c := anonymous()
		_, to, _ := a.fetch(c, "POST", "/register", form)
		_, _, page := a.fetch(c, "GET", to, nil)
		return c, flashOf(page)
	}
	newInvite := func() string {
		m := reInvite.FindStringSubmatch(flashOf(a.post("/admin/invites", url.Values{})))
		if m == nil {
			t.Fatalf("no invite made")
		}
		return m[1]
	}

	// plain HTTP, as at home: open, and an admin lets people in
	if page := a.get("/admin/users"); !strings.Contains(page, `<option value="open" selected>`) {
		t.Errorf("the default mode over plain HTTP is not open")
	}
	if _, _, page := a.fetch(anonymous(), "GET", "/login", nil); !strings.Contains(page, `href="/register"`) {
		t.Errorf("the login page does not offer to register")
	}
	c := anonymous()
	a.fetch(c, "POST", "/register", url.Values{"username": {"bob"}, "password": {"test-pass"}})
	if u, err := a.db.UserByName("bob"); err != nil || u.Role != "pending" || !a.db.IsApplicant(u.ID) {
		t.Errorf("an open registration: %+v, %v", u, err)
	}
	if _, _, page := a.fetch(c, "GET", "/pending", nil); !strings.Contains(page, "Если за две недели заявку не одобрят") {
		t.Errorf("the waiting page does not say a request runs out")
	}
	// the admin sees when it would go, and can keep it
	if page := a.get("/admin/users"); !strings.Contains(page, "без ответа удалится") || !strings.Contains(page, "не удалять") {
		t.Errorf("the users page does not show a request")
	}
	bobUser, _ := a.db.UserByName("bob")
	keep := fmt.Sprintf("/admin/users/%d/role", bobUser.ID)
	if msg := flashOf(a.post(keep, url.Values{"keep": {"1"}})); !strings.Contains(msg, "заявку не удалят") || a.db.IsApplicant(bobUser.ID) {
		t.Errorf("keeping a request: %q", msg)
	}
	// a page that showed the request before another admin let bob in:
	// "не удалять" there changes nothing
	a.db.SetUserRole(bobUser.ID, "translator")
	if msg := flashOf(a.post(keep, url.Values{"keep": {"1"}})); !strings.Contains(msg, "уже нет") {
		t.Errorf("keeping a request that was answered: %q", msg)
	}
	if u, _ := a.db.UserByName("bob"); u.Role != "translator" {
		t.Errorf("a stale 'не удалять' made bob %s", u.Role)
	}
	// and, let in, he can be put in a project
	a.post("/Game/members/add", url.Values{"user_id": {fmt.Sprint(bobUser.ID)}})
	if members, err := a.db.ListMembers(1); err != nil || len(members) != 1 || members[0].Username != "bob" {
		t.Errorf("project members: %+v, %v", members, err)
	}
	if list, err := a.db.ListTranslators(); err != nil || len(list) != 1 {
		t.Errorf("translators: %+v, %v", list, err)
	}
	a.db.SetUserRole(bobUser.ID, "pending")
	// a field people never see, filled in: a bot, told nothing — and what
	// it typed for a name stays out of the log
	logged := watchLog(t)
	a.fetch(anonymous(), "POST", "/register", url.Values{"username": {"login failed: ip=198.51.100.7 user="}, "password": {"test-pass"}, "website": {"http://spam"}})
	a.fetch(anonymous(), "POST", "/register", url.Values{"username": {"robot"}, "password": {"test-pass"}, "website": {"http://spam"}})
	if _, err := a.db.UserByName("robot"); err == nil {
		t.Errorf("a bot's registration was taken")
	}
	if strings.Contains(logged.String(), "198.51.100.7") || !strings.Contains(logged.String(), `user="robot": a bot's form`) {
		t.Errorf("the log:\n%s", logged.String())
	}
	// passwords
	for pw, why := range map[string]string{"short12": "не короче 8", "Carol-Ann": "не должен совпадать", strings.Repeat("я", 40): "слишком длинный"} {
		name := "carol"
		if why == "не должен совпадать" {
			name = "carol-ann"
		}
		if _, msg := register(url.Values{"username": {name}, "password": {pw}}); !strings.Contains(msg, why) {
			t.Errorf("password %q: %q", pw, msg)
		}
	}
	if _, err := a.db.UserByName("carol"); err == nil {
		t.Errorf("a bad password made an account")
	}
	// invites are made in open mode too, and let in at once
	if page := a.get("/admin/users"); !strings.Contains(page, `action="/admin/invites"`) {
		t.Errorf("no invites in open mode")
	}
	token := newInvite()
	register(url.Values{"username": {"gina"}, "password": {"test-pass"}, "invite": {token}})
	if u, err := a.db.UserByName("gina"); err != nil || u.Role != "translator" {
		t.Errorf("an invite in open mode: %+v, %v", u, err)
	}
	// one that no longer works is said to, not quietly made a request
	if _, msg := register(url.Values{"username": {"hank"}, "password": {"test-pass"}, "invite": {token}}); !strings.Contains(msg, "приглашение не действует") || !strings.Contains(msg, "обычную заявку") {
		t.Errorf("a used invite in open mode: %q", msg)
	}
	if _, err := a.db.UserByName("hank"); err == nil {
		t.Errorf("a used invite in open mode made a request")
	}
	if _, _, page := a.fetch(anonymous(), "GET", "/register?invite="+token, nil); !strings.Contains(page, "Можно подать обычную заявку") || strings.Contains(page, `name="invite"`) {
		t.Errorf("the form of a used invite in open mode")
	}

	// by invitation
	a.post("/admin/registration", url.Values{"mode": {"invite"}})
	if _, _, page := a.fetch(anonymous(), "GET", "/login", nil); strings.Contains(page, `href="/register"`) || !strings.Contains(page, "Попросите у админа приглашение") {
		t.Errorf("the login page in invite mode")
	}
	if _, _, page := a.fetch(anonymous(), "GET", "/register", nil); strings.Contains(page, `name="password"`) {
		t.Errorf("a registration form with no invite")
	}
	if _, msg := register(url.Values{"username": {"dave"}, "password": {"test-pass"}}); !strings.Contains(msg, "по приглашениям") {
		t.Errorf("a registration with no invite: %q", msg)
	}
	if _, err := a.db.UserByName("dave"); err == nil {
		t.Errorf("a registration with no invite was taken")
	}
	// the link is shown once, on a line of its own; here it leads to this
	// computer only, and the admin is told so
	msg := flashOf(a.post("/admin/invites", url.Values{}))
	m := reInvite.FindStringSubmatch(msg)
	if m == nil || !strings.Contains(msg, `<code class="flash-link">`+a.url+"/register?invite=") || !strings.Contains(msg, "ведёт на этот компьютер") {
		t.Fatalf("no invite link: %q", msg)
	}
	token = m[1]
	if page := a.get("/admin/users"); !strings.Contains(page, "отозвать") || strings.Contains(page, token) {
		t.Errorf("the open invite is not listed, or its link is shown again")
	}
	if _, _, page := a.fetch(anonymous(), "GET", "/register?invite=nonsense", nil); !strings.Contains(page, "Это приглашение не действует") {
		t.Errorf("a wrong invite")
	}
	dave := anonymous()
	if _, _, page := a.fetch(dave, "GET", "/register?invite="+token, nil); !strings.Contains(page, `name="invite" value="`+token+`"`) {
		t.Fatalf("the form of an invite")
	}
	code, to, _ := a.fetch(dave, "POST", "/register", url.Values{"username": {"dave"}, "password": {"test-pass"}, "invite": {token}})
	if u, err := a.db.UserByName("dave"); err != nil || u.Role != "translator" || code != http.StatusSeeOther || to != "/" {
		t.Errorf("a registration by invite: %+v, %v, HTTP %d to %q", u, err, code, to)
	}
	// one link, one account
	if _, msg := register(url.Values{"username": {"erin"}, "password": {"test-pass"}, "invite": {token}}); !strings.Contains(msg, "приглашение не действует") {
		t.Errorf("an invite used twice: %q", msg)
	}
	// a withdrawn invite opens nothing
	withdrawn := newInvite()
	revoke := regexp.MustCompile(`/admin/invites/(\d+)/revoke`).FindStringSubmatch(a.get("/admin/users"))
	if msg := flashOf(a.post(revoke[0], url.Values{})); !strings.Contains(msg, "отозвано") {
		t.Errorf("revoke: %q", msg)
	}
	if _, msg := register(url.Values{"username": {"erin"}, "password": {"test-pass"}, "invite": {withdrawn}}); !strings.Contains(msg, "приглашение не действует") {
		t.Errorf("a withdrawn invite: %q", msg)
	}
	// nor does one that ran out
	expired := newInvite()
	a.db.Exec(`UPDATE invites SET expires_at = 0 WHERE used_at IS NULL`)
	if _, _, page := a.fetch(anonymous(), "GET", "/register?invite="+expired, nil); !strings.Contains(page, "Это приглашение не действует") {
		t.Errorf("the form of an invite that ran out")
	}
	if _, msg := register(url.Values{"username": {"erin"}, "password": {"test-pass"}, "invite": {expired}}); !strings.Contains(msg, "приглашение не действует") {
		t.Errorf("an invite that ran out: %q", msg)
	}
	if _, err := a.db.UserByName("erin"); err == nil {
		t.Errorf("erin got in")
	}

	// an invite opened where someone is logged in: they are offered to log
	// out, and the invite opens again — if it works at all
	next := newInvite()
	if _, _, page := a.fetch(dave, "GET", "/register?invite="+expired, nil); !strings.Contains(page, "Вы вошли как <b>dave</b>") || strings.Contains(page, `action="/logout"`) {
		t.Errorf("a dead invite opened while logged in offers to log out")
	}
	if _, _, page := a.fetch(dave, "GET", "/register?invite="+next, nil); !strings.Contains(page, "Вы вошли как <b>dave</b>") || !strings.Contains(page, `value="/register?invite=`+next+`"`) {
		t.Errorf("an invite opened while logged in")
	}
	if code, to, _ := a.fetch(dave, "POST", "/logout", url.Values{"next": {"/register?invite=" + next}}); code != http.StatusSeeOther || to != "/register?invite="+next {
		t.Errorf("logging out to take an invite: HTTP %d to %q", code, to)
	}
	if _, to, _ := a.fetch(anonymous(), "POST", "/logout", url.Values{"next": {"https://elsewhere.example/"}}); to != "/login" {
		t.Errorf("logging out sends to %q", to)
	}

	// closed: no account, with an invite or without
	a.post("/admin/registration", url.Values{"mode": {"closed"}})
	if _, _, page := a.fetch(anonymous(), "GET", "/register", nil); !strings.Contains(page, "Регистрация закрыта") {
		t.Errorf("the closed registration page")
	}
	for _, invite := range []string{"", next} {
		if _, msg := register(url.Values{"username": {"frank"}, "password": {"test-pass"}, "invite": {invite}}); !strings.Contains(msg, "Регистрация закрыта") {
			t.Errorf("a closed registration, invite %q: %q", invite, msg)
		}
		if _, err := a.db.UserByName("frank"); err == nil {
			t.Errorf("a closed registration took frank, invite %q", invite)
		}
	}
	if !a.db.InviteValid(next) {
		t.Errorf("a closed registration used up an invite")
	}

	// only admins choose (bob, who asked earlier, is let in)
	a.db.SetUserRole(bobUser.ID, "translator")
	bob, code, _ := a.loginAs("bob", "test-pass")
	if code != http.StatusSeeOther {
		t.Fatalf("bob's login: HTTP %d", code)
	}
	for _, path := range []string{"/admin/registration", "/admin/invites", "/admin/invites/1/revoke"} {
		if code, _, _ := a.fetch(bob, "POST", path, url.Values{"mode": {"open"}}); code != http.StatusForbidden {
			t.Errorf("a translator posting %s: HTTP %d", path, code)
		}
	}
}

// Over HTTPS, as on the internet, people come by invitation unless an admin
// chose otherwise; open registration is bounded.
func TestRegistrationOnTheInternet(t *testing.T) {
	a := newApp(t, nil)
	a.srv.SetNetwork(Network{Secure: true})
	if got := a.srv.registrationMode(); got != RegistrationInvite {
		t.Errorf("the default over HTTPS: %s", got)
	}
	a.db.SetSetting(SettingRegistration, RegistrationOpen)

	// at most 20 wait, also when many ask at once
	for i := 0; i < pendingCap-1; i++ {
		a.db.CreateApplicant(fmt.Sprintf("waiting%d", i), quickHash("x"), pendingCap)
	}
	a.srv.ipRegistrations = newThrottle(1000, time.Minute, time.Hour, time.Hour)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.PostForm(a.url+"/register", url.Values{"username": {fmt.Sprintf("rush%d", i)}, "password": {"test-pass"}})
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	if n, _ := a.db.CountApplicants(); n != pendingCap {
		t.Errorf("%d wait after a rush; at most %d may", n, pendingCap)
	}

	// and from one address: two attempts, then it waits
	a.srv.ipRegistrations = newThrottle(2, time.Minute, time.Hour, time.Hour)
	for i := 0; i < 2; i++ {
		if resp, _ := a.send(anonymous(), "POST", "/register", nil, url.Values{"username": {"x"}, "password": {"x"}}); resp.StatusCode != http.StatusSeeOther {
			t.Errorf("attempt %d: HTTP %d", i+1, resp.StatusCode)
		}
	}
	if resp, _ := a.send(anonymous(), "POST", "/register", nil, url.Values{"username": {"x"}, "password": {"x"}}); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("registrations from one address: HTTP %d", resp.StatusCode)
	}
	// someone an admin invited is not counted, and is let in at once
	admin, _ := a.db.UserByName("ann")
	a.db.CreateInvite("an-invite", admin.ID, time.Hour)
	if resp, _ := a.send(anonymous(), "POST", "/register", nil, url.Values{"username": {"invited"}, "password": {"test-pass"}, "invite": {"an-invite"}}); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("an invited registration from a busy address: HTTP %d", resp.StatusCode)
	}
	if u, err := a.db.UserByName("invited"); err != nil || u.Role != "translator" {
		t.Errorf("the invited account: %+v, %v", u, err)
	}
}

// When the pending queue is full, registration rejects the request before
// checking UserByName so taken usernames are not leaked; and attempts from
// distinct addresses in one IPv6 /48 network are capped by a network throttle.
func TestRegistrationNetworkLimitAndPendingCapOrder(t *testing.T) {
	a := newApp(t, nil)
	proxies, err := ParseProxies("127.0.0.1, ::1")
	if err != nil {
		t.Fatal(err)
	}
	a.srv.SetNetwork(Network{TrustedProxies: proxies})
	a.db.SetSetting(SettingRegistration, RegistrationOpen)

	// 1. Fill the pending queue to pendingCap, then submit the existing name "ann":
	// must get the queue-full message rather than revealing that "ann" is taken.
	for i := 0; i < pendingCap; i++ {
		if _, err := a.db.CreateApplicant(fmt.Sprintf("waiter%d", i), quickHash("x"), pendingCap); err != nil {
			t.Fatal(err)
		}
	}
	c := anonymous()
	a.send(c, "POST", "/register", map[string]string{"X-Forwarded-For": "198.51.100.40"},
		url.Values{"username": {"ann"}, "password": {"long-enough"}})
	_, _, page := a.fetch(c, "GET", "/register", nil)
	if msg := flashOf(page); !strings.Contains(msg, "слишком много заявок") || strings.Contains(msg, "уже занято") {
		t.Errorf("registration with taken name when queue is full: %q", msg)
	}

	// 2. Different IPv6 addresses inside one /48 must hit the network cap
	// even though each individual IP makes only one request.
	hit429 := false
	for i := 1; i <= 60; i++ {
		ip := fmt.Sprintf("2001:db8:cafe:%x::1", i)
		resp, _ := a.send(anonymous(), "POST", "/register", map[string]string{"X-Forwarded-For": ip},
			url.Values{"username": {"x"}, "password": {"x"}})
		if resp.StatusCode == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Errorf("60 registration attempts from one IPv6 /48 never hit 429")
	}
}

// Requests nobody answered go after two weeks; an account an admin set to
// wait stays.
func TestHousekeeping(t *testing.T) {
	a := newApp(t, nil)
	a.db.CreateApplicant("asked-long-ago", quickHash("x"), pendingCap)
	a.db.CreateApplicant("asked-today", quickHash("x"), pendingCap)
	paused, _ := a.db.CreateUser("paused", quickHash("x"), "translator")
	a.db.SetUserRole(paused, "pending")
	a.db.Exec(`UPDATE users SET created_at = datetime('now', '-30 days') WHERE username IN ('asked-long-ago', 'paused')`)
	a.db.Exec(`UPDATE users SET applied_at = datetime('now', '-15 days') WHERE username = 'asked-long-ago'`)

	// orphaned temporary upload-* files older than 2 hours are swept; fresh ones stay
	filesDir := filepath.Join(a.dataDir, "files")
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	staleUpload := filepath.Join(filesDir, "upload-stale")
	freshUpload := filepath.Join(filesDir, "upload-fresh")
	if err := os.WriteFile(staleUpload, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(freshUpload, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(staleUpload, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	a.srv.StartHousekeeping()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := a.db.UserByName("asked-long-ago"); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a request two weeks old is still there")
		}
	}
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(staleUpload); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("orphaned upload-* file older than 2h was not removed by housekeeping")
			break
		}
	}
	if _, err := os.Stat(freshUpload); err != nil {
		t.Errorf("fresh upload-* file was removed: %v", err)
	}
	for _, name := range []string{"asked-today", "paused"} {
		if _, err := a.db.UserByName(name); err != nil {
			t.Errorf("%s was removed", name)
		}
	}
	done := make(chan struct{})
	go func() { a.srv.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("housekeeping does not stop with the server")
	}
}
