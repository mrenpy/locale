package web

import (
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"locale/internal/totp"
)

var (
	reKey      = regexp.MustCompile(`Ключ: <code class="mono">([A-Z2-7 ]{39})</code>`)
	reRecovery = regexp.MustCompile(`[a-z2-9]{5}-[a-z2-9]{5}`)
)

// secretOn is the secret the «Вход с кодом» page shows, as an app takes it.
func secretOn(t *testing.T, page string) string {
	t.Helper()
	m := reKey.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no key on the page:\n%s", page)
	}
	return strings.ReplaceAll(m[1], " ", "")
}

// tick moves the clock codes are checked at on to the next period: a code
// works once, and the next one comes half a minute later.
func tick(t *testing.T) {
	t.Helper()
	was := codeClock
	codeClock = func() time.Time { return was().Add(totp.Period * time.Second) }
	t.Cleanup(func() { codeClock = was })
}

// codeOf is the code an app with this secret shows now.
func codeOf(t *testing.T, secret string) string {
	t.Helper()
	c, err := totp.Code(secret, codeClock())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// visit makes a request with browser c and follows it where it is sent; it
// returns the path it ended on and the page.
func (a *app) visit(c *http.Client, method, path string, form url.Values) (string, string) {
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
	resp, err := c.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	return resp.Request.URL.Path, string(page)
}

// turnOnCodes turns codes on for the account logged in with c, as its owner
// would: the QR code's secret, a code from it and the password. It returns
// the secret and the recovery codes shown.
func (a *app) turnOnCodes(c *http.Client, password string) (string, []string) {
	a.t.Helper()
	_, page := a.visit(c, "GET", "/account/totp", nil)
	secret := secretOn(a.t, page)
	_, page = a.visit(c, "POST", "/account/totp", url.Values{"do": {"on"}, "new_code": {codeOf(a.t, secret)}, "password": {password}})
	codes := reRecovery.FindAllString(flashOf(page), -1)
	if len(codes) != totp.RecoveryCount {
		a.t.Fatalf("recovery codes: %q in %s", codes, flashOf(page))
	}
	return secret, codes
}

// plainJar keeps cookies whatever their Secure flag: the test server speaks
// plain HTTP while told it is reached over HTTPS, and a real jar would not
// send its Secure cookies back.
type plainJar struct {
	mu sync.Mutex
	c  map[string]string
}

func (j *plainJar) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	j.mu.Lock()
	for k, v := range j.c {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	j.mu.Unlock()
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err == nil {
		j.mu.Lock()
		for _, c := range resp.Cookies() {
			if c.MaxAge < 0 || c.Value == "" {
				delete(j.c, c.Name)
			} else {
				j.c[c.Name] = c.Value
			}
		}
		j.mu.Unlock()
	}
	return resp, err
}

// overHTTPS is a browser for a server told it is reached over HTTPS.
func overHTTPS() *http.Client { return &http.Client{Transport: &plainJar{c: map[string]string{}}} }

// With codes on, the password alone does not log in: the code from the app
// comes next, and works once; a recovery code does in its place, once.
// Turning codes on ends the account's other sessions.
func TestLoginWithCodes(t *testing.T) {
	a := newApp(t, nil)
	logged := watchLog(t)
	other := anonymous()
	a.login(other, "ann", "test-pass")
	secret, recovery := a.turnOnCodes(a.client, "test-pass")
	if code, _, _ := a.fetch(other, "GET", "/Game", nil); code != http.StatusSeeOther {
		t.Errorf("a session from before the codes lives on: HTTP %d", code)
	}
	if code, _, _ := a.fetch(a.client, "GET", "/Game", nil); code != http.StatusOK {
		t.Errorf("the browser that turned codes on is out: HTTP %d", code)
	}
	if _, page := a.visit(a.client, "GET", "/account/totp", nil); !strings.Contains(page, "Кодов восстановления осталось: 10") {
		t.Errorf("the page after turning codes on:\n%s", page)
	}

	pass := url.Values{"username": {"ann"}, "password": {"test-pass"}}
	c := anonymous()
	if code, to, _ := a.fetch(c, "POST", "/login", pass); code != http.StatusSeeOther || to != "/login/code" {
		t.Fatalf("the password: HTTP %d to %q", code, to)
	}
	if _, to, _ := a.fetch(c, "GET", "/Game", nil); to != "/login" {
		t.Errorf("the password alone logged in: to %q", to)
	}
	if _, _, page := a.fetch(c, "GET", "/login/code", nil); !strings.Contains(page, "Код для входа") || !strings.Contains(page, "<b>ann</b>") {
		t.Errorf("the code page:\n%s", page)
	}
	tick(t)
	if _, to, _ := a.fetch(c, "POST", "/login/code", url.Values{"code": {"0000 00"}}); to != "/login/code" {
		t.Errorf("a wrong code: to %q", to)
	}
	right := codeOf(t, secret)
	if _, to, _ := a.fetch(c, "POST", "/login/code", url.Values{"code": {right[:3] + " " + right[3:]}}); to != "/" {
		t.Fatalf("the right code: to %q", to)
	}
	if code, _, _ := a.fetch(c, "GET", "/Game", nil); code != http.StatusOK {
		t.Errorf("logged in with the code, yet HTTP %d", code)
	}

	// the same code again, from another browser: not taken
	d := anonymous()
	a.login(d, "ann", "test-pass")
	if _, to, _ := a.fetch(d, "POST", "/login/code", url.Values{"code": {right}}); to != "/login/code" {
		t.Errorf("a code worked twice: to %q", to)
	}
	// a recovery code, typed any way: once
	if _, to, _ := a.fetch(d, "POST", "/login/code", url.Values{"code": {strings.ToUpper(strings.Replace(recovery[0], "-", " ", 1))}}); to != "/" {
		t.Fatalf("a recovery code: to %q", to)
	}
	if _, page := a.visit(d, "GET", "/", nil); !strings.Contains(flashOf(page), "Кодов восстановления осталось: 9") {
		t.Errorf("no word of the recovery codes left: %q", flashOf(page))
	}
	e := anonymous()
	a.login(e, "ann", "test-pass")
	if _, to, _ := a.fetch(e, "POST", "/login/code", url.Values{"code": {recovery[0]}}); to != "/login/code" {
		t.Errorf("a recovery code worked twice: to %q", to)
	}

	// the browsers that logged in so are known to the account (see knownDevice)
	lines := strings.Join(auditLines(t, logged), "\n")
	for _, want := range []string{
		`audit: totp on: ip=127.0.0.1 user="ann"`,
		`audit: logged in: ip=127.0.0.1 user="ann" browser=new code=app`,
		`audit: logged in: ip=127.0.0.1 user="ann" browser=new code=recovery`,
	} {
		if !strings.Contains(lines, want) {
			t.Errorf("no %q among\n%s", want, lines)
		}
	}
	if n := strings.Count(logged.String(), `login failed: ip=127.0.0.1 user="ann": wrong code`); n != 3 {
		t.Errorf("wrong codes in the log: %d, want 3\n%s", n, logged.String())
	}
}

// Five wrong codes and the password is asked again; the account then waits
// before more codes are checked, as after wrong passwords; and a code not
// given in time is not asked for any more.
func TestWrongCodesAreBounded(t *testing.T) {
	a := newApp(t, nil)
	a.turnOnCodes(a.client, "test-pass")
	tick(t)
	c := anonymous()
	a.login(c, "ann", "test-pass")
	for i := 1; i <= loginCodeTries; i++ {
		_, to, _ := a.fetch(c, "POST", "/login/code", url.Values{"code": {"zzzzz-zzzzz"}})
		if want := "/login/code"; i == loginCodeTries {
			if to != "/login" {
				t.Errorf("wrong code %d: to %q, want /login", i, to)
			}
		} else if to != want {
			t.Errorf("wrong code %d: to %q", i, to)
		}
	}
	if _, to, _ := a.fetch(c, "POST", "/login/code", url.Values{"code": {"123456"}}); to != "/login" {
		t.Errorf("a code after the half login was over: to %q", to)
	}
	d := anonymous()
	a.login(d, "ann", "test-pass")
	if code, _, page := a.fetch(d, "POST", "/login/code", url.Values{"code": {"123456"}}); code != http.StatusTooManyRequests || !strings.Contains(page, "неверных кодов") {
		t.Errorf("a code while the account waits: HTTP %d", code)
	}

	// half a login is kept for a few minutes only
	a.srv.codeLogins = newThrottle(5, 30*time.Second, 15*time.Minute, 24*time.Hour)
	e := anonymous()
	a.login(e, "ann", "test-pass")
	a.srv.halfLogins.mu.Lock()
	for _, hl := range a.srv.halfLogins.m {
		hl.at = hl.at.Add(-loginCodeTTL - time.Second)
	}
	a.srv.halfLogins.mu.Unlock()
	if _, to, _ := a.fetch(e, "GET", "/login/code", nil); to != "/login" {
		t.Errorf("an old half login asked for a code: to %q", to)
	}
}

// An admin of a server reached over HTTPS turns codes on before anything
// else, and cannot turn them off. Over plain HTTP, and for a translator,
// codes are a choice.
func TestAdminsMustUseCodesOverHTTPS(t *testing.T) {
	a := newApp(t, nil)
	a.translator()
	if code, _, _ := a.fetch(a.client, "GET", "/Game", nil); code != http.StatusOK {
		t.Errorf("an admin over HTTP without codes: HTTP %d", code)
	}
	a.srv.SetNetwork(Network{Secure: true})
	ann, bob := overHTTPS(), overHTTPS()
	a.login(ann, "ann", "test-pass")
	a.login(bob, "bob", "test-pass")
	if where, _ := a.visit(bob, "GET", "/Game", nil); where != "/Game" {
		t.Errorf("a translator over HTTPS sent to %s", where)
	}
	for _, path := range []string{"/", "/Game", "/admin/users", "/account"} {
		if where, page := a.visit(ann, "GET", path, nil); where != "/account/totp" || !strings.Contains(page, "обязателен") {
			t.Errorf("%s: an admin without codes over HTTPS ended on %s", path, where)
		}
	}
	a.visit(ann, "POST", "/new", url.Values{"name": {"Other"}})
	if ps, _ := a.db.ListProjects(1, true); len(ps) != 1 {
		t.Errorf("an admin without codes made a project")
	}
	secret, recovery := a.turnOnCodes(ann, "test-pass")
	if where, _ := a.visit(ann, "GET", "/Game", nil); where != "/Game" {
		t.Errorf("with codes on, sent to %s", where)
	}
	tick(t)
	if _, page := a.visit(ann, "POST", "/account/totp", url.Values{"do": {"off"}, "code": {codeOf(t, secret)}, "password": {"test-pass"}}); !strings.Contains(flashOf(page), "обязателен") {
		t.Errorf("an admin over HTTPS turned codes off: %q", flashOf(page))
	}
	if _, page := a.visit(ann, "GET", "/account/totp", nil); strings.Contains(page, `value="off"`) {
		t.Errorf("the page offers an admin over HTTPS to turn codes off")
	}
	// lost the phone: a recovery code, and a new phone
	newAnn := overHTTPS()
	a.login(newAnn, "ann", "test-pass")
	if where, _ := a.visit(newAnn, "POST", "/login/code", url.Values{"code": {recovery[0]}}); where != "/" {
		t.Fatalf("a recovery code over HTTPS: ended on %s", where)
	}
	_, page := a.visit(newAnn, "GET", "/account/totp", nil)
	fresh := secretOn(t, page)
	tick(t)
	_, page = a.visit(newAnn, "POST", "/account/totp", url.Values{"do": {"replace"}, "new_code": {codeOf(t, fresh)}, "code": {recovery[1]}, "password": {"test-pass"}})
	if !strings.Contains(flashOf(page), "Новый телефон подключён") || len(reRecovery.FindAllString(flashOf(page), -1)) != totp.RecoveryCount {
		t.Fatalf("a new phone: %q", flashOf(page))
	}
	tick(t)
	if c, _ := a.db.Codes(1); c.Secret != fresh {
		t.Errorf("the old phone's secret stayed")
	}
	if where, _ := a.visit(ann, "GET", "/Game", nil); where == "/Game" {
		t.Errorf("a session from before the new phone lives on")
	}
}

// Turning codes on takes the password and a code that shows the app has
// the secret; new recovery codes undo the old; a translator may turn codes
// off with a code — from the app or a recovery one — and the password.
func TestCodesOnTheAccountPage(t *testing.T) {
	a := newApp(t, nil)
	_, page := a.visit(a.client, "GET", "/account", nil)
	if !strings.Contains(page, "Включить вход с кодом") {
		t.Errorf("the Account page does not offer codes")
	}
	_, page = a.visit(a.client, "GET", "/account/totp", nil)
	secret := secretOn(t, page)
	if !strings.Contains(page, `<svg class="qr"`) || strings.Count(page, `fill="#000"`) < 20 {
		t.Errorf("no QR code on the page")
	}
	for _, c := range []struct {
		form url.Values
		says string
	}{
		{url.Values{"do": {"on"}, "new_code": {codeOf(t, secret)}, "password": {"wrong"}}, "Текущий пароль неверен"},
		{url.Values{"do": {"on"}, "new_code": {"000000"}, "password": {"test-pass"}}, "не подошёл"},
		{url.Values{"do": {"off"}, "code": {"000000"}, "password": {"test-pass"}}, "выключен"},
	} {
		if _, page := a.visit(a.client, "POST", "/account/totp", c.form); !strings.Contains(flashOf(page), c.says) {
			t.Errorf("%v: %q, want %q", c.form, flashOf(page), c.says)
		}
	}
	if u, _ := a.db.UserByName("ann"); u.TOTP {
		t.Fatalf("codes turned on by a form that was wrong")
	}
	secret, recovery := a.turnOnCodes(a.client, "test-pass")
	// a new phone needs a code from the old one, or a recovery code
	tick(t)
	_, page = a.visit(a.client, "GET", "/account/totp", nil)
	other := secretOn(t, page)
	if _, page := a.visit(a.client, "POST", "/account/totp", url.Values{"do": {"replace"}, "new_code": {codeOf(t, other)}, "code": {"zzzzz-zzzzz"}, "password": {"test-pass"}}); !strings.Contains(flashOf(page), "не подошёл") {
		t.Errorf("a new phone without the old one's code: %q", flashOf(page))
	}
	if c, _ := a.db.Codes(1); c.Secret != secret {
		t.Errorf("the secret changed without the old phone's code")
	}
	_, page = a.visit(a.client, "POST", "/account/totp", url.Values{"do": {"codes"}, "code": {codeOf(t, secret)}, "password": {"test-pass"}})
	renewed := reRecovery.FindAllString(flashOf(page), -1)
	if len(renewed) != totp.RecoveryCount {
		t.Fatalf("new recovery codes: %q", flashOf(page))
	}
	if _, page := a.visit(a.client, "POST", "/account/totp", url.Values{"do": {"off"}, "code": {recovery[0]}, "password": {"test-pass"}}); !strings.Contains(flashOf(page), "не подошёл") {
		t.Errorf("an old recovery code after new ones: %q", flashOf(page))
	}
	if _, page := a.visit(a.client, "POST", "/account/totp", url.Values{"do": {"off"}, "code": {renewed[3]}, "password": {"test-pass"}}); !strings.Contains(flashOf(page), "Вход с кодом выключен") {
		t.Errorf("turning codes off: %q", flashOf(page))
	}
	if u, _ := a.db.UserByName("ann"); u.TOTP {
		t.Errorf("codes still on")
	}
	if code, to, _ := a.fetch(anonymous(), "POST", "/login", url.Values{"username": {"ann"}, "password": {"test-pass"}}); code != http.StatusSeeOther || to != "/" {
		t.Errorf("codes off, yet the login asks for one: to %q", to)
	}
}

// Downloading a copy of the database, changing attachments or roles,
// deleting accounts and projects ask for the password again when it was
// not given in the last minutes; then the action is made again, and works.
// Keeping a request waiting does not ask.
func TestProtectedActionsAskForThePassword(t *testing.T) {
	a := newApp(t, nil)
	a.translator()
	a.post("/admin/backups", url.Values{})
	backup := regexp.MustCompile(`/admin/backups/(locale-[0-9-]+\.db)`).FindStringSubmatch(a.get("/admin/server"))
	if backup == nil {
		t.Fatal("no copy of the database listed")
	}
	stale := func() {
		t.Helper()
		if _, err := a.db.Exec(`UPDATE sessions SET confirmed_at = ?`, time.Now().Add(-confirmFor-time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	stale()
	for _, c := range []struct {
		method, path string
		form         url.Values
		back         string
	}{
		{"POST", "/admin/users/2/role", url.Values{"role": {"admin"}}, "/admin/users"},
		{"POST", "/admin/users/2/delete", url.Values{}, "/admin/users"},
		{"POST", "/Game/delete", url.Values{"name": {"Game"}}, "/Game/settings"},
		{"POST", "/Game/attachments/delete", url.Values{"id": {"1"}}, "/Game/attachments"},
		// a download is made again from its page: sent straight back to it, the
		// browser would stay on the password page
		{"GET", "/admin/backups/" + backup[1], nil, "/admin/server"},
	} {
		code, to, _ := a.fetch(a.client, c.method, c.path, c.form)
		want := confirmURL(c.back, true)
		if code != http.StatusSeeOther || to != want {
			t.Errorf("%s %s: HTTP %d to %q, want %q", c.method, c.path, code, to, want)
		}
	}
	if code, page := a.attach(a.client, "", "", map[string]string{"patch.rpy": "init python: pass\n"}, nil); code != http.StatusOK || !strings.Contains(page, "Подтвердите пароль") || len(a.attached()) != 0 {
		t.Errorf("an attachment without the password: HTTP %d, %d attached", code, len(a.attached()))
	}
	if u, err := a.db.UserByID(2); err != nil || u.Role != "translator" {
		t.Errorf("bob without the password: %+v, %v", u, err)
	}
	if ps, _ := a.db.ListProjects(1, true); len(ps) != 1 {
		t.Errorf("the project went without the password")
	}
	// the attachments page says so before files are picked, and not once
	// the password is given
	if page := a.get("/Game/attachments"); !strings.Contains(page, `href="/account/confirm?next=%2FGame%2Fattachments"`) {
		t.Errorf("the attachments page does not ask for the password first")
	}
	// a language's page sends the files back to it: after the password
	// they are picked again where they were meant to go
	if page := a.get("/Game/attachments?lang=russian"); !strings.Contains(page, `action="/Game/attachments?lang=russian"`) {
		t.Errorf("the upload form forgets its language")
	}
	if _, to, _ := a.fetch(a.client, "POST", "/Game/attachments?lang=russian", url.Values{}); to != confirmURL("/Game/attachments?lang=russian", true) {
		t.Errorf("an upload from a language's page: to %q", to)
	}
	// a tl folder brings its translations; what would be attachments waits
	// for the password
	flash := a.importFolder(a.client, map[string]string{"tl/russian/script.rpy": sampleTL, "tl/russian/zz_hook.rpy": "init python:\n    pass\n"})
	if !strings.Contains(flash, "нужно подтвердить пароль") || len(a.attached()) != 0 {
		t.Errorf("a folder's attachments without the password: %q, %d attached", flash, len(a.attached()))
	}
	// keeping a request waiting is no change of rights
	if code, to, _ := a.fetch(a.client, "POST", "/admin/users/2/role", url.Values{"keep": {"1"}}); code != http.StatusSeeOther || to != "/admin/users" {
		t.Errorf("keeping a request: to %q", to)
	}

	// the password again: a wrong one is said so, and counted
	page := a.get(confirmURL("/admin/users", true))
	if !strings.Contains(page, "Подтвердите пароль") || !strings.Contains(page, `name="next" value="/admin/users"`) {
		t.Fatalf("the confirm page:\n%s", page)
	}
	if _, to, _ := a.fetch(a.client, "POST", "/account/confirm", url.Values{"password": {"wrong"}, "next": {"/admin/users"}, "again": {"1"}}); to != confirmURL("/admin/users", true) {
		t.Errorf("a wrong password: to %q", to)
	}
	if _, to, _ := a.fetch(a.client, "POST", "/account/confirm", url.Values{"password": {"test-pass"}, "next": {"/admin/users"}, "again": {"1"}}); to != "/admin/users" {
		t.Errorf("the password: to %q", to)
	}
	if !strings.Contains(flashOf(a.get("/admin/users")), "Повторите действие") {
		t.Errorf("no word to make the action again")
	}
	a.post("/admin/users/2/role", url.Values{"role": {"admin"}})
	if u, _ := a.db.UserByID(2); u.Role != "admin" {
		t.Errorf("the role, with the password given: %s", u.Role)
	}
	if code, _, _ := a.fetch(a.client, "GET", "/admin/backups/"+backup[1], nil); code != http.StatusOK {
		t.Errorf("the copy, with the password given: HTTP %d", code)
	}
	// a fresh login counts as the password given
	stale()
	a.login(a.client, "ann", "test-pass")
	if code, _, _ := a.fetch(a.client, "GET", "/admin/backups/"+backup[1], nil); code != http.StatusOK {
		t.Errorf("the copy right after logging in: HTTP %d", code)
	}
	if page := a.get("/Game/attachments"); strings.Contains(page, "/account/confirm") {
		t.Errorf("the attachments page asks for the password just given")
	}
	// so does a change on the Account page
	stale()
	a.post("/account", url.Values{"username": {"ann"}, "new_password": {"other-pass"}, "current_password": {"test-pass"}})
	if code, _, _ := a.fetch(a.client, "GET", "/admin/backups/"+backup[1], nil); code != http.StatusOK {
		t.Errorf("the copy right after a new password: HTTP %d", code)
	}
}

// After the password, the confirm page goes on only to a page of this site:
// a link someone sent cannot lead elsewhere.
func TestConfirmStaysOnTheSite(t *testing.T) {
	for next, want := range map[string]string{
		"/admin/users":            "/admin/users",
		"/Game/russian?q=a%20b":   "/Game/russian?q=a%20b",
		"//evil.example":          "/",
		"https://evil.example/":   "/",
		`/\evil.example`:          "/",
		"evil.example":            "/",
		"/%0d%0aSet-Cookie:%20x":  "/%0d%0aSet-Cookie:%20x",
		"javascript:alert(1)":     "/",
		"/ok\r\nLocation: //evil": "/",
		"":                        "/",
	} {
		if got := localPath(next); got != want {
			t.Errorf("localPath(%q) = %q, want %q", next, got, want)
		}
	}
	a := newApp(t, nil)
	if _, to, _ := a.fetch(a.client, "POST", "/account/confirm", url.Values{"password": {"test-pass"}, "next": {"//evil.example/x"}}); to != "/" {
		t.Errorf("after the password, to %q", to)
	}
}

// A login with the password alone that was under way while codes were
// turned on opens no session: it is asked for the code.
func TestCodesTurnedOnDuringALogin(t *testing.T) {
	a := newApp(t, nil)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	was := compareHash
	compareHash = func(hash, password []byte) error {
		first := false
		once.Do(func() { first = true })
		if first { // the late login's check, held till codes are on
			close(entered)
			<-release
		}
		return was(hash, password)
	}
	t.Cleanup(func() { compareHash = was })

	late := anonymous()
	still := *late
	still.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	sent := make(chan string, 1)
	go func() {
		resp, err := still.PostForm(a.url+"/login", url.Values{"username": {"ann"}, "password": {"test-pass"}})
		if err != nil {
			sent <- err.Error()
			return
		}
		resp.Body.Close()
		sent <- resp.Header.Get("Location")
	}()
	<-entered
	a.turnOnCodes(a.client, "test-pass")
	close(release)
	if to := <-sent; to != "/login/code" {
		t.Errorf("a login under way while codes were turned on: to %q", to)
	}
	if code, _, _ := a.fetch(late, "GET", "/Game", nil); code != http.StatusSeeOther {
		t.Errorf("it opened a session without the code: HTTP %d", code)
	}
}

// A browser becomes known to an account by logging in with a code, and its
// wrong codes are its own: the account's lock does not stop it, and its
// mistakes do not lock the account. Marks made before codes were turned on
// are no longer good.
func TestKnownBrowsersAndCodes(t *testing.T) {
	a := newApp(t, nil)
	logged := watchLog(t)
	before := anonymous()
	a.login(before, "ann", "test-pass") // known, with the password alone
	secret, _ := a.turnOnCodes(a.client, "test-pass")
	codeLogin := func(c *http.Client, code string) string {
		t.Helper()
		a.login(c, "ann", "test-pass")
		_, to, _ := a.fetch(c, "POST", "/login/code", url.Values{"code": {code}})
		return to
	}

	known := anonymous()
	tick(t)
	if to := codeLogin(known, codeOf(t, secret)); to != "/" {
		t.Fatalf("a code login: to %q", to)
	}
	a.fetch(known, "POST", "/logout", url.Values{})
	tick(t)
	if to := codeLogin(known, codeOf(t, secret)); to != "/" {
		t.Fatalf("a code login again: to %q", to)
	}
	if lines := strings.Join(auditLines(t, logged), "\n"); !strings.Contains(lines, `user="ann" browser=known code=app`) {
		t.Errorf("the browser that logged in with a code is not known:\n%s", lines)
	}
	codeLogin(before, "zzzzz-zzzzz")
	if !strings.Contains(logged.String(), `login failed: ip=127.0.0.1 user="ann": wrong code`) {
		t.Errorf("a mark from before the codes was still taken:\n%s", logged.String())
	}

	// a stranger's wrong codes lock the account, not the known browser
	a.srv.codeLogins = newThrottle(5, 30*time.Second, 15*time.Minute, 24*time.Hour)
	stranger := anonymous()
	a.login(stranger, "ann", "test-pass")
	for i := 0; i < 5; i++ {
		a.fetch(stranger, "POST", "/login/code", url.Values{"code": {"zzzzz-zzzzz"}})
	}
	other := anonymous()
	a.login(other, "ann", "test-pass")
	if code, _, _ := a.fetch(other, "POST", "/login/code", url.Values{"code": {"123456"}}); code != http.StatusTooManyRequests {
		t.Errorf("the account after five wrong codes: HTTP %d", code)
	}
	a.fetch(known, "POST", "/logout", url.Values{})
	tick(t)
	if to := codeLogin(known, codeOf(t, secret)); to != "/" {
		t.Errorf("the known browser while the account waits: to %q", to)
	}

	// and the other way round
	a.srv.codeLogins = newThrottle(5, 30*time.Second, 15*time.Minute, 24*time.Hour)
	a.fetch(known, "POST", "/logout", url.Values{})
	a.login(known, "ann", "test-pass")
	for i := 0; i < 5; i++ {
		a.fetch(known, "POST", "/login/code", url.Values{"code": {"zzzzz-zzzzz"}})
	}
	tick(t)
	if to := codeLogin(anonymous(), codeOf(t, secret)); to != "/" {
		t.Errorf("a new browser after the known one's wrong codes: to %q", to)
	}

	// turning codes off brings back no mark made before they were on
	tick(t)
	a.visit(a.client, "POST", "/account/totp", url.Values{"do": {"off"}, "code": {codeOf(t, secret)}, "password": {"test-pass"}})
	if u, _ := a.db.UserByName("ann"); u.TOTP {
		t.Fatal("codes still on")
	}
	logged.Reset()
	a.fetch(before, "POST", "/login", url.Values{"username": {"ann"}, "password": {"wrong"}})
	if !strings.Contains(logged.String(), `login failed: ip=127.0.0.1 user="ann"`) {
		t.Errorf("a mark from before the codes is known again once they are off:\n%s", logged.String())
	}
}

// A code login under way while the phone is replaced opens no session: the
// code was from the old phone, and a new phone ends every other session.
func TestNewPhoneDuringACodeLogin(t *testing.T) {
	a := newApp(t, nil)
	secret, recovery := a.turnOnCodes(a.client, "test-pass")
	tick(t)
	old := codeOf(t, secret)
	late := anonymous()
	a.login(late, "ann", "test-pass")

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	was := codeClock
	codeClock = func() time.Time {
		first := false
		once.Do(func() { first = true })
		if first { // the late code's check, after it read the old secret
			close(entered)
			<-release
		}
		return was()
	}
	t.Cleanup(func() { codeClock = was })
	still := *late
	still.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	sent := make(chan string, 1)
	go func() {
		resp, err := still.PostForm(a.url+"/login/code", url.Values{"code": {old}})
		if err != nil {
			sent <- err.Error()
			return
		}
		resp.Body.Close()
		sent <- resp.Header.Get("Location")
	}()
	<-entered
	_, page := a.visit(a.client, "GET", "/account/totp", nil)
	fresh := secretOn(t, page)
	// the new phone's code from half a minute before, as a slow hand types
	// it: the old phone's later code would pass the check of periods
	earlier, _ := totp.Code(fresh, codeClock().Add(-totp.Period*time.Second))
	_, page = a.visit(a.client, "POST", "/account/totp", url.Values{"do": {"replace"}, "new_code": {earlier}, "code": {recovery[0]}, "password": {"test-pass"}})
	if !strings.Contains(flashOf(page), "Новый телефон подключён") {
		t.Fatalf("the new phone: %q", flashOf(page))
	}
	close(release)
	if to := <-sent; to == "/" {
		t.Errorf("a code from the replaced phone logged in")
	}
	if code, _, _ := a.fetch(late, "GET", "/Game", nil); code != http.StatusSeeOther {
		t.Errorf("it holds a session: HTTP %d", code)
	}
}

// Wrong codes on the «Вход с кодом» page are counted for the session: after
// five it waits. A stranger who has the password and fails codes at the
// login does not keep the owner from the page.
func TestWrongCodesOnTheAccountPageAreCounted(t *testing.T) {
	a := newApp(t, nil)
	secret, _ := a.turnOnCodes(a.client, "test-pass")
	stranger := anonymous()
	a.login(stranger, "ann", "test-pass")
	for i := 0; i < 5; i++ {
		a.fetch(stranger, "POST", "/login/code", url.Values{"code": {"zzzzz-zzzzz"}})
	}
	tick(t)
	if _, page := a.visit(a.client, "POST", "/account/totp", url.Values{"do": {"codes"}, "code": {codeOf(t, secret)}, "password": {"test-pass"}}); !strings.Contains(flashOf(page), "Новые коды восстановления") {
		t.Errorf("the owner's page after a stranger's wrong codes: %q", flashOf(page))
	}
	wrong := url.Values{"do": {"codes"}, "code": {"zzzzz-zzzzz"}, "password": {"test-pass"}}
	for i := 0; i < 5; i++ {
		if _, page := a.visit(a.client, "POST", "/account/totp", wrong); !strings.Contains(flashOf(page), "не подошёл") {
			t.Fatalf("wrong code %d: %q", i+1, flashOf(page))
		}
	}
	if code, _, page := a.fetch(a.client, "POST", "/account/totp", wrong); code != http.StatusTooManyRequests || !strings.Contains(page, "неверных кодов") {
		t.Errorf("the sixth wrong code: HTTP %d", code)
	}
}

// Five wrong passwords in a row on the confirm page end the session, as on
// the Account page: a session left open is no way to guess the password.
func TestConfirmCountsWrongPasswords(t *testing.T) {
	a := newApp(t, nil)
	logged := watchLog(t)
	for i := 1; i <= checkTries; i++ {
		_, to, _ := a.fetch(a.client, "POST", "/account/confirm", url.Values{"password": {"wrong"}, "next": {"/admin/users"}})
		if want := confirmURL("/admin/users", false); i == checkTries {
			if to != "/login" {
				t.Errorf("wrong password %d: to %q, want /login", i, to)
			}
		} else if to != want {
			t.Errorf("wrong password %d: to %q", i, to)
		}
	}
	if code, _, _ := a.fetch(a.client, "GET", "/Game", nil); code != http.StatusSeeOther {
		t.Errorf("the session lives on: HTTP %d", code)
	}
	if !strings.Contains(logged.String(), "session ended:") {
		t.Errorf("no line of the ended session:\n%s", logged.String())
	}
}

// The page shows the same QR code until codes are turned on with it, after
// a mistyped code too; another session sees another. A mistyped code from a
// new phone costs nothing — no recovery code. A secret the session was not
// shown is not taken.
func TestTheQRCodeStaysTillItIsUsed(t *testing.T) {
	a := newApp(t, nil)
	_, page := a.visit(a.client, "GET", "/account/totp", nil)
	first := secretOn(t, page)
	a.visit(a.client, "POST", "/account/totp", url.Values{"do": {"on"}, "new_code": {"zzzzzz"}, "password": {"test-pass"}})
	a.visit(a.client, "GET", "/Game", nil)
	if _, page := a.visit(a.client, "GET", "/account/totp", nil); secretOn(t, page) != first {
		t.Errorf("the QR code changed after a mistyped code")
	}
	// a page looked at again keeps its QR code for as long again
	age := func(by time.Duration) {
		a.srv.setup.mu.Lock()
		for k, s := range a.srv.setup.m {
			a.srv.setup.m[k] = setupSecret{s.secret, s.at.Add(-by)}
		}
		a.srv.setup.mu.Unlock()
	}
	age(setupFor - time.Minute)
	a.visit(a.client, "GET", "/account/totp", nil)
	age(setupFor - time.Minute)
	if _, page := a.visit(a.client, "GET", "/account/totp", nil); secretOn(t, page) != first {
		t.Errorf("the QR code changed while the page was being looked at")
	}
	other := anonymous()
	a.login(other, "ann", "test-pass")
	if _, page := a.visit(other, "GET", "/account/totp", nil); secretOn(t, page) == first {
		t.Errorf("two sessions shown one QR code")
	}
	secret, recovery := a.turnOnCodes(a.client, "test-pass")
	if secret != first {
		t.Errorf("codes turned on with %s, not the secret shown first", secret)
	}

	// a new phone: a new QR code, and a mistyped code from it keeps the
	// recovery code given with it
	_, page = a.visit(a.client, "GET", "/account/totp", nil)
	fresh := secretOn(t, page)
	if fresh == secret {
		t.Errorf("the QR code for a new phone is the old one")
	}
	_, page = a.visit(a.client, "POST", "/account/totp", url.Values{"do": {"replace"}, "new_code": {"zzzzzz"}, "code": {recovery[0]}, "password": {"test-pass"}})
	if !strings.Contains(flashOf(page), "не подошёл") {
		t.Errorf("a mistyped code from the new phone: %q", flashOf(page))
	}
	if n, _ := a.db.RecoveryCodesLeft(1); n != totp.RecoveryCount {
		t.Errorf("a mistyped new code used up a recovery code: %d left", n)
	}
	// the secret shown is gone, as after a restart: nothing to turn on
	a.srv.setup = newSetupSecrets()
	tick(t)
	_, page = a.visit(a.client, "POST", "/account/totp", url.Values{"do": {"replace"}, "new_code": {codeOf(t, fresh)}, "code": {recovery[0]}, "password": {"test-pass"}})
	if !strings.Contains(flashOf(page), "Страница устарела") {
		t.Errorf("a secret the session was not shown: %q", flashOf(page))
	}
	if c, _ := a.db.Codes(1); c.Secret != secret {
		t.Errorf("the secret changed")
	}
}

// Codes turned off while a browser is at the code step — "locale totp-off"
// on the server, or another session — end the step: it is sent to log in
// again, and no code it gives is called wrong or counted.
func TestCodesTurnedOffDuringTheCodeStep(t *testing.T) {
	a := newApp(t, nil)
	logged := watchLog(t)
	secret, _ := a.turnOnCodes(a.client, "test-pass")
	pass := url.Values{"username": {"ann"}, "password": {"test-pass"}}

	looking := anonymous()
	a.login(looking, "ann", "test-pass")
	typing := anonymous()
	a.login(typing, "ann", "test-pass")
	if _, err := a.db.ClearTOTP(1); err != nil {
		t.Fatal(err)
	}
	if _, to, _ := a.fetch(looking, "GET", "/login/code", nil); to != "/login" {
		t.Errorf("the code page once codes are off: to %q", to)
	}
	tick(t)
	if _, to, _ := a.fetch(typing, "POST", "/login/code", url.Values{"code": {codeOf(t, secret)}}); to != "/login" {
		t.Errorf("a code once codes are off: to %q", to)
	}
	if strings.Contains(logged.String(), "login failed") {
		t.Errorf("a code given as codes went off was counted:\n%s", logged.String())
	}
	if _, _, page := a.fetch(typing, "GET", "/login", nil); !strings.Contains(flashOf(page), "только что изменили") {
		t.Errorf("no word of the change: %q", flashOf(page))
	}
	if _, to, _ := a.fetch(anonymous(), "POST", "/login", pass); to != "/" {
		t.Errorf("the password alone, codes off: to %q", to)
	}
}

// A browser known to an account that never had codes keeps its mark as it
// was made before codes existed — the hash of the password alone — so an
// upgrade makes no browser a stranger; once codes were turned on and off,
// that mark is no longer good.
func TestMarksFromBeforeCodesStayGood(t *testing.T) {
	a := newApp(t, nil)
	logged := watchLog(t)
	hash, err := a.db.PassHashForUser(1)
	if err != nil {
		t.Fatal(err)
	}
	nonce := strings.Repeat("0123456789abcdef", 2)
	old := anonymous()
	u, _ := url.Parse(a.url)
	old.Jar.SetCookies(u, []*http.Cookie{{Name: a.srv.deviceCookie(1), Value: nonce + "." + a.srv.deviceSig(1, nonce, hash), Path: "/"}})
	wrong := url.Values{"username": {"ann"}, "password": {"wrong"}}

	a.fetch(old, "POST", "/login", wrong)
	if !strings.Contains(logged.String(), `login failed (known browser): ip=127.0.0.1 user="ann"`) {
		t.Fatalf("a mark from before codes is not known:\n%s", logged.String())
	}
	secret, _ := a.turnOnCodes(a.client, "test-pass")
	tick(t)
	a.visit(a.client, "POST", "/account/totp", url.Values{"do": {"off"}, "code": {codeOf(t, secret)}, "password": {"test-pass"}})
	logged.Reset()
	a.fetch(old, "POST", "/login", wrong)
	if !strings.Contains(logged.String(), `login failed: ip=127.0.0.1 user="ann"`) {
		t.Errorf("the old mark is still known after codes were on and off:\n%s", logged.String())
	}
}
