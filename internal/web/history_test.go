package web

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"locale/internal/db"
)

func TestHistoryAndRestore(t *testing.T) {
	a := newApp(t, nil)
	const editor = "/projects/1/strings/2?lang=russian"
	save := func(text string) {
		a.post("/projects/1/strings/2/save?lang=russian", url.Values{"text": {text}, "action": {"save"}})
	}

	// a string nobody has translated has no history to show
	if page := a.get(editor); strings.Contains(page, "История правок") {
		t.Errorf("history shown for an untranslated string")
	}
	// neither has one with a single version: there is nothing to go back to
	save("Первый вариант")
	if page := a.get(editor); strings.Contains(page, "История правок") {
		t.Errorf("history shown while the only version is the current one")
	}

	save("Второй вариант")
	page := a.get(editor)
	for _, want := range []string{"История правок", "Первый вариант", "Второй вариант", "Вернуть", "сейчас"} {
		if !strings.Contains(page, want) {
			t.Errorf("editor lacks %q", want)
		}
	}

	versions, _ := a.db.History(2, "russian", 10)
	if len(versions) != 2 || versions[1].Text != "Первый вариант" {
		t.Fatalf("history: %+v", versions)
	}
	first := strconv.FormatInt(versions[1].ID, 10)

	// bring the first one back: it becomes current, the second stays in the history
	a.post("/projects/1/strings/2/restore?lang=russian", url.Values{"version": {first}})
	if tr, _ := a.db.TranslationFor(2, "russian"); tr.Text != "Первый вариант" || tr.Status != "translated" {
		t.Errorf("after restore: %+v", tr)
	}
	versions, _ = a.db.History(2, "russian", 10)
	if len(versions) != 3 || versions[0].Source != db.SourceRestore || versions[1].Text != "Второй вариант" {
		t.Errorf("history after restore: %+v", versions)
	}
	if page := a.get(editor); !strings.Contains(page, "возврат версии") {
		t.Errorf("the restore is not marked in the history")
	}

	// a version of another string cannot be applied to this one
	a.post("/projects/1/strings/1/save?lang=russian", url.Values{"text": {"Чужая строка"}, "action": {"save"}})
	other, _ := a.db.History(1, "russian", 10)
	resp, err := a.client.PostForm(a.url+"/projects/1/strings/2/restore?lang=russian",
		url.Values{"version": {strconv.FormatInt(other[0].ID, 10)}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("restoring a foreign version: HTTP %d", resp.StatusCode)
	}
	if tr, _ := a.db.TranslationFor(2, "russian"); tr.Text != "Первый вариант" {
		t.Errorf("a foreign version was applied: %q", tr.Text)
	}
}

func TestBackupsPage(t *testing.T) {
	a := newApp(t, nil)
	dir := filepath.Join(a.dataDir, "backups")

	page := a.get("/admin/server")
	if !strings.Contains(page, "Копий пока нет") || !strings.Contains(page, "выключены") {
		t.Errorf("empty server page:\n%s", page)
	}

	a.post("/admin/backups", nil)
	list, _ := db.ListBackups(dir)
	if len(list) != 1 {
		t.Fatalf("copies after the button: %+v", list)
	}
	if page := a.get("/admin/server"); !strings.Contains(page, list[0].Name) {
		t.Errorf("the copy is not listed")
	}

	// the copy downloads as a SQLite file; nothing else in the data directory does
	status := func(c *http.Client, path string) (int, string) {
		resp, err := c.Get(a.url + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		head := make([]byte, 15)
		io.ReadFull(resp.Body, head)
		return resp.StatusCode, string(head)
	}
	if code, head := status(a.client, "/admin/backups/"+list[0].Name); code != 200 || head != "SQLite format 3" {
		t.Errorf("download: HTTP %d, starts with %q", code, head)
	}
	for _, name := range []string{"test.db", "..%2Ftest.db", "locale-2026-01-01-000000.db"} {
		if code, _ := status(a.client, "/admin/backups/"+name); code != http.StatusNotFound {
			t.Errorf("download of %q: HTTP %d", name, code)
		}
	}

	// translators can neither see the page nor take a copy
	jar, _ := cookiejar.New(nil)
	bob := &http.Client{Jar: jar}
	resp, _ := bob.PostForm(a.url+"/register", url.Values{"username": {"bob"}, "password": {"test-pass"}})
	resp.Body.Close()
	a.db.SetUserRole(2, "translator")
	for _, path := range []string{"/admin/server", "/admin/backups/" + list[0].Name} {
		if code, _ := status(bob, path); code != http.StatusForbidden {
			t.Errorf("translator GET %s: HTTP %d", path, code)
		}
	}
	resp, _ = bob.PostForm(a.url+"/admin/backups", nil)
	resp.Body.Close()
	if after, _ := db.ListBackups(dir); resp.StatusCode != http.StatusForbidden || len(after) != 1 {
		t.Errorf("translator made a copy: HTTP %d, %d copies", resp.StatusCode, len(after))
	}
}

// An import that replaces translations first takes a copy of the database.
func TestBackupBeforeOverwritingImport(t *testing.T) {
	a := newApp(t, nil)
	srv, err := New(a.db, a.dataDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.backupKeep = 5 // as StartBackups would set, without its background loop
	dir := filepath.Join(a.dataDir, "backups")

	srv.backupIfOlder(backupBeforeBulk)
	srv.backupIfOlder(backupBeforeBulk) // a fresh copy exists: no second one
	if list, _ := db.ListBackups(dir); len(list) != 1 {
		t.Errorf("copies: %+v", list)
	}
}
