package web

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"
)

// post sends a body as it is, with no redirect followed, and returns the
// status, the Retry-After header and the page.
func (a *app) postRaw(c *http.Client, path, contentType string, body io.Reader) (int, string, string) {
	a.t.Helper()
	req, err := http.NewRequest("POST", a.url+path, body)
	if err != nil {
		a.t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	still := *c
	still.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := still.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Retry-After"), string(page)
}

func multipartBody(field, content string) (string, io.Reader) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile(field, "x.bin")
	io.WriteString(part, content)
	mw.Close()
	return mw.FormDataContentType(), &body
}

func anonymous() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

// What a request may send is bounded, for those who are logged in and,
// more tightly, for those who are not.
func TestRequestBodyLimits(t *testing.T) {
	a := newApp(t, nil)
	form := "application/x-www-form-urlencoded"

	// no account needed to try these: a name and a password, or a code, fit
	// in 16 KB
	big := url.Values{"username": {strings.Repeat("a", 20<<10)}, "password": {"x"}}.Encode()
	for _, path := range []string{"/login", "/login/code", "/register", "/reset"} {
		if code, _, page := a.postRaw(anonymous(), path, form, strings.NewReader(big)); code != http.StatusRequestEntityTooLarge || !strings.Contains(page, "Слишком большой запрос") {
			t.Errorf("%s with 20 KB: HTTP %d", path, code)
		}
		ct, body := multipartBody("password", strings.Repeat("x", 1<<20))
		if code, _, _ := a.postRaw(anonymous(), path, ct, body); code != http.StatusUnsupportedMediaType {
			t.Errorf("%s with a file: HTTP %d", path, code)
		}
	}
	if n, _ := a.db.CountUsers(); n != 1 {
		t.Errorf("users after refused registrations: %d", n)
	}
	// a plain login is a small form, and goes through
	if code, to, _ := a.fetch(anonymous(), "POST", "/login", url.Values{"username": {"ann"}, "password": {"test-pass"}}); code != http.StatusSeeOther || to != "/" {
		t.Errorf("an ordinary login: HTTP %d to %q", code, to)
	}

	// a member's forms: up to 4 MB, and no files but where files are sent
	huge := url.Values{"about": {strings.Repeat("я", 3<<20)}}.Encode() // 6 MB as UTF-8, more encoded
	if code, _, _ := a.postRaw(a.client, "/Game/context", form, strings.NewReader(huge)); code != http.StatusRequestEntityTooLarge {
		t.Errorf("a 6 MB context: HTTP %d", code)
	}
	if p, _ := a.db.ProjectBySlug("Game"); p.Notes != "" {
		t.Errorf("the refused notes were saved")
	}
	ct, body := multipartBody("text", "Привет")
	if code, _, _ := a.postRaw(a.client, "/Game/russian/2/save", ct, body); code != http.StatusUnsupportedMediaType {
		t.Errorf("a file sent to the editor: HTTP %d", code)
	}
	// the upload forms still take files, and their own limits stand
	if code, page := a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": endingTL}); code != http.StatusOK || !strings.Contains(flashOf(page), "Импорт: 1 файл") {
		t.Errorf("an import: HTTP %d, %q", code, flashOf(page))
	}

	// a translation is a line of the game, not a book
	page := a.post("/Game/russian/2/save", url.Values{"text": {strings.Repeat("ы", 40<<10)}, "action": {"save"}})
	if msg := flashOf(page); !strings.Contains(msg, "длиннее 64 КБ") || a.text(2) != "" {
		t.Errorf("an 80 KB translation: %q, stored %d bytes", msg, len(a.text(2)))
	}
	a.post("/Game/russian/2/save", url.Values{"text": {"Эй…"}, "action": {"save"}})
	if a.text(2) != "Эй…" {
		t.Errorf("an ordinary translation was not saved: %q", a.text(2))
	}
}

// Checking and hashing passwords waits for a free slot, and a server busy
// with them answers so instead of piling up work.
func TestPasswordWorkIsBounded(t *testing.T) {
	a := newApp(t, nil)
	a.srv.hashWait = 20 * time.Millisecond
	for i := 0; i < cap(a.srv.hashSlots); i++ {
		a.srv.hashSlots <- struct{}{} // every slot taken
	}

	code, retry, page := a.postRaw(anonymous(), "/login", "application/x-www-form-urlencoded",
		strings.NewReader(url.Values{"username": {"ann"}, "password": {"test-pass"}}.Encode()))
	if code != http.StatusServiceUnavailable || retry != "5" || !strings.Contains(page, "Сервер занят") {
		t.Errorf("a login while busy: HTTP %d, Retry-After %q", code, retry)
	}
	if code, _, _ := a.fetch(anonymous(), "POST", "/register", url.Values{"username": {"bob"}, "password": {"test-pass"}}); code != http.StatusServiceUnavailable {
		t.Errorf("a registration while busy: HTTP %d", code)
	}
	if _, err := a.db.UserByName("bob"); err == nil {
		t.Errorf("a registration refused for being busy created the user")
	}
	if code, _, _ := a.fetch(a.client, "POST", "/account", url.Values{"username": {"ann"}, "current_password": {"test-pass"}, "new_password": {"another-pass"}}); code != http.StatusServiceUnavailable {
		t.Errorf("a password change while busy: HTTP %d", code)
	}

	// a name nobody has is checked all the same: how long it takes must not
	// tell which names exist
	if code, _, _ := a.fetch(anonymous(), "POST", "/login", url.Values{"username": {"nobody"}, "password": {"x"}}); code != http.StatusServiceUnavailable {
		t.Errorf("an unknown name while busy: HTTP %d", code)
	}
	c := anonymous()
	a.fetch(c, "POST", "/register", url.Values{"username": {"ANN"}, "password": {"test-pass"}})
	if _, _, page := a.fetch(c, "GET", "/register", nil); !strings.Contains(flashOf(page), "Это имя уже занято") {
		t.Errorf("a taken name while busy: %q", flashOf(page))
	}

	for i := 0; i < cap(a.srv.hashSlots); i++ {
		<-a.srv.hashSlots
	}
	if code, to, _ := a.fetch(anonymous(), "POST", "/login", url.Values{"username": {"ann"}, "password": {"test-pass"}}); code != http.StatusSeeOther || to != "/" {
		t.Errorf("a login once free: HTTP %d to %q", code, to)
	}
	if len(a.srv.hashSlots) != 0 {
		t.Errorf("slots left taken: %d", len(a.srv.hashSlots))
	}
}

func TestHTTPServerHasTimeouts(t *testing.T) {
	hs := HTTPServer("127.0.0.1:0", http.NotFoundHandler())
	if hs.ReadHeaderTimeout != 10*time.Second || hs.ReadTimeout == 0 || hs.IdleTimeout == 0 || hs.MaxHeaderBytes != 64<<10 {
		t.Errorf("limits: %+v", hs)
	}
	// a response may take longer than the editor waits for the model
	if hs.WriteTimeout <= llmTimeout {
		t.Errorf("write timeout %s is not above the model's %s", hs.WriteTimeout, llmTimeout)
	}
}

// Close stops the server's own work — a model's run, the backups — and waits for it.
func TestCloseStopsBackgroundWork(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	model := newModelAPI(t)
	model.reply = func(int, []askedLine) (int, string) { <-release; return http.StatusOK, answer("stop", "{}") }
	a := newApp(t, model.client())
	a.quick(1)
	a.srv.StartBackups(3)

	if code, _, _ := a.fetch(a.client, "POST", "/Game/russian/translate", url.Values{"file": {"script.rpy"}}); code != http.StatusSeeOther {
		t.Fatalf("start: HTTP %d", code)
	}
	job := a.srv.fileJobFor(1, "russian")
	if job == nil {
		t.Fatal("no run")
	}

	closed := make(chan struct{})
	go func() { a.srv.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(15 * time.Second):
		t.Fatal("Close did not return")
	}
	select {
	case <-job.ended:
	default:
		t.Fatal("the run is still going after Close")
	}
	if job.state != jobStopped {
		t.Errorf("the run ended as %q", job.state)
	}
	if a.srv.stopCtx.Err() == nil {
		t.Errorf("stopCtx was not cancelled by Close")
	}
	a.srv.Close() // twice is harmless
}
