package web

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
)

// fetch requests a page without following redirects, and returns the status,
// where it redirects to, and the body.
func (a *app) fetch(c *http.Client, method, path string, form url.Values) (int, string, string) {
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
	still := *c
	still.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := still.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), string(page)
}

func TestProjectAddresses(t *testing.T) {
	a := newApp(t, nil)

	// a new project is addressed by its title
	if code, to, _ := a.fetch(a.client, "POST", "/new", url.Values{"name": {"The Question"}}); code != http.StatusSeeOther || to != "/The_Question" {
		t.Fatalf("new project: HTTP %d to %q", code, to)
	}
	// a second one of the same name still gets an address of its own
	if _, to, _ := a.fetch(a.client, "POST", "/new", url.Values{"name": {"The question"}}); to != "/The_question_2" {
		t.Errorf("namesake: %q", to)
	}
	// and one named like a page of the site does not take that page's place
	if _, to, _ := a.fetch(a.client, "POST", "/new", url.Values{"name": {"Admin"}}); to != "/Admin_2" {
		t.Errorf("reserved title: %q", to)
	}
	if home := a.get("/"); !strings.Contains(home, `href="/The_Question"`) || !strings.Contains(home, `href="/Game"`) {
		t.Errorf("the list of projects does not link to them by name")
	}

	// the list: at the project's own address in its first language, and at the language's
	for _, path := range []string{"/Game", "/Game/russian", "/game/russian", "/Game/russian/"} {
		code, _, page := a.fetch(a.client, "GET", path, nil)
		if code != http.StatusOK || !strings.Contains(page, `href="/Game/russian/2"`) {
			t.Errorf("%s: HTTP %d, no link to string 2", path, code)
		}
		if !strings.Contains(page, `action="/Game/russian"`) || strings.Contains(page, `name="lang"`) {
			t.Errorf("%s: the search form does not post to the list's own address", path)
		}
	}
	// filters stay in the query string, the language does not go there
	page := a.get("/Game/russian?status=untranslated")
	if !strings.Contains(page, `href="/Game/russian/2?status=untranslated"`) || strings.Contains(page, "/projects/") {
		t.Errorf("filtered list: links lost the filter, or old addresses are left")
	}
	if !strings.Contains(page, `href="/Game/russian/export?format=zip"`) || !strings.Contains(page, `href="/Game/settings?lang=russian"`) ||
		!strings.Contains(a.get("/Game/settings?lang=russian"), `href="/Game/context?lang=russian"`) {
		t.Errorf("the project's tools are not linked at their new addresses")
	}

	// the editor
	code, _, editor := a.fetch(a.client, "GET", "/Game/russian/2?status=untranslated", nil)
	if code != http.StatusOK || !strings.Contains(editor, "Umm") || !strings.Contains(editor, "№ 2") {
		t.Fatalf("editor: HTTP %d", code)
	}
	for _, want := range []string{
		`action="/Game/russian/2/save?status=untranslated"`,
		`href="/Game/russian/3?status=untranslated"`, // the next untranslated string
		`href="/Game/russian?status=untranslated"`,   // back to the list
	} {
		if !strings.Contains(editor, want) {
			t.Errorf("editor lacks %s", want)
		}
	}
	// saving goes on to the next string of the list, by its number
	code, to, _ := a.fetch(a.client, "POST", "/Game/russian/2/save?status=untranslated", url.Values{"text": {"Эй…"}, "action": {"next"}})
	if code != http.StatusSeeOther || to != "/Game/russian/3?status=untranslated" {
		t.Errorf("save and next: HTTP %d to %q", code, to)
	}
	if tr, _ := a.db.TranslationFor(2, "russian"); tr.Text != "Эй…" {
		t.Errorf("saved text: %q", tr.Text)
	}

	// what is not there
	for path, want := range map[string]string{
		"/Game/german":         "нет языка «german»",
		"/Game/german/2":       "нет языка «german»",
		"/Game/russian/99":     "нет строки № 99",
		"/Game/russian/02":     "Такой страницы нет",
		"/Game/russian/2/save": "Такой страницы нет", // only posted to
		"/Nope":                "Такого проекта нет",
		"/Nope/russian/1":      "Такого проекта нет",
		"/Game/russian/2/3/4":  "Такой страницы нет",
		"/projects/7":          "Такой страницы нет",
		"/projects/1/strings":  "Такой страницы нет",
	} {
		if code, _, page := a.fetch(a.client, "GET", path, nil); code != http.StatusNotFound || !strings.Contains(page, want) {
			t.Errorf("%s: HTTP %d, want 404 with %q", path, code, want)
		}
	}
	// a save into a language the project lacks lands nowhere
	if code, _, _ := a.fetch(a.client, "POST", "/Game/german/2/save", url.Values{"text": {"Hallo"}}); code != http.StatusNotFound {
		t.Errorf("save into a missing language: HTTP %d", code)
	}
}

func TestNumbersArePerProject(t *testing.T) {
	a := newApp(t, nil)
	a.post("/new", url.Values{"name": {"Other"}})
	a.upload(a.client, "/Other/import", map[string]string{"script.rpy": strings.ReplaceAll(sampleTL, "Silence.", "Second game.")})

	// both projects count their strings from one
	if page := a.get("/Other/russian/3"); !strings.Contains(page, "Second game.") {
		t.Errorf("/Other/russian/3 is not the third string of that project")
	}
	if page := a.get("/Game/russian/3"); !strings.Contains(page, "Silence.") || strings.Contains(page, "Second game.") {
		t.Errorf("/Game/russian/3 is not the third string of that project")
	}
	// a save lands in the project of the address
	a.post("/Other/russian/3/save", url.Values{"text": {"Вторая игра."}, "action": {"save"}})
	if tr, _ := a.db.TranslationFor(3, "russian"); tr.Text != "" {
		t.Errorf("the save went to the first project: %q", tr.Text)
	}
	if tr, _ := a.db.TranslationFor(6, "russian"); tr.Text != "Вторая игра." {
		t.Errorf("the save did not reach the second project: %q", tr.Text)
	}
	// the same line translated in the other project is offered with a link there
	if page := a.get("/Game/russian/1"); !strings.Contains(page, `href="/Other/russian/1"`) {
		t.Errorf("a suggestion from the other project does not link to its string")
	}
}

func TestOldAddressesRedirect(t *testing.T) {
	a := newApp(t, nil)
	a.post("/new", url.Values{"name": {"Other"}})
	a.upload(a.client, "/Other/import", map[string]string{"script.rpy": sampleTL})

	for from, want := range map[string]string{
		"/projects/new": "/new",
		"/projects/1":   "/Game/russian",
		"/projects/1?lang=russian&status=untranslated&q=hey&page=1": "/Game/russian?q=hey&status=untranslated",
		"/projects/1/strings/2?lang=russian":                        "/Game/russian/2",
		"/projects/1/strings/2":                                     "/Game/russian/2",
		"/projects/1/strings/2?lang=russian&status=untranslated":    "/Game/russian/2?status=untranslated",
		// ids ran through all projects; numbers start over in each
		"/projects/2/strings/5?lang=russian":                 "/Other/russian/2",
		"/projects/1/context?lang=russian":                   "/Game/context?lang=russian",
		"/projects/1/replace?lang=russian&find=x":            "/Game/russian/replace?find=x",
		"/projects/1/export?lang=russian&format=zip":         "/Game/russian/export?format=zip",
		"/projects/1/export?force=1&format=zip&lang=russian": "/Game/russian/export?force=1&format=zip",
	} {
		if code, to, _ := a.fetch(a.client, "GET", from, nil); code != http.StatusFound || to != want {
			t.Errorf("%s: HTTP %d to %q, want %q", from, code, to, want)
		}
	}
	// a string of another project is not found under this one
	if code, _, _ := a.fetch(a.client, "GET", "/projects/1/strings/5?lang=russian", nil); code != http.StatusNotFound {
		t.Errorf("a string of another project: HTTP %d", code)
	}
	// old addresses were only ever read; nothing is posted to them
	if code, _, _ := a.fetch(a.client, "POST", "/projects/1/strings/2/save?lang=russian", url.Values{"text": {"x"}}); code != http.StatusNotFound {
		t.Errorf("post to an old address: HTTP %d", code)
	}
	if tr, _ := a.db.TranslationFor(2, "russian"); tr.Text != "" {
		t.Errorf("a post to an old address was saved: %q", tr.Text)
	}
}

func TestProjectNamesDoNotLeak(t *testing.T) {
	a := newApp(t, nil)
	a.post("/new", url.Values{"name": {"Secret"}})

	jar, _ := cookiejar.New(nil)
	bob := &http.Client{Jar: jar}
	resp, _ := bob.PostForm(a.url+"/register", url.Values{"username": {"bob"}, "password": {"test-pass"}})
	resp.Body.Close()
	a.db.SetUserRole(2, "translator")
	a.db.AddMember(1, 2)

	if code, _, _ := a.fetch(bob, "GET", "/Game/russian/2", nil); code != http.StatusOK {
		t.Fatalf("a member cannot open the project: HTTP %d", code)
	}
	// a project bob is not in answers exactly as one that does not exist
	codeIn, _, pageIn := a.fetch(bob, "GET", "/Secret", nil)
	codeNo, _, pageNo := a.fetch(bob, "GET", "/Nothing", nil)
	if codeIn != http.StatusNotFound || codeNo != http.StatusNotFound {
		t.Errorf("HTTP %d for a project of others, %d for none", codeIn, codeNo)
	}
	cut := func(page string) string { // the message, without the page around it
		_, rest, _ := strings.Cut(page, "<main")
		return rest
	}
	if cut(pageIn) != cut(pageNo) || strings.Contains(pageIn, "Secret") {
		t.Errorf("the two answers differ, or name the project")
	}
	// nor do old addresses tell
	if code, to, _ := a.fetch(bob, "GET", "/projects/2", nil); code != http.StatusNotFound || to != "" {
		t.Errorf("old address of a project of others: HTTP %d to %q", code, to)
	}
	// and nothing can be posted there
	if code, _, _ := a.fetch(bob, "POST", "/Secret/languages", url.Values{"code": {"russian"}}); code != http.StatusNotFound {
		t.Errorf("post to a project of others: HTTP %d", code)
	}
}

// Suggestions from other projects only show projects the user is a member of
// (or all projects for an admin) and never include obsolete strings.
func TestPrivateProjectDoesNotLeakThroughSuggestions(t *testing.T) {
	a := newApp(t, nil)
	bob := a.translator()
	bobUser, err := a.db.UserByName("bob")
	if err != nil {
		t.Fatal(err)
	}

	// SecretProject: bob is NOT a member; has a translation of string 2's source
	a.post("/new", url.Values{"name": {"SecretProject"}})
	secretTL := strings.Replace(sampleTL, `m ""`, `m "Секретный перевод."`, 1)
	a.upload(a.client, "/SecretProject/import", map[string]string{"script.rpy": secretTL})

	// SharedProject: bob IS a member; has a live translation and an obsolete one
	a.post("/new", url.Values{"name": {"SharedProject"}})
	shared, err := a.db.ProjectBySlug("SharedProject")
	if err != nil {
		t.Fatal(err)
	}
	a.db.AddMember(shared.ID, bobUser.ID)
	sharedTL := strings.Replace(sampleTL, `m ""`, `m "Общий перевод."`, 1) + `
# game/script.rpy:99
translate russian start_old_copy:

    # m "Hey... {i}Umm{/i}..."
    m "Устаревший перевод."
`
	a.upload(a.client, "/SharedProject/import", map[string]string{"script.rpy": sharedTL})
	if oldRow, err := a.db.StringByNum(shared.ID, 4); err == nil {
		a.db.SetObsolete(oldRow.ID, true)
	}

	// bob sees SharedProject's live translation, never SecretProject or obsolete
	_, _, bobPage := a.fetch(bob, "GET", "/Game/russian/2", nil)
	if strings.Contains(bobPage, "SecretProject") || strings.Contains(bobPage, "Секретный перевод.") {
		t.Errorf("private project leaked into bob's suggestions")
	}
	if strings.Contains(bobPage, "Устаревший перевод.") {
		t.Errorf("obsolete string appeared in bob's suggestions")
	}
	if !strings.Contains(bobPage, "SharedProject") || !strings.Contains(bobPage, "Общий перевод.") {
		t.Errorf("bob did not see suggestions from a project he is a member of")
	}

	// admin sees both live projects, never the obsolete string
	adminPage := a.get("/Game/russian/2")
	if !strings.Contains(adminPage, "SecretProject") || !strings.Contains(adminPage, "Секретный перевод.") ||
		!strings.Contains(adminPage, "SharedProject") || !strings.Contains(adminPage, "Общий перевод.") {
		t.Errorf("admin did not see suggestions from all live projects")
	}
	if strings.Contains(adminPage, "Устаревший перевод.") {
		t.Errorf("obsolete string appeared in admin's suggestions")
	}
}

func TestLanguageCannotTakeAPagesName(t *testing.T) {
	a := newApp(t, nil)

	page := a.post("/Game/languages", url.Values{"code": {"context"}})
	if !strings.Contains(flashOf(page), "не может называться «context»") {
		t.Errorf("flash: %q", flashOf(page))
	}
	_, page = a.upload(a.client, "/Game/import", map[string]string{"x.rpy": strings.ReplaceAll(sampleTL, "translate russian", "translate Import")})
	if !strings.Contains(flashOf(page), "язык «Import» назвать так нельзя") {
		t.Errorf("flash: %q", flashOf(page))
	}
	if langs, _ := a.db.ListLanguages(1); strings.Join(langs, ",") != "russian" {
		t.Errorf("languages: %v", langs)
	}
	// /Game/context is still the context page
	if page := a.get("/Game/context"); !strings.Contains(page, "Глоссарий") {
		t.Errorf("/Game/context is not the context page")
	}

	// an ordinary language is added and opened at its address
	if code, to, _ := a.fetch(a.client, "POST", "/Game/languages", url.Values{"code": {"german"}}); code != http.StatusSeeOther || to != "/Game/german" {
		t.Errorf("new language: HTTP %d to %q", code, to)
	}
	if page := a.get("/Game/german/1"); !strings.Contains(page, "Hi there!") {
		t.Errorf("the editor does not open in the new language")
	}
}

// Live search with HX-Target: list returns only the #list fragment without
// rendering the full page shell or sidebar, and streaming exports (.rpy and
// .zip) return valid Ren'Py content.
func TestProjectPageHTMXListPartialAndStreamingExport(t *testing.T) {
	a := newApp(t, nil)
	bob := a.translator()
	bobUser, _ := a.db.UserByName("bob")
	a.post("/new", url.Values{"name": {"Second"}})
	second, _ := a.db.ProjectBySlug("Second")
	a.db.AddMember(second.ID, bobUser.ID)
	a.upload(a.client, "/Second/import", map[string]string{"script.rpy": sampleTL})

	// live search returns only #list
	req, _ := http.NewRequest("GET", a.url+"/Game/russian?q=Silence", nil)
	req.Header.Set("HX-Request", "true")
	req.Header.Set("HX-Target", "list")
	resp, err := a.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	body := string(raw)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HX-Target list: HTTP %d", resp.StatusCode)
	}
	if !strings.HasPrefix(strings.TrimSpace(body), `<div id="list">`) || strings.Contains(body, "<html") || strings.Contains(body, `<aside class="side">`) {
		t.Errorf("HX-Target list returned full page instead of #list fragment:\n%.300s", body)
	}
	if !strings.Contains(body, "Silence.") || strings.Contains(body, "Hi there!") {
		t.Errorf("HX-Target list did not filter rows:\n%s", body)
	}
	if !strings.Contains(body, "найти и заменить") {
		t.Errorf("HX-Target list for admin lost IsAdmin flag:\n%s", body)
	}
	if resp.Header.Get("Vary") != "HX-Target" {
		t.Errorf("Vary header = %q, want HX-Target", resp.Header.Get("Vary"))
	}

	// streaming one .rpy file and .zip exports
	single := a.get("/Game/russian/export?format=rpy&tl=script.rpy")
	if !strings.Contains(single, "translate russian start_a:") || !strings.Contains(single, "Привет! Как прошли занятия?") {
		t.Errorf("single export:\n%s", single)
	}
	resp, err = a.client.Get(a.url + "/Game/russian/export?format=zip")
	if err != nil {
		t.Fatal(err)
	}
	zipBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/zip" {
		t.Fatalf("zip export: HTTP %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil || len(zr.File) == 0 {
		t.Fatalf("invalid zip archive: err=%v files=%d", err, len(zr.File))
	}
	foundScript := false
	for _, f := range zr.File {
		if f.Name == "russian/script.rpy" {
			foundScript = true
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			content, _ := io.ReadAll(rc)
			rc.Close()
			if !strings.Contains(string(content), "Привет! Как прошли занятия?") {
				t.Errorf("zip script.rpy content:\n%s", content)
			}
		}
	}
	if !foundScript {
		t.Errorf("zip archive missing russian/script.rpy")
	}

	// home and admin/users render batched data accurately
	home := a.get("/")
	if !strings.Contains(home, "Game") || !strings.Contains(home, "Second") || !strings.Contains(home, "russian") {
		t.Errorf("home page missing projects or languages")
	}
	_, _, bobHome := a.fetch(bob, "GET", "/", nil)
	if !strings.Contains(bobHome, "Game") || !strings.Contains(bobHome, "Second") {
		t.Errorf("translator home page missing member projects")
	}
	usersPage := a.get("/admin/users")
	if !strings.Contains(usersPage, "bob") || !strings.Contains(usersPage, "Game") || !strings.Contains(usersPage, "Second") {
		t.Errorf("admin users page missing user's projects")
	}
}

// Project name length is measured in Unicode characters (runes), not UTF-8
// bytes, and database errors in AddMember / RemoveMember return HTTP 500
// instead of redirecting silently.
func TestProjectNameLengthInRunesAndMemberErrorsReturn500(t *testing.T) {
	a := newApp(t, nil)
	a.translator() // creates user id 2 ("bob")

	// 60 Cyrillic letters = 120 bytes > 100, but <= 100 runes: must succeed
	okName := strings.Repeat("Я", 60)
	code, to, _ := a.fetch(a.client, "POST", "/new", url.Values{"name": {okName}})
	if code != http.StatusSeeOther || to == "/new" {
		t.Fatalf("60-rune Cyrillic project name rejected: HTTP %d to %q", code, to)
	}

	// 101 Cyrillic letters > 100 runes: must be rejected
	tooLong := strings.Repeat("Я", 101)
	page := a.post("/new", url.Values{"name": {tooLong}})
	if !strings.Contains(flashOf(page), "до 100 символов") {
		t.Errorf("101-rune project name was not rejected: %q", flashOf(page))
	}

	// DB errors during AddMember / RemoveMember must surface as HTTP 500
	if _, err := a.db.Exec(`CREATE TRIGGER fail_member_ins BEFORE INSERT ON project_members BEGIN SELECT RAISE(ABORT, 'insert boom'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`CREATE TRIGGER fail_member_del BEFORE DELETE ON project_members BEGIN SELECT RAISE(ABORT, 'delete boom'); END`); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := a.fetch(a.client, "POST", "/Game/members/remove", url.Values{"user_id": {"2"}}); code != http.StatusInternalServerError {
		t.Errorf("RemoveMember DB error returned HTTP %d, want 500", code)
	}
	if _, err := a.db.Exec(`DROP TRIGGER fail_member_del`); err != nil {
		t.Fatal(err)
	}
	a.db.RemoveMember(1, 2)
	if code, _, _ := a.fetch(a.client, "POST", "/Game/members/add", url.Values{"user_id": {"2"}}); code != http.StatusInternalServerError {
		t.Errorf("AddMember DB error returned HTTP %d, want 500", code)
	}
}
