package web

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

var rePick = regexp.MustCompile(`name="pick" value="([^"]+)" form="bulk"( checked)?`)

// picks returns the boxes of a page of the list: all of them, and the ticked ones.
func picks(page string) (all, ticked []string) {
	for _, m := range rePick.FindAllStringSubmatch(page, -1) {
		all = append(all, m[1])
		if m[2] != "" {
			ticked = append(ticked, m[1])
		}
	}
	return all, ticked
}

func TestApprovePageOfTheList(t *testing.T) {
	a := newApp(t, nil)
	a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": endingTL})
	// the reviewer's page: Sylvie's greeting from the import, two lines
	// translated by hand — one of them with a tag left open — and "Пока."
	a.post("/Game/russian/2/save", url.Values{"text": {"Эй… {i}Эмм{/i}…"}, "action": {"save"}})
	a.post("/Game/russian/3/save", url.Values{"text": {"{b}Тишина."}, "action": {"save"}})
	status := func(id int64) string {
		t.Helper()
		tr, err := a.db.TranslationFor(id, "russian")
		if err != nil {
			t.Fatal(err)
		}
		return tr.Status
	}

	// only lists of what waits for approval have the boxes
	for _, path := range []string{"/Game/russian", "/Game/russian?status=untranslated", "/Game/russian?status=approved"} {
		if page := a.get(path); strings.Contains(page, `id="bulk"`) || strings.Contains(page, `name="pick"`) {
			t.Errorf("%s offers to approve its rows", path)
		}
	}
	page := a.get("/Game/russian?status=translated&file=script.rpy")
	if !strings.Contains(page, `<form id="bulk" class="bulk" method="post" action="/Game/russian/approve?file=script.rpy&amp;status=translated">`) {
		t.Fatalf("the list of translated strings has no form to approve them")
	}
	all, ticked := picks(page)
	// every row has a box; the one the game could not show is not ticked
	if len(all) != 3 || len(ticked) != 2 || !strings.HasPrefix(all[2], "3.") || strings.HasPrefix(ticked[1], "3.") {
		t.Fatalf("boxes: %v, ticked: %v", all, ticked)
	}

	// meanwhile someone changes the second line
	a.post("/Game/russian/2/save", url.Values{"text": {"Эй… {i}Ну{/i}…"}, "action": {"save"}})

	code, to, _ := a.fetch(a.client, "POST", "/Game/russian/approve?file=script.rpy&status=translated", url.Values{"pick": ticked})
	if code != http.StatusSeeOther || to != "/Game/russian?file=script.rpy&status=translated" {
		t.Fatalf("approve: HTTP %d to %q", code, to)
	}
	page = a.get(to)
	if msg := flashOf(page); !strings.Contains(msg, "Одобрено: 1 перевод.") || !strings.Contains(msg, "Не одобрено: 1 — перевод изменился") {
		t.Errorf("message: %q", msg)
	}
	if status(1) != "approved" || status(2) != "translated" || status(3) != "translated" {
		t.Errorf("statuses: %s %s %s", status(1), status(2), status(3))
	}
	// what is approved has left the list; the changed line is there with its new text, to be read again
	if all, _ := picks(page); len(all) != 2 || strings.Contains(page, "Как прошли занятия") || !strings.Contains(page, "Ну") {
		t.Errorf("the list after the approval: %v", all)
	}

	// an approval is a version in the history, signed by who clicked
	if vs, _ := a.db.History(1, "russian", 5); len(vs) < 2 || vs[0].Status != "approved" || vs[0].User != "ann" {
		t.Errorf("history: %+v", vs)
	}

	// nothing ticked; a form that was tampered with; a link instead of the form
	if msg := flashOf(a.post("/Game/russian/approve?status=translated", nil)); !strings.Contains(msg, "Не отмечено ни одной строки") {
		t.Errorf("nothing ticked: %q", msg)
	}
	for _, bad := range []string{"2", "x.abc", "0.abc", "2."} {
		if code, _, _ := a.fetch(a.client, "POST", "/Game/russian/approve", url.Values{"pick": {bad}}); code != http.StatusBadRequest {
			t.Errorf("pick %q: HTTP %d", bad, code)
		}
	}
	if code, _, _ := a.fetch(a.client, "GET", "/Game/russian/approve", nil); code != http.StatusNotFound {
		t.Errorf("GET: HTTP %d", code)
	}

	// a translator of the project may approve a page too; someone outside it sees no project
	bob := a.translator()
	all, _ = picks(a.get("/Game/russian?status=translated&file=ending.rpy"))
	if len(all) != 1 {
		t.Fatalf("boxes in ending.rpy: %v", all)
	}
	if code, _, _ := a.fetch(bob, "POST", "/Game/russian/approve?status=translated", url.Values{"pick": all}); code != http.StatusSeeOther || status(4) != "approved" {
		t.Errorf("a translator's approval: HTTP %d, status %s", code, status(4))
	}
	a.post("/new", url.Values{"name": {"Secret"}})
	if code, _, _ := a.fetch(bob, "POST", "/Secret/russian/approve", url.Values{"pick": all}); code != http.StatusNotFound {
		t.Errorf("someone outside the project: HTTP %d", code)
	}
}

// A model's drafts are approved from their own tab the same way.
func TestApproveDraftsOfTheModel(t *testing.T) {
	model := newModelAPI(t)
	a := newApp(t, model.client())
	a.quick(5)
	a.translateFile("script.rpy")

	page := a.get("/Game/russian?status=machine")
	all, ticked := picks(page)
	if len(all) != 2 || len(ticked) != 2 || !strings.Contains(page, `action="/Game/russian/approve?status=machine"`) {
		t.Fatalf("boxes on the model's tab: %v", all)
	}
	page = a.post("/Game/russian/approve?status=machine", url.Values{"pick": ticked})
	if msg := flashOf(page); !strings.Contains(msg, "Одобрено: 2 перевода.") {
		t.Errorf("message: %q", msg)
	}
	if n, _ := a.db.MachineCount(1, "russian", ""); n != 0 {
		t.Errorf("drafts left after the approval: %d", n)
	}
	if tr, _ := a.db.TranslationFor(2, "russian"); tr.Status != "approved" || tr.Machine {
		t.Errorf("an approved draft: %+v", tr)
	}
}

// An approved translation shows no remarks: what differs from the original
// there was seen and meant. What the game cannot show is still said.
func TestApprovedRowsShowNoRemarks(t *testing.T) {
	a := newApp(t, nil)
	const spaced, open = "Эй… {i}Эмм{/i}…  ", "{b}Тишина."
	a.post("/Game/russian/2/save", url.Values{"text": {spaced}, "action": {"save"}})
	a.post("/Game/russian/3/save", url.Values{"text": {open}, "action": {"save"}})

	page := a.get("/Game/russian")
	if !strings.Contains(page, "Замечания") || !strings.Contains(page, "Пробелы в начале или в конце") || !strings.Contains(page, "Тег открыт, но не закрыт") {
		t.Fatalf("before approval the list lacks the remark or the error")
	}
	if editor := a.get("/Game/russian/2"); strings.Contains(editor, "data-approved") {
		t.Errorf("the editor of a translation that is not approved is told it is")
	}

	a.post("/Game/russian/2/save", url.Values{"text": {spaced}, "action": {"approve"}})
	a.post("/Game/russian/3/save", url.Values{"text": {open}, "action": {"approve"}})
	page = a.get("/Game/russian")
	if strings.Contains(page, "Пробелы в начале или в конце") || strings.Contains(page, "status=warnings") {
		t.Errorf("an approved translation still shows its remark, or has a tab for it")
	}
	if !strings.Contains(page, "Тег открыт, но не закрыт") || !strings.Contains(page, "status=errors") {
		t.Errorf("an approved translation with an error no longer shows it")
	}
	if list := a.get("/Game/russian?status=warnings"); strings.Contains(list, "Эмм") {
		t.Errorf("the approved translation is still listed among the remarks")
	}
	// the editor is told not to repeat the remark while the text is as approved
	if editor := a.get("/Game/russian/2"); !strings.Contains(editor, `id="editor" data-source=`) || !strings.Contains(editor, " data-approved>") {
		t.Errorf("the editor of an approved translation is not told so")
	}
	// the export still stops for the error
	if _, to, _ := a.fetch(a.client, "GET", "/Game/russian/export", nil); !strings.Contains(to, "status=errors") {
		t.Errorf("export with an approved error went through: %q", to)
	}
}
