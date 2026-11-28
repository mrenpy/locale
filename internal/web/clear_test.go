package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// The case the button is for: a word was translated wrongly all over, a
// search finds the lines, and their translations are removed in one go.
func TestRemoveTranslationsFoundBySearch(t *testing.T) {
	a := newApp(t, nil)
	a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": endingTL})
	// "занятия" is the word: in the imported greeting, and in a line typed since
	a.post("/Game/russian/2/save", url.Values{"text": {"Эй… занятия…"}, "action": {"approve"}})
	text := func(id int64) string {
		t.Helper()
		tr, err := a.db.TranslationFor(id, "russian")
		if err != nil {
			t.Fatal(err)
		}
		return tr.Text
	}

	// the plain list has no boxes; the same list being searched has one on
	// every row that has a translation, none of them ticked
	if page := a.get("/Game/russian"); strings.Contains(page, `id="bulk"`) {
		t.Errorf("the plain list offers to act on its rows")
	}
	page := a.get("/Game/russian?q=" + url.QueryEscape("занятия"))
	all, ticked := picks(page)
	if len(all) != 2 || len(ticked) != 0 {
		t.Fatalf("boxes in the search results: %v, ticked: %v", all, ticked)
	}
	for _, want := range []string{
		`formaction="/Game/russian/clear?q=`, "Удалить переводы отмеченных",
		`data-confirm="Удалить переводы отмеченных строк ({picked})?`,
		"Одобрить отмеченные", // the first of the two lines is not approved yet
		`data-pick-all>`,      // "all on the page" starts empty too
	} {
		if !strings.Contains(page, want) {
			t.Errorf("search results lack %s", want)
		}
	}
	// a search that also finds lines without a translation gives those no box
	mixed := a.get("/Game/russian?q=e")
	if all, _ := picks(mixed); len(all) != 3 || strings.Count(mixed, `<div class="pick">`) != 5 {
		t.Errorf("mixed results: %d boxes, %d rows", len(all), strings.Count(mixed, `<div class="pick">`))
	}

	// meanwhile the second line is corrected by hand
	a.post("/Game/russian/2/save", url.Values{"text": {"Эй… уроки…"}, "action": {"save"}})

	q := "?q=" + url.QueryEscape("занятия")
	code, to, _ := a.fetch(a.client, "POST", "/Game/russian/clear"+q, url.Values{"pick": all})
	if code != http.StatusSeeOther || to != "/Game/russian"+q {
		t.Fatalf("remove: HTTP %d to %q", code, to)
	}
	page = a.get(to)
	if msg := flashOf(page); !strings.Contains(msg, "Удалено: 1 перевод.") || !strings.Contains(msg, "остался в истории строки") || !strings.Contains(msg, "Не тронуто: 1") {
		t.Errorf("message: %q", msg)
	}
	if text(1) != "" || text(2) != "Эй… уроки…" {
		t.Errorf("after removing: %q, %q", text(1), text(2))
	}
	// the search no longer finds the word, and the old text can be brought back from the history
	if all, _ := picks(page); len(all) != 0 {
		t.Errorf("the search still finds translations with the word: %v", all)
	}
	if editor := a.get("/Game/russian/1"); !strings.Contains(editor, "Привет! Как прошли занятия?") || !strings.Contains(editor, "Вернуть") {
		t.Errorf("the removed text is not in the history of its string")
	}

	// on the tab of approved translations there is nothing to approve: one button, one address
	a.post("/Game/russian/2/save", url.Values{"text": {"Эй… уроки…"}, "action": {"approve"}})
	page = a.get("/Game/russian?status=approved")
	all, ticked = picks(page)
	if len(all) != 1 || len(ticked) != 0 || strings.Contains(page, "Одобрить отмеченные") ||
		!strings.Contains(page, `<form id="bulk" class="bulk" method="post" action="/Game/russian/clear?status=approved">`) {
		t.Errorf("the tab of approved translations: boxes %v", all)
	}

	// nothing ticked; only posted to
	if msg := flashOf(a.post("/Game/russian/clear", nil)); !strings.Contains(msg, "Не отмечено ни одной строки") {
		t.Errorf("nothing ticked: %q", msg)
	}
	if code, _, _ := a.fetch(a.client, "GET", "/Game/russian/clear", nil); code != http.StatusNotFound {
		t.Errorf("GET: HTTP %d", code)
	}

	// a translator may approve what a search finds, not remove it: no button,
	// no box on what is approved already, and the address refuses
	bob := a.translator()
	_, _, page = a.fetch(bob, "GET", "/Game/russian?q="+url.QueryEscape("Пока"), nil)
	tAll, _ := picks(page)
	if len(tAll) != 1 || strings.Contains(page, "Удалить переводы") || strings.Contains(page, "/clear") || !strings.Contains(page, "Одобрить отмеченные") {
		t.Errorf("a translator's search results: boxes %v", tAll)
	}
	if _, _, page := a.fetch(bob, "GET", "/Game/russian?status=approved", nil); strings.Contains(page, `id="bulk"`) {
		t.Errorf("a translator is offered to act on approved translations")
	}
	if code, _, _ := a.fetch(bob, "POST", "/Game/russian/clear", url.Values{"pick": all}); code != http.StatusForbidden || text(2) != "Эй… уроки…" {
		t.Errorf("a translator removing translations: HTTP %d", code)
	}
}
