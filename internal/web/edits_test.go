package web

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"locale/internal/db"
)

// An admin sees what a person changed and undoes it since a day: the
// translations go back to what they were, the history says who undid them,
// and a copy of the database comes first — without one nothing changes.
// Only an admin does either.
func TestAnAdminUndoesAPersonsEditsSinceADay(t *testing.T) {
	a := newApp(t, nil)
	a.srv.backupKeep = 5
	bob := a.translator()
	a.fetch(bob, "POST", "/Game/russian/1/save", url.Values{"text": {"Порча"}, "action": {"save"}})
	a.fetch(bob, "POST", "/Game/russian/2/save", url.Values{"text": {"Эй… {i}Порча{/i}…"}, "action": {"save"}})
	today := time.Now().UTC().Format(time.DateOnly)

	page := a.get("/admin/users")
	if !strings.Contains(page, `href="/admin/users/2/edits"`) {
		t.Errorf("the users page has no link to bob's edits")
	}
	page = a.get("/admin/users/2/edits")
	if !strings.Contains(page, "Порча") || !strings.Contains(page, `href="/Game/russian/1"`) || strings.Contains(page, "/revert") {
		t.Errorf("bob's edits of all time:\n%s", page)
	}
	if page := a.get("/admin/users/2/edits?since=" + today); !strings.Contains(page, `action="/admin/users/2/revert"`) || !strings.Contains(page, "2 версии перевода") {
		t.Errorf("bob's edits since today:\n%s", page)
	}
	if page := a.get("/admin/users/2/edits?since=yesterday"); strings.Contains(page, "/revert") {
		t.Errorf("a day that is not a day offers to undo")
	}
	if code, _, _ := a.fetch(bob, "GET", "/admin/users/2/edits", nil); code != http.StatusForbidden {
		t.Errorf("a translator saw the edits: HTTP %d", code)
	}
	if code, _, _ := a.fetch(bob, "POST", "/admin/users/2/revert", url.Values{"since": {today}}); code != http.StatusForbidden {
		t.Errorf("a translator undid edits: HTTP %d", code)
	}
	if msg := flashOf(a.post("/admin/users/2/revert", url.Values{})); !strings.Contains(msg, "Выберите день") {
		t.Errorf("no day: %q", msg)
	}

	// no copy, no undoing
	backups := filepath.Join(a.dataDir, "backups")
	if err := os.WriteFile(backups, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if msg := flashOf(a.post("/admin/users/2/revert", url.Values{"since": {today}})); !strings.Contains(msg, "ничего не изменено") {
		t.Errorf("without a copy: %q", msg)
	}
	if tr, _ := a.db.TranslationFor(1, "russian"); tr.Text != "Порча" {
		t.Errorf("undone without a copy: %q", tr.Text)
	}
	os.Remove(backups)

	if msg := flashOf(a.post("/admin/users/2/revert", url.Values{"since": {today}})); !strings.Contains(msg, "откачены: 2 перевода") {
		t.Errorf("undoing: %q", msg)
	}
	if list, _ := db.ListBackups(backups); len(list) != 1 {
		t.Errorf("copies before undoing: %+v", list)
	}
	if tr, _ := a.db.TranslationFor(1, "russian"); tr.Text != "Привет! Как прошли занятия?" {
		t.Errorf("string 1 after undoing: %q", tr.Text)
	}
	if tr, _ := a.db.TranslationFor(2, "russian"); tr.Text != "" || tr.Status != "untranslated" {
		t.Errorf("string 2 after undoing: %+v", tr)
	}
	if page := a.get("/Game/russian/1"); !strings.Contains(page, "ann · откат правок") {
		t.Errorf("the history does not say who undid it")
	}
	if msg := flashOf(a.post("/admin/users/2/revert", url.Values{"since": {today}})); !strings.Contains(msg, "Откатывать нечего") || !strings.Contains(msg, "Не тронуто: 2 перевода — их потом меняли другие или их уже откатили.") {
		t.Errorf("undoing again: %q", msg)
	}
}
