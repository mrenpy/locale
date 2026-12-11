package web

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// uploadWith posts files and form fields to a form of the project page and
// returns the status and the message the page then shows.
func (a *app) uploadWith(c *http.Client, path string, fields map[string]string, files map[string]string) (int, string) {
	a.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for name, value := range fields {
		mw.WriteField(name, value)
	}
	for name, content := range files {
		part, _ := mw.CreateFormFile("files", name)
		io.WriteString(part, content)
	}
	mw.Close()
	resp, err := c.Post(a.url+path, mw.FormDataContentType(), &body)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, flashOf(string(page))
}

// What an earlier game left on the server: translations of two strings every
// Ren'Py game has.
const knownTL = `translate russian strings:

    # renpy/common/00action_file.rpy:26
    old "Quick save complete."
    new "Быстрое сохранение завершено."

    # game/screens.rpy:10
    old "Back"
    new "Назад"
`

// A new game as its template comes from Ren'Py, nothing translated.
const newGameTL = `# game/script.rpy:1
translate russian start_1:

    # e "Hello."
    e ""

# game/script.rpy:2
translate russian start_2:

    # e "..."
    e ""

# game/script.rpy:3
translate russian start_3:

    # "[vn]"
    ""

translate russian strings:

    # renpy/common/00action_file.rpy:26
    old "Quick save complete."
    new ""

    # game/screens.rpy:10
    old "Back"
    new ""

    # game/screens.rpy:11
    old "Gallery"
    new ""
`

func TestAutoFillOnImport(t *testing.T) {
	a := newApp(t, nil)
	a.upload(a.client, "/Game/import", map[string]string{"common.rpy": knownTL})
	a.post("/new", url.Values{"name": {"Second"}})
	text := func(source string) string {
		t.Helper()
		var tr string
		err := a.db.QueryRow(`SELECT COALESCE(t.text, '') FROM strings s
			LEFT JOIN translations t ON t.string_id = s.id AND t.language = 'russian'
			WHERE s.project_id = 2 AND s.source_text = ?`, source).Scan(&tr)
		if err != nil {
			t.Fatalf("%q: %v", source, err)
		}
		return tr
	}

	// the form offers it, ticked
	if page := a.get("/Second/settings"); !strings.Contains(page, `name="autofill" value="1" checked`) {
		t.Errorf("the import form has no box for filling in what is known")
	}

	// without the box an import is what it was: a template stays empty
	_, msg := a.uploadWith(a.client, "/Second/import", nil, map[string]string{"script.rpy": newGameTL})
	if strings.Contains(msg, "Подставлено") || text("Back") != "" || text("...") != "" {
		t.Errorf("an import without the box filled something in: %q", msg)
	}
	// with it — as the form sends it — the new game starts with what is known:
	// the engine's strings from the earlier game, and the lines without words
	_, msg = a.uploadWith(a.client, "/Second/import", map[string]string{"autofill": "1"}, map[string]string{"script.rpy": newGameTL})
	if !strings.Contains(msg, "Подставлено без переводчика: 4 (из готовых переводов: 2, строк без слов: 2).") {
		t.Errorf("message: %q", msg)
	}
	for source, want := range map[string]string{
		"Quick save complete.": "Быстрое сохранение завершено.", "Back": "Назад",
		"...": "...", "[vn]": "[vn]",
		"Hello.": "", "Gallery": "",
	} {
		if got := text(source); got != want {
			t.Errorf("%q: %q, want %q", source, got, want)
		}
	}
	if _, stats, _ := a.db.FileStats(2, "russian"); stats.Total != 6 || stats.Translated != 4 {
		t.Errorf("progress: %+v", stats)
	}

	// later the word is translated in the first game; the button brings it over
	page := a.get("/Second/settings?lang=russian")
	if !strings.Contains(page, `action="/Second/russian/autofill"`) {
		t.Fatalf("no button to fill in what is known")
	}
	a.upload(a.client, "/Game/import", map[string]string{"screens.rpy": "translate russian strings:\n\n    old \"Gallery\"\n    new \"Галерея\"\n"})
	if msg := flashOf(a.post("/Second/russian/autofill", nil)); !strings.Contains(msg, "Подставлено без переводчика: 1 (из готовых переводов: 1).") || text("Gallery") != "Галерея" {
		t.Errorf("the button: %q, Gallery=%q", msg, text("Gallery"))
	}
	if msg := flashOf(a.post("/Second/russian/autofill", nil)); !strings.Contains(msg, "Подставлять нечего") {
		t.Errorf("the button, with nothing left to fill: %q", msg)
	}
	// only posted to, in a language the project has
	if code, _, _ := a.fetch(a.client, "GET", "/Second/russian/autofill", nil); code != http.StatusNotFound {
		t.Errorf("GET: HTTP %d", code)
	}
	if code, _, _ := a.fetch(a.client, "POST", "/Second/german/autofill", nil); code != http.StatusNotFound {
		t.Errorf("a language the project lacks: HTTP %d", code)
	}

	// the history of a filled string says where its first version came from
	var num int
	a.db.QueryRow(`SELECT num FROM strings WHERE project_id = 2 AND source_text = 'Back'`).Scan(&num)
	path := "/Second/russian/" + strconv.Itoa(num)
	a.post(path+"/save", url.Values{"text": {"Вернуться"}, "action": {"save"}})
	if editor := a.get(path); !strings.Contains(editor, "автоподстановка · ann") {
		t.Errorf("the history does not name the automatic version")
	}

	// a translator of the project may use the button; someone outside it sees no project
	bob := a.translator() // a member of the first project only
	if code, _, _ := a.fetch(bob, "POST", "/Second/russian/autofill", nil); code != http.StatusNotFound {
		t.Errorf("someone outside the project: HTTP %d", code)
	}
	if code, to, _ := a.fetch(bob, "POST", "/Game/russian/autofill", nil); code != http.StatusSeeOther || to != "/Game/russian" {
		t.Errorf("a translator of the project: HTTP %d to %q", code, to)
	}
}

// A sync that brings new strings fills in the ones that are known.
func TestAutoFillOnSync(t *testing.T) {
	a := newApp(t, nil)
	fresh := freshSet + `
# game/script.rpy:20
translate fresh start_d:

    # s "?!"
    s "?!"
`
	_, msg := a.uploadWith(a.client, "/Game/sync", nil, map[string]string{"script.rpy": fresh})
	if !strings.Contains(msg, "Новых: 2") || !strings.Contains(msg, "Подставлено без переводчика: 1 (строк без слов: 1).") {
		t.Errorf("message: %q", msg)
	}
	var tr string
	a.db.QueryRow(`SELECT t.text FROM strings s JOIN translations t ON t.string_id = s.id WHERE s.renpy_id = 'start_d'`).Scan(&tr)
	if tr != "?!" {
		t.Errorf("the new line without words: %q", tr)
	}
}
