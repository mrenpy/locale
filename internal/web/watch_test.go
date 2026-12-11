package web

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"locale/internal/db"
)

// auditLines returns the audit lines logged so far, and checks that each
// has the shape the README promises.
func auditLines(t *testing.T, logged *bytes.Buffer) []string {
	t.Helper()
	shape := regexp.MustCompile(`^audit: [a-z ]+: ip=\S+ user="[^"]*"( [a-z]+=("([^"\\]|\\.)*"|\S+))*$`)
	var out []string
	for _, line := range strings.Split(logged.String(), "\n") {
		_, line, ok := strings.Cut(line, "audit: ")
		if !ok {
			continue
		}
		line = "audit: " + line
		if !shape.MatchString(line) {
			t.Errorf("an audit line of another shape: %s", line)
		}
		out = append(out, line)
	}
	return out
}

// Every security event — who was let in, who got or lost which rights, what
// goes into the game as code, what was deleted, which copy of the database
// left the server — is written to the log as an audit line, with who did it
// and from where. Nothing that changed nothing is, but for an import and a
// sync: they rewrite who says a line and what stands around it, which no
// count shows.
func TestSecurityEventsAreLogged(t *testing.T) {
	a := newApp(t, nil)
	a.srv.ipRegistrations = newThrottle(1000, time.Minute, time.Hour, time.Hour)
	logged := watchLog(t)
	const ann = `ip=127.0.0.1 user="ann"`
	want := []string{}
	expect := func(lines ...string) {
		t.Helper()
		want = append(want, lines...)
		if got := auditLines(t, logged); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("audit lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}

	// accounts: an invite, and who came by it; a request to be let in
	inviteLink := reInvite.FindStringSubmatch(flashOf(a.post("/admin/invites", url.Values{})))
	if inviteLink == nil {
		t.Fatal("no invite made")
	}
	bob := anonymous()
	a.fetch(bob, "POST", "/register", url.Values{"username": {"bob"}, "password": {"long-enough"}, "invite": {inviteLink[1]}})
	a.fetch(anonymous(), "POST", "/register", url.Values{"username": {"carol"}, "password": {"long-enough"}})
	expect("audit: invite made: "+ann+" invite=1",
		`audit: registered: ip=127.0.0.1 user="bob" role=translator invite=1 from="ann"`,
		`audit: registered: ip=127.0.0.1 user="carol" role=pending`)
	a.post("/admin/invites", url.Values{})
	a.post("/admin/invites/2/revoke", url.Values{})
	a.post("/admin/invites/2/revoke", url.Values{}) // gone already: nothing revoked
	expect("audit: invite made: "+ann+" invite=2", "audit: invite revoked: "+ann+" invite=2")
	a.post("/admin/registration", url.Values{"mode": {"invite"}})
	a.post("/admin/registration", url.Values{"mode": {"invite"}})
	expect("audit: registration set: " + ann + " mode=invite was=open")

	// rights
	bobUser, _ := a.db.UserByName("bob")
	carol, _ := a.db.UserByName("carol")
	a.post(fmt.Sprintf("/admin/users/%d/role", bobUser.ID), url.Values{"role": {"admin"}})
	a.post(fmt.Sprintf("/admin/users/%d/role", bobUser.ID), url.Values{"role": {"admin"}})
	a.post("/Game/members/add", url.Values{"user_id": {fmt.Sprint(carol.ID)}})
	a.post("/Game/members/add", url.Values{"user_id": {fmt.Sprint(carol.ID)}})
	a.post("/Game/members/remove", url.Values{"user_id": {fmt.Sprint(carol.ID)}})
	a.post("/Game/members/remove", url.Values{"user_id": {fmt.Sprint(carol.ID)}})
	a.post(fmt.Sprintf("/admin/users/%d/delete", carol.ID), url.Values{})
	expect("audit: role changed: "+ann+` account="bob" role=admin was=translator`,
		"audit: member added: "+ann+` project=Game account="carol"`,
		"audit: member removed: "+ann+` project=Game account="carol"`,
		"audit: account deleted: "+ann+` account="carol" role=pending`)

	// logging in, and one's own account
	dan, _ := a.db.CreateUser("dan", quickHash("long-enough"), "translator")
	danClient := anonymous()
	a.login(danClient, "dan", "long-enough")
	a.login(danClient, "dan", "long-enough")
	a.login(danClient, "dan", "wrong-pass") // a failure has a line of its own, not this one
	a.fetch(danClient, "POST", "/account", url.Values{"username": {"dan"}, "current_password": {"long-enough"}, "new_password": {"even-longer-one"}})
	a.fetch(danClient, "POST", "/account", url.Values{"username": {"daniel"}, "current_password": {"even-longer-one"}})
	expect(`audit: logged in: ip=127.0.0.1 user="dan" browser=new`,
		`audit: logged in: ip=127.0.0.1 user="dan" browser=known`,
		`audit: password changed: ip=127.0.0.1 user="dan"`,
		`audit: name changed: ip=127.0.0.1 user="dan" new="daniel"`)
	if !strings.Contains(logged.String(), `login failed (known browser): ip=127.0.0.1 user="dan"`) {
		t.Errorf("a failed login lost its own line")
	}
	_ = dan

	// what goes into the game
	a.upload(a.client, "/Game/import", map[string]string{"script.rpy": sampleTL})
	a.syncSet(a.client, false, map[string]string{"script.rpy": sampleTL})
	a.post("/Game/languages", url.Values{"code": {"english"}})
	a.post("/Game/languages", url.Values{"code": {"english"}})
	a.upload(a.client, "/Game/import", map[string]string{"german.rpy": strings.ReplaceAll(sampleTL, "russian", "german")})
	a.attach(a.client, "", "", map[string]string{"logo.png": "a picture"}, nil)
	a.attach(a.client, "", "", map[string]string{"logo.png": "another picture"}, nil)
	a.attach(a.client, "", "", map[string]string{"logo.png": "another picture"}, nil) // the same: nothing changes
	var id string
	for _, at := range a.attached() {
		id = fmt.Sprint(at.ID)
	}
	a.post("/Game/attachments/delete", url.Values{"id": {id}})
	a.post("/admin/model-rules", url.Values{"rules": {"Пиши на «ты»."}})
	a.post("/admin/model-rules", url.Values{"rules": {"Пиши на «ты»."}})
	a.post("/admin/model-quota", url.Values{"quota": {"50"}})
	a.post("/admin/model-quota", url.Values{"quota": {"50"}})
	expect("audit: import: "+ann+" project=Game files=1 strings=3 new=0 added=0 replaced=0",
		"audit: sync: "+ann+" project=Game strings=3 new=0 obsolete=0 revived=0 whole=false",
		"audit: language added: "+ann+" project=Game lang=english",
		"audit: import: "+ann+" project=Game files=1 strings=3 new=0 added=1 replaced=0",
		"audit: language added: "+ann+" project=Game lang=german from=import",
		"audit: attachment added: "+ann+` project=Game file="game/logo.png" size=9`,
		"audit: attachment replaced: "+ann+` project=Game file="game/logo.png" size=15`,
		"audit: attachment deleted: "+ann+` project=Game file="game/logo.png"`,
		"audit: model rules set: "+ann+" chars=13",
		"audit: model quota set: "+ann+" daily=50 was=200")

	// copies of the database
	a.post("/admin/backups", url.Values{})
	list, _ := db.ListBackups(filepath.Join(a.dataDir, "backups"))
	if len(list) != 1 {
		t.Fatalf("copies: %+v", list)
	}
	if code, _, _ := a.fetch(a.client, "GET", "/admin/backups/"+list[0].Name, nil); code != http.StatusOK {
		t.Fatalf("download: HTTP %d", code)
	}
	expect("audit: backup made: "+ann+" file="+list[0].Name, "audit: backup downloaded: "+ann+" file="+list[0].Name)

	// a person's edits undone; undoing nothing says nothing
	if err := a.db.SetTranslation(1, "russian", "Порча", "translated", bobUser.ID, db.SourceEdit); err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Format(time.DateOnly)
	a.post(fmt.Sprintf("/admin/users/%d/revert", bobUser.ID), url.Values{"since": {today}})
	a.post(fmt.Sprintf("/admin/users/%d/revert", bobUser.ID), url.Values{"since": {today}})
	expect("audit: edits reverted: " + ann + ` account="bob" since=` + today + " strings=1 left=0")

	// what is deleted; a name someone typed cannot make a line of its own
	a.post("/Game/files/delete", url.Values{"file": {"script.rpy"}})
	a.post("/new", url.Values{"name": {"Other\nlogin failed: ip=203.0.113.9 user=\"x\""}})
	p, err := a.db.ProjectByID(2)
	if err != nil {
		t.Fatal(err)
	}
	a.post("/"+p.Slug+"/delete", url.Values{"name": {p.Name}})
	name := `"Other\nlogin failed: ip=203.0.113.9 user=\"x\""`
	expect("audit: file deleted: "+ann+` project=Game file="script.rpy" strings=3`,
		"audit: project created: "+ann+" project="+p.Slug+" name="+name,
		"audit: project deleted: "+ann+" project="+p.Slug+" name="+name)
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.HasPrefix(line, "login failed: ip=203.0.113.9") {
			t.Errorf("a project's name made a line of its own: %s", line)
		}
	}

	// codes from an app: on, new recovery codes, a new phone, off; and a
	// login with them
	secret, _ := a.turnOnCodes(a.client, "test-pass")
	tick(t)
	recovery := reRecovery.FindAllString(flashOf(a.post("/account/totp", url.Values{"do": {"codes"}, "code": {codeOf(t, secret)}, "password": {"test-pass"}})), -1)
	if len(recovery) == 0 {
		t.Fatal("no new recovery codes")
	}
	fresh := secretOn(t, a.get("/account/totp"))
	tick(t)
	a.post("/account/totp", url.Values{"do": {"replace"}, "new_code": {codeOf(t, fresh)}, "code": {recovery[0]}, "password": {"test-pass"}})
	expect("audit: totp on: "+ann, "audit: recovery codes renewed: "+ann, "audit: totp replaced: "+ann)
	c := anonymous()
	a.login(c, "ann", "test-pass")
	tick(t)
	a.fetch(c, "POST", "/login/code", url.Values{"code": {codeOf(t, fresh)}})
	tick(t)
	a.post("/account/totp", url.Values{"do": {"off"}, "code": {codeOf(t, fresh)}, "password": {"test-pass"}})
	expect("audit: logged in: "+ann+" browser=new code=app", "audit: totp off: "+ann)

	// a link to set a new password, and the password set through it
	key := a.resetLink("2")
	a.fetch(anonymous(), "POST", "/reset", url.Values{"key": {key}, "password": {"bob-new-pass"}})
	expect("audit: reset link made: "+ann+` account="bob"`, `audit: password reset: ip=127.0.0.1 user="bob"`)
}

// With ACCESS_LOG=1 every request gets a line, with who made it wherever the
// login is looked up; without it, none does. A line keeps no secret from the
// address and no line break someone put in it, and counts only the bytes
// that went out.
func TestAccessLog(t *testing.T) {
	a := newApp(t, nil)
	logged := watchLog(t)
	a.get("/Game")
	if strings.Contains(logged.String(), "access: ") {
		t.Fatalf("an access log nobody asked for:\n%s", logged.String())
	}

	a.srv.SetAccessLog(true)
	ts := httptest.NewServer(a.srv.Handler())
	defer ts.Close()
	a.url = ts.URL
	c := anonymous()
	a.fetch(c, "GET", "/login", nil)
	a.login(c, "ann", "test-pass")
	a.fetch(c, "GET", "/Game", nil)
	a.fetch(c, "GET", "/login", nil)
	a.fetch(c, "GET", "/healthz", nil)
	a.fetch(c, "GET", "/register?invite=a-secret-token", nil)
	a.fetch(c, "GET", "/Game/x%0Alogin%20failed:%20ip=203.0.113.9", nil)
	a.fetch(c, "POST", "/Game/languages", url.Values{"code": {"english"}})
	a.fetch(c, "HEAD", "/Game", nil)
	a.fetch(c, "GET", "/static/style.css", nil)
	a.fetch(c, "POST", "/logout", url.Values{})
	a.fetch(c, "GET", "/login", nil)
	a.db.SetSetting(SettingRegistration, RegistrationOpen)
	a.fetch(c, "POST", "/register", url.Values{"username": {"eve"}, "password": {"test-pass"}})

	var lines []string
	for _, line := range strings.Split(logged.String(), "\n") {
		if _, rest, ok := strings.Cut(line, "access: "); ok {
			lines = append(lines, rest)
		}
	}
	for i, want := range []string{
		`^ip=127\.0\.0\.1 user=- GET /login 200 [1-9]\d* \d+(\.\d+)?(µs|ms|s)$`,
		`^ip=127\.0\.0\.1 user="ann" POST /login 303 0 `,
		`^ip=127\.0\.0\.1 user="ann" GET /Game 200 [1-9]\d* `,
		`^ip=127\.0\.0\.1 user="ann" GET /login 303 \d+ `, // logged in: sent home
		`^ip=127\.0\.0\.1 user="ann" GET /register 200 `,  // logged in, an invite opened
		`^ip=127\.0\.0\.1 user="ann" GET /Game/x%0Alogin%20failed:%20ip=203\.0\.113\.9 404 `,
		`^ip=127\.0\.0\.1 user="ann" POST /Game/languages 303 0 `,
		`^ip=127\.0\.0\.1 user="ann" HEAD /Game 200 0 `,
		`^ip=127\.0\.0\.1 user=- GET /static/style\.css 200 [1-9]\d* `,
		`^ip=127\.0\.0\.1 user="ann" POST /logout 303 0 `,
		`^ip=127\.0\.0\.1 user=- GET /login 200 `,
		`^ip=127\.0\.0\.1 user="eve" POST /register 303 0 `,
	} {
		if i >= len(lines) || !regexp.MustCompile(want).MatchString(lines[i]) {
			t.Fatalf("line %d is not %s:\n%s", i+1, want, strings.Join(lines, "\n"))
		}
	}
	if len(lines) != 12 {
		t.Errorf("lines: %d, want 12 (none for /healthz)", len(lines))
	}
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.Contains(line, "a-secret-token") || strings.HasPrefix(line, "login failed: ip=203.0.113.9") {
			t.Errorf("a line from what the address carried: %s", line)
		}
	}
}

// A server error's line names the path asked for, but a line break coded
// into the address does not start a line of its own.
func TestErrorLinesKeepThePathOnOneLine(t *testing.T) {
	a := newApp(t, nil)
	logged := watchLog(t)
	r := httptest.NewRequest("GET", "/Game/x%0Alogin%20failed:%20ip=203.0.113.9%20user=", nil)
	a.srv.fail(httptest.NewRecorder(), r, http.StatusInternalServerError, "boom")
	if !strings.Contains(logged.String(), "GET /Game/x%0Alogin%20failed:%20ip=203.0.113.9%20user= from 192.0.2.1: boom") {
		t.Errorf("the log:\n%s", logged.String())
	}
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.HasPrefix(line, "login failed") {
			t.Errorf("a path made a line of its own: %s", line)
		}
	}
}

// What a client sends as the method goes into a line quoted unless it is a
// plain token — HTTP/2 lets spaces, quotes and any bytes in; a request whose
// handler panics still gets its line, and one with no path gets "-" for it.
func TestAccessLogOddRequests(t *testing.T) {
	a := newApp(t, nil)
	logged := watchLog(t)
	a.srv.SetAccessLog(true)
	r := httptest.NewRequest("GET", "/Game", nil)
	r.Method = "GET user=\"ann\" \xff"
	a.srv.LogRequests(http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), r)
	a.srv.fail(httptest.NewRecorder(), r, http.StatusInternalServerError, "boom")
	want := `"GET user=\"ann\" \xff"`
	if strings.Count(logged.String(), want) != 2 || !utf8.ValidString(logged.String()) {
		t.Errorf("the log:\n%s", logged.String())
	}

	logged.Reset()
	r = httptest.NewRequest("GET", "/Game/broken", nil)
	func() {
		defer func() { recover() }()
		a.srv.LogRequests(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("a bug") })).ServeHTTP(httptest.NewRecorder(), r)
	}()
	if !strings.Contains(logged.String(), "access: ip=192.0.2.1 user=- GET /Game/broken 500 0 ") {
		t.Errorf("a panic's line:\n%s", logged.String())
	}

	// a request with no path at all keeps the fields in their places
	logged.Reset()
	a.srv.LogRequests(http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("CONNECT", "example.com:443", nil))
	a.srv.LogRequests(http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "http://example.com", nil))
	for _, want := range []string{"user=- CONNECT - 404 ", "user=- GET - 404 "} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("no %q in the log:\n%s", want, logged.String())
		}
	}
}

// The access log stands between a handler and the connection: what needs
// the connection — more time for a long download — still reaches it.
func TestAccessLogLetsDeadlinesThrough(t *testing.T) {
	conn := &deadlineWriter{ResponseWriter: httptest.NewRecorder()}
	aw := &accessWriter{ResponseWriter: conn}
	allowLong(aw, true)
	if conn.read.IsZero() || conn.write.IsZero() {
		t.Errorf("the deadlines did not reach the connection")
	}
	aw.WriteHeader(http.StatusPartialContent)
	io.WriteString(aw, "12345")
	if aw.status != http.StatusPartialContent || aw.size != 5 {
		t.Errorf("noted %d, %d bytes", aw.status, aw.size)
	}
}

type deadlineWriter struct {
	http.ResponseWriter
	read, write time.Time
}

func (d *deadlineWriter) SetReadDeadline(t time.Time) error  { d.read = t; return nil }
func (d *deadlineWriter) SetWriteDeadline(t time.Time) error { d.write = t; return nil }

// /healthz answers anyone "ok" while the database answers, and 503 when it
// does not; a project cannot take its address.
func TestHealthz(t *testing.T) {
	a := newApp(t, nil)
	c := anonymous()
	health := func() (int, string, http.Header) {
		t.Helper()
		resp, err := c.Get(a.url + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), resp.Header
	}
	if code, body, h := health(); code != http.StatusOK || body != "ok\n" || h.Get("Cache-Control") != "no-store" || !strings.HasPrefix(h.Get("Content-Type"), "text/plain") {
		t.Errorf("healthy: HTTP %d %q %v", code, body, h)
	}
	if resp, err := c.Head(a.url + "/healthz"); err != nil || resp.StatusCode != http.StatusOK {
		t.Errorf("HEAD: %v %v", resp, err)
	}

	// holding the write connection (e.g. a backup or import) does not make
	// /healthz fail: it reads through the read pool
	a.srv.healthWait = 100 * time.Millisecond
	tx, err := a.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if code, body, _ := health(); code != http.StatusOK || body != "ok\n" {
		t.Errorf("while a write runs: HTTP %d %q", code, body)
	}
	tx.Rollback()

	// a project named so gets another address
	a.post("/new", url.Values{"name": {"healthz"}})
	if p, err := a.db.ProjectByID(2); err != nil || strings.EqualFold(p.Slug, "healthz") {
		t.Errorf("the project: %+v, %v", p, err)
	}
	if code, body, _ := health(); code != http.StatusOK || body != "ok\n" {
		t.Errorf("after the project: HTTP %d %q", code, body)
	}

	// when the database itself cannot be read, /healthz answers 503 and logs it
	logged := watchLog(t)
	a.db.Close()
	if code, body, _ := health(); code != http.StatusServiceUnavailable || body != "база данных не отвечает\n" {
		t.Errorf("database closed: HTTP %d %q", code, body)
	}
	if !strings.Contains(logged.String(), "healthz: the database does not answer") {
		t.Errorf("the log says nothing:\n%s", logged.String())
	}
}

// Holding the write connection (as VACUUM INTO or a big import does) must not
// make /healthz return 503 or freeze read-only GET pages.
func TestHealthzAndGetPagesRespondWhileAWriteRuns(t *testing.T) {
	a := newApp(t, nil)
	bob := a.translator()
	a.srv.healthWait = 300 * time.Millisecond

	tx, err := a.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	check := func(name string, c *http.Client, path string, wantBody string) {
		t.Helper()
		done := make(chan error, 1)
		var code int
		var body string
		go func() {
			resp, err := c.Get(a.url + path)
			if err != nil {
				done <- err
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			code, body = resp.StatusCode, string(b)
			done <- nil
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("%s: %v", name, err)
			} else if code != http.StatusOK || !strings.Contains(body, wantBody) {
				t.Errorf("%s: HTTP %d, missing %q", name, code, wantBody)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("%s blocked while the write connection was held", name)
		}
	}

	check("healthz", anonymous(), "/healthz", "ok\n")
	check("home (admin)", a.client, "/", "Game")
	check("project (admin)", a.client, "/Game/russian", "Umm")
	check("editor (admin)", a.client, "/Game/russian/2", "Umm")
	check("project (translator)", bob, "/Game/russian", "Umm")
	check("editor (translator)", bob, "/Game/russian/2", "Umm")
}

// The fail2ban filter of deploy/linux (README) catches every failed login,
// with the address it came from, and nothing else: text someone typed where
// it is logged — a name at the login form, a project's title — makes no
// line that bans another address.
func TestFail2banFilterCatchesFailedLogins(t *testing.T) {
	conf, err := os.ReadFile(filepath.Join("..", "..", "deploy", "linux", "fail2ban", "filter.d", "locale.conf"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^failregex\s*=\s*(.+)$`).FindSubmatch(conf)
	if m == nil {
		t.Fatalf("no failregex in the filter:\n%s", conf)
	}
	// fail2ban matches after a syslog prefix, if there is one (the journal
	// gives locale's lines none), and takes an address where <HOST> stands
	expr := strings.Replace(string(m[1]), "%(__prefix_line)s", "", 1)
	expr = strings.Replace(expr, "<HOST>", `([0-9A-Fa-f.:]+)`, 1)
	filter := regexp.MustCompile(expr)

	a := newApp(t, nil)
	proxies, err := ParseProxies("127.0.0.1, ::1")
	if err != nil {
		t.Fatal(err)
	}
	a.srv.SetNetwork(Network{TrustedProxies: proxies})
	logged := watchLog(t)
	bait := "login failed: ip=6.6.6.6 user="
	for _, try := range [][2]string{{"198.51.100.7", "ann"}, {"2001:db8::7", "nobody"}, {"203.0.113.9", "x " + bait}} {
		a.send(anonymous(), "POST", "/login", map[string]string{"X-Forwarded-For": try[0]}, url.Values{"username": {try[1]}, "password": {"wrong-pass"}})
	}
	a.post("/new", url.Values{"name": {bait}})
	if !strings.Contains(logged.String(), `name="`+bait+`"`) {
		t.Fatalf("the project's title is not in the log:\n%s", logged.String())
	}

	date := regexp.MustCompile(`^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d `) // in a file; fail2ban takes it off
	var banned []string
	for _, line := range strings.Split(logged.String(), "\n") {
		if m := filter.FindStringSubmatch(date.ReplaceAllString(line, "")); m != nil {
			banned = append(banned, m[1])
		}
	}
	if got, want := strings.Join(banned, " "), "198.51.100.7 2001:db8::7 203.0.113.9"; got != want {
		t.Errorf("the filter bans %q, want %q; the log:\n%s", got, want, logged.String())
	}
}

// Hammering a single account with 15 failed logins from one IP must produce
// enough failregex matches (>= 10, jail.d/locale.local's maxretry) to trigger
// a ban even after accountLogins starts refusing attempts.
func TestFail2banFilterCatchesSingleAccountBruteForce(t *testing.T) {
	conf, err := os.ReadFile(filepath.Join("..", "..", "deploy", "linux", "fail2ban", "filter.d", "locale.conf"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^failregex\s*=\s*(.+)$`).FindSubmatch(conf)
	if m == nil {
		t.Fatalf("no failregex in the filter:\n%s", conf)
	}
	expr := strings.Replace(string(m[1]), "%(__prefix_line)s", "", 1)
	expr = strings.Replace(expr, "<HOST>", `([0-9A-Fa-f.:]+)`, 1)
	filter := regexp.MustCompile(expr)

	a := newApp(t, nil)
	proxies, err := ParseProxies("127.0.0.1, ::1")
	if err != nil {
		t.Fatal(err)
	}
	a.srv.SetNetwork(Network{TrustedProxies: proxies})
	logged := watchLog(t)

	for i := 0; i < 15; i++ {
		a.send(anonymous(), "POST", "/login", map[string]string{"X-Forwarded-For": "198.51.100.8"}, url.Values{"username": {"ann"}, "password": {"wrong-pass"}})
	}

	date := regexp.MustCompile(`^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d `)
	hits := 0
	for _, line := range strings.Split(logged.String(), "\n") {
		if sm := filter.FindStringSubmatch(date.ReplaceAllString(line, "")); sm != nil && sm[1] == "198.51.100.8" {
			hits++
		}
	}
	if hits < 10 {
		t.Errorf("failregex matched only %d lines for 15 single-account failures (want >= 10); log:\n%s", hits, logged.String())
	}
}

// HTTP 500 details are logged on the server and shown to admins, but non-admins
// and anonymous visitors see a generic Russian error without internal paths.
func TestInternalErrorsAreMaskedForNonAdmins(t *testing.T) {
	a := newApp(t, nil)
	_ = a.translator()
	annUser, _ := a.db.UserByName("ann")
	bobUser, _ := a.db.UserByName("bob")

	const secretErr = "sqlite: /var/lib/locale/locale.db: database disk image is malformed"
	logged := watchLog(t)

	callFail := func(u *db.User) string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/Game/russian", nil)
		if u != nil {
			req = req.WithContext(context.WithValue(req.Context(), ctxUser, u))
		}
		a.srv.fail(rec, req, http.StatusInternalServerError, secretErr)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("code = %d, want 500", rec.Code)
		}
		return rec.Body.String()
	}

	for name, u := range map[string]*db.User{"anonymous": nil, "translator": bobUser} {
		body := callFail(u)
		if strings.Contains(body, "/var/lib/locale") || strings.Contains(body, "sqlite") {
			t.Errorf("%s saw raw internal error in HTTP 500 page", name)
		}
		if !strings.Contains(body, "Внутренняя ошибка сервера") {
			t.Errorf("%s did not see generic server error message", name)
		}
	}
	if adminBody := callFail(annUser); !strings.Contains(adminBody, secretErr) {
		t.Errorf("admin did not see diagnostic error details")
	}
	if strings.Count(logged.String(), secretErr) != 3 {
		t.Errorf("server log missed internal error details:\n%s", logged.String())
	}
}

// Database errors in s.language and exportLang fail closed with HTTP 500
// instead of returning a misleading 404 or exporting broken markup.
func TestLanguageAndExportFailClosedOnDBError(t *testing.T) {
	a := newApp(t, nil)
	annUser, _ := a.db.UserByName("ann")
	p, _ := a.db.ProjectBySlug("Game")
	a.db.Close()

	// s.language must return 500, not 404 "нет языка"
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/Game/russian", nil)
	req.SetPathValue("lang", "russian")
	req = req.WithContext(context.WithValue(req.Context(), ctxUser, annUser))
	if _, _, ok := a.srv.language(rec, req, p); ok || rec.Code != http.StatusInternalServerError {
		t.Errorf("language on DB error: ok=%v HTTP %d, want false / 500", ok, rec.Code)
	}

	// exportLang must fail with 500 when the verdicts of the checks cannot
	// be read, rather than export without them (fail closed, never skip QA).
	a2 := newApp(t, nil)
	if _, err := a2.db.Exec(`DROP TABLE translations;
		CREATE TABLE translations(string_id INTEGER, language TEXT, text TEXT);
		INSERT INTO translations VALUES(2, 'russian', 'Эй… {i}не закрыт')`); err != nil {
		t.Fatal(err)
	}
	code, _, body := a2.fetch(a2.client, "GET", "/Game/russian/export", nil)
	if code != http.StatusInternalServerError {
		t.Errorf("exportLang when the checks cannot be read: HTTP %d (body len %d), want 500", code, len(body))
	}
}
