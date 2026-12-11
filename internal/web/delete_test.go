package web

import (
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"locale/internal/db"
)

// A second file of the game, next to sampleTL's script.rpy.
const endingTL = `# game/ending.rpy:3
translate russian end_a:

    # s "Goodbye."
    s "Пока."

# game/ending.rpy:5
translate russian end_b:

    # "The end."
    ""
`

// translator registers bob, makes him a translator and a member of project 1.
func (a *app) translator() *http.Client {
	a.t.Helper()
	jar, _ := cookiejar.New(nil)
	bob := &http.Client{Jar: jar}
	resp, err := bob.PostForm(a.url+"/register", url.Values{"username": {"bob"}, "password": {"test-pass"}})
	if err != nil {
		a.t.Fatal(err)
	}
	resp.Body.Close()
	a.db.SetUserRole(2, "translator")
	a.db.AddMember(1, 2)
	return bob
}

func TestDeleteFile(t *testing.T) {
	a := newApp(t, nil)
	a.srv.backupKeep = 5 // as StartBackups would set, without its background loop
	backups := filepath.Join(a.dataDir, "backups")
	a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": endingTL})

	// each file of the list has its own form under "⋯", with the warning of
	// the copy made first; the settings page lists every file with its size
	page := a.get("/Game/russian?file=ending.rpy")
	for _, want := range []string{
		`action="/Game/files/delete"`,
		`<input type="hidden" name="file" value="ending.rpy">`,
		`<input type="hidden" name="file" value="script.rpy">`,
		"Перед удалением делается копия базы",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("project page lacks %s", want)
		}
	}
	page = a.get("/Game/settings")
	for _, want := range []string{
		`action="/Game/files/delete"`,
		`<option value="script.rpy">script.rpy — 3 строки</option>`,
		`<option value="ending.rpy">ending.rpy — 2 строки</option>`,
		"Перед удалением делается копия базы",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("settings page lacks %s", want)
		}
	}

	// translators neither see the forms nor can post them
	bob := a.translator()
	for _, path := range []string{"/Game/russian", "/Game/settings"} {
		if _, _, page := a.fetch(bob, "GET", path, nil); strings.Contains(page, "files/delete") || strings.Contains(page, `action="/Game/delete"`) {
			t.Errorf("a translator is shown the delete forms on %s", path)
		}
	}
	if code, _, _ := a.fetch(bob, "POST", "/Game/files/delete", url.Values{"file": {"ending.rpy"}}); code != http.StatusForbidden {
		t.Errorf("a translator deleting a file: HTTP %d", code)
	}
	// it is only posted to, and a file has to be named — one the project has
	if code, _, _ := a.fetch(a.client, "GET", "/Game/files/delete?file=ending.rpy", nil); code != http.StatusNotFound {
		t.Errorf("GET of the delete address: HTTP %d", code)
	}
	for file, want := range map[string]string{"": "Сначала выберите файл", "nope.rpy": "В проекте нет файла nope.rpy"} {
		if msg := flashOf(a.post("/Game/files/delete", url.Values{"file": {file}})); !strings.Contains(msg, want) {
			t.Errorf("deleting %q: %q", file, msg)
		}
	}
	if files, _ := a.db.SourceFiles(1); len(files) != 2 {
		t.Fatalf("files after the attempts: %+v", files)
	}
	if list, _ := db.ListBackups(backups); len(list) != 0 {
		t.Errorf("copies made for deletions that did not happen: %d", len(list))
	}

	// the real thing: a copy first, then the file's strings with their translations
	code, to, _ := a.fetch(a.client, "POST", "/Game/files/delete", url.Values{"file": {"ending.rpy"}})
	if code != http.StatusSeeOther || to != "/Game" {
		t.Fatalf("delete: HTTP %d to %q", code, to)
	}
	page = a.get("/Game")
	if msg := flashOf(page); !strings.Contains(msg, "Файл ending.rpy удалён из проекта: 2 строки") || !strings.Contains(msg, "копия базы") {
		t.Errorf("flash: %q", msg)
	}
	if strings.Contains(page, "Goodbye") || strings.Contains(page, `value="ending.rpy"`) || !strings.Contains(page, "Hi there!") {
		t.Errorf("the list still has the file, or lost the other one")
	}
	if files, _ := a.db.SourceFiles(1); len(files) != 1 || files[0].File != "script.rpy" || files[0].Strings != 3 {
		t.Errorf("files left: %+v", files)
	}
	list, _ := db.ListBackups(backups)
	if len(list) != 1 {
		t.Fatalf("copies before the deletion: %d", len(list))
	}
	// the copy has what was deleted
	old, err := db.Open(filepath.Join(backups, list[0].Name))
	if err != nil {
		t.Fatal(err)
	}
	if files, _ := old.SourceFiles(1); len(files) != 2 {
		t.Errorf("files in the copy: %+v", files)
	}
	old.Close()

	// the editor of a deleted string, and the export, know nothing of it
	if code, _, page := a.fetch(a.client, "GET", "/Game/russian/4", nil); code != http.StatusNotFound || !strings.Contains(page, "нет строки № 4") {
		t.Errorf("editor of a deleted string: HTTP %d", code)
	}
	if export := a.exported("/Game/russian/export"); strings.Contains(export, "end_a") || !strings.Contains(export, "start_a") {
		t.Errorf("export after the deletion:\n%s", export)
	}
	// imported again, the file is new strings with numbers of their own
	a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": endingTL})
	if page := a.get("/Game/russian/6"); !strings.Contains(page, "Goodbye.") || !strings.Contains(page, "Пока.") {
		t.Errorf("the file imported again does not start at number 6")
	}
}

// Without a copy of the database nothing is deleted.
func TestDeleteNeedsACopy(t *testing.T) {
	a := newApp(t, nil)
	a.srv.backupKeep = 5
	// a file where the folder of copies should be: no copy can be made
	if err := os.WriteFile(filepath.Join(a.dataDir, "backups"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if msg := flashOf(a.post("/Game/files/delete", url.Values{"file": {"script.rpy"}})); !strings.Contains(msg, "Ничего не удалено") {
		t.Errorf("file: %q", msg)
	}
	if msg := flashOf(a.post("/Game/delete", url.Values{"name": {"Game"}})); !strings.Contains(msg, "Ничего не удалено") {
		t.Errorf("project: %q", msg)
	}
	if files, err := a.db.SourceFiles(1); err != nil || len(files) != 1 || files[0].Strings != 3 {
		t.Errorf("something was deleted without a copy: %+v err=%v", files, err)
	}

	// with copies switched off the forms say there is no way back, and delete
	a.srv.backupKeep = 0
	if page := a.get("/Game"); !strings.Contains(page, "вернуть удалённое будет нельзя") {
		t.Errorf("the file menus do not warn that copies are off")
	}
	if page := a.get("/Game/settings"); !strings.Contains(page, "вернуть удалённое будет нельзя") || !strings.Contains(page, "вернуть проект будет нельзя") {
		t.Errorf("the forms do not warn that copies are off")
	}
	msg := flashOf(a.post("/Game/files/delete", url.Values{"file": {"script.rpy"}}))
	if !strings.Contains(msg, "Файл script.rpy удалён") || strings.Contains(msg, "копия") {
		t.Errorf("file, copies off: %q", msg)
	}
}

func TestDeleteProject(t *testing.T) {
	a := newApp(t, nil)
	a.srv.backupKeep = 5
	backups := filepath.Join(a.dataDir, "backups")
	a.post("/new", url.Values{"name": {"Other Game"}})
	a.upload(a.client, "/Other_Game/import", map[string]string{"script.rpy": sampleTL})

	if page := a.get("/Game/settings"); !strings.Contains(page, `action="/Game/delete"`) || !strings.Contains(page, `placeholder="Game"`) {
		t.Errorf("settings page lacks the delete form")
	}

	// a translator cannot, whatever he types
	bob := a.translator()
	if code, _, _ := a.fetch(bob, "POST", "/Game/delete", url.Values{"name": {"Game"}}); code != http.StatusForbidden {
		t.Errorf("a translator deleting the project: HTTP %d", code)
	}
	// nor can anyone with a link, or without the project's name
	if code, _, _ := a.fetch(a.client, "GET", "/Game/delete?name=Game", nil); code != http.StatusNotFound {
		t.Errorf("GET of the delete address: HTTP %d", code)
	}
	for _, typed := range []string{"", "Gam", "Other Game", "Game!"} {
		code, to, _ := a.fetch(a.client, "POST", "/Game/delete", url.Values{"name": {typed}})
		if code != http.StatusSeeOther || to != "/Game/settings" {
			t.Errorf("typed %q: HTTP %d to %q", typed, code, to)
		}
		if msg := flashOf(a.get("/Game/settings")); !strings.Contains(msg, "Проект не удалён") || !strings.Contains(msg, "Game") {
			t.Errorf("typed %q: %q", typed, msg)
		}
	}
	if _, err := a.db.ProjectBySlug("Game"); err != nil {
		t.Fatalf("the project is gone after the attempts: %v", err)
	}
	if list, _ := db.ListBackups(backups); len(list) != 0 {
		t.Errorf("copies made for deletions that did not happen: %d", len(list))
	}

	// with its name — spaces and case aside — it goes, after a copy is made
	code, to, _ := a.fetch(a.client, "POST", "/Game/delete", url.Values{"name": {" game "}})
	if code != http.StatusSeeOther || to != "/" {
		t.Fatalf("delete: HTTP %d to %q", code, to)
	}
	home := a.get("/")
	if msg := flashOf(home); !strings.Contains(msg, "Проект «Game» удалён") || !strings.Contains(msg, "копия базы") {
		t.Errorf("flash: %q", msg)
	}
	if strings.Contains(home, `href="/Game"`) || !strings.Contains(home, `href="/Other_Game"`) {
		t.Errorf("the list of projects after the deletion")
	}
	for _, path := range []string{"/Game", "/Game/russian", "/Game/russian/1", "/Game/context", "/projects/1"} {
		if code, _, _ := a.fetch(a.client, "GET", path, nil); code != http.StatusNotFound {
			t.Errorf("%s after the deletion: HTTP %d", path, code)
		}
	}
	if list, _ := db.ListBackups(backups); len(list) != 1 {
		t.Errorf("copies before the deletion: %d", len(list))
	}

	// the other project is whole, and so is the account that was a member
	if page := a.get("/Other_Game/russian/1"); !strings.Contains(page, "Hi there!") || !strings.Contains(page, "Привет! Как прошли занятия?") {
		t.Errorf("the other project lost its strings")
	}
	if code, _, _ := a.fetch(bob, "GET", "/", nil); code != http.StatusOK {
		t.Errorf("the member of the deleted project cannot open the site: HTTP %d", code)
	}

	// the name is free again
	if _, to, _ := a.fetch(a.client, "POST", "/new", url.Values{"name": {"Game"}}); to != "/Game" {
		t.Errorf("a new project of the same name: %q", to)
	}
}

func TestDeleteWordsAreNotLanguages(t *testing.T) {
	a := newApp(t, nil)
	for _, word := range []string{"delete", "files"} {
		if msg := flashOf(a.post("/Game/languages", url.Values{"code": {word}})); !strings.Contains(msg, "не может называться «"+word+"»") {
			t.Errorf("language %q: %q", word, msg)
		}
	}
}
