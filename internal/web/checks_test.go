package web

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"locale/internal/qa"
)

func TestChecksInListAndExport(t *testing.T) {
	a := newApp(t, nil)
	save := func(text string) {
		a.post("/Game/russian/2/save", url.Values{"text": {text}, "action": {"save"}})
	}
	export := func(query string) (int, string, string) {
		resp, err := a.client.Get(a.url + "/Game/russian/export" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Content-Disposition"), unpacked(raw)
	}

	// a clean project: no check tabs, export just works
	page := a.get("/Game/russian")
	if strings.Contains(page, "status=errors") || strings.Contains(page, "status=warnings") {
		t.Errorf("check tabs shown for a clean project")
	}
	if _, disposition, body := export(""); !strings.Contains(disposition, "attachment") || !strings.Contains(body, "translate russian") {
		t.Errorf("export of a clean project: %q", disposition)
	}

	// string 2 is `m "Hey... {i}Umm{/i}..."`; leave its tag open
	save("Эй… {i}Эмм…")
	page = a.get("/Game/russian")
	if !strings.Contains(page, "status=errors") {
		t.Fatalf("no Errors tab after saving broken markup")
	}
	errors := a.get("/Game/russian?status=errors")
	for _, want := range []string{"Тег открыт, но не закрыт: {i}", "Экспортировать как есть", "Umm"} {
		if !strings.Contains(errors, want) {
			t.Errorf("errors tab lacks %q", want)
		}
	}

	// export stops and shows the lines instead of a file…
	_, disposition, body := export("")
	if disposition != "" || !strings.Contains(body, "Экспорт остановлен: 1 перевод с ошибками") || !strings.Contains(body, "Тег открыт, но не закрыт") {
		t.Errorf("export with errors was not stopped: disposition=%q", disposition)
	}
	// …unless asked to go ahead
	if _, disposition, body := export("?force=1"); !strings.Contains(disposition, "attachment") || !strings.Contains(body, "{i}Эмм") {
		t.Errorf("forced export: %q", disposition)
	}

	// a lesser slip is a remark: listed, but not in the way of the export
	save("Эй… Эмм…")
	page = a.get("/Game/russian")
	if strings.Contains(page, "status=errors") || !strings.Contains(page, "status=warnings") {
		t.Errorf("tabs after downgrading the error to a remark")
	}
	if remarks := a.get("/Game/russian?status=warnings"); !strings.Contains(remarks, "В переводе не хватает: {/i} {i}") {
		t.Errorf("remarks tab lacks the remark")
	}
	if _, disposition, _ := export(""); !strings.Contains(disposition, "attachment") {
		t.Errorf("a remark stopped the export")
	}

	// fixed: both tabs are gone
	save("Эй… {i}Эмм{/i}…")
	page = a.get("/Game/russian")
	if strings.Contains(page, "status=errors") || strings.Contains(page, "status=warnings") {
		t.Errorf("check tabs remain after the fix")
	}

	// the editor moves through the errors list like through any other
	save("Эй… [друг]…")
	resp, err := a.client.Get(a.url + "/Game/russian/2?status=errors")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("editor within the errors list: HTTP %d", resp.StatusCode)
	}
}

// A percent sign that begins nothing stops the game in a line of dialogue
// and is plain text in an interface string: the list of errors has the first
// and not the second, and the editor is told which of the two it shows.
func TestSinglePercentIsAnErrorInDialogueOnly(t *testing.T) {
	a := newApp(t, nil)
	a.upload(a.client, "/Game/import", map[string]string{"screens.rpy": `translate russian strings:

    # game/screens.rpy:5
    old "Volume: full"
    new ""
`})
	// string 2 is a line of dialogue, string 4 the text of a screen; the
	// double space earns the second a remark, so the list says what it
	// finds in it
	a.post("/Game/russian/2/save", url.Values{"text": {"Эй… {i}Эмм{/i}… на 100%"}, "action": {"save"}})
	a.post("/Game/russian/4/save", url.Values{"text": {"Громкость:  100%"}, "action": {"save"}})

	errors := a.get("/Game/russian?status=errors")
	if !strings.Contains(errors, "Одиночный знак %") || !strings.Contains(errors, "Umm") {
		t.Errorf("the line of dialogue is not among the errors")
	}
	if strings.Contains(errors, "Volume: full") {
		t.Errorf("the interface string is among the errors")
	}
	remarks := a.get("/Game/russian?status=warnings")
	if !strings.Contains(remarks, "Volume: full") || !strings.Contains(remarks, "Есть двойной пробел") {
		t.Errorf("the interface string is not among the remarks")
	}
	if strings.Contains(remarks, "Одиночный знак %") {
		t.Errorf("a percent sign in an interface string is called an error")
	}

	if page := a.get("/Game/russian/2"); !strings.Contains(page, `id="editor"`) || !strings.Contains(page, " data-say") {
		t.Errorf("the editor is not told that string 2 is a line of dialogue")
	}
	if page := a.get("/Game/russian/4"); !strings.Contains(page, "Volume: full") || strings.Contains(page, " data-say") {
		t.Errorf("the editor takes string 4 for a line of dialogue")
	}
}

// The editor finds markup with the patterns the server checks it with:
// app.js carries copies of qa.TokenPattern and qa.PercentPattern.
func TestEditorHasTheTokenPatternOfTheChecks(t *testing.T) {
	js, err := staticFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"var TOKEN = /" + qa.TokenPattern + "/g;",
		"var PERCENT = /" + qa.PercentPattern + "/g;",
		"Ссылки нет в оригинале: ",
		"c === ':'",
	} {
		if !strings.Contains(string(js), want) {
			t.Errorf("app.js lacks a pattern of the checks:\n%s", want)
		}
	}
}

// Adding a {a=...} tag whose target is not in the source stays an error even
// if a translator approves the line, and stops export.
func TestAddedLinkTagIsAnErrorEvenWhenApproved(t *testing.T) {
	a := newApp(t, nil)
	bob := a.translator()
	a.fetch(bob, "POST", "/Game/russian/2/save", url.Values{
		"text":   {"{a=jump:secret}Эй… {i}Эмм{/i}…{/a}"},
		"action": {"approve"},
	})

	errors := a.get("/Game/russian?status=errors")
	if !strings.Contains(errors, "Ссылки нет в оригинале: {a=jump:secret}") {
		t.Errorf("approved translation with added link is not in the errors tab")
	}
	resp, err := a.client.Get(a.url + "/Game/russian/export")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if disp := resp.Header.Get("Content-Disposition"); disp != "" {
		t.Errorf("export did not stop on added link tag: Content-Disposition=%q", disp)
	}
}

// NUL bytes submitted to the editor are stripped before saving so they can
// never break exported .rpy files.
func TestEditorStripsNULBytes(t *testing.T) {
	a := newApp(t, nil)
	a.post("/Game/russian/2/save", url.Values{
		"text":   {"Эй\x00… {i}Эмм{/i}…"},
		"action": {"save"},
	})
	if got := a.text(2); got != "Эй… {i}Эмм{/i}…" {
		t.Errorf("stored text kept NUL: %q", got)
	}
	if exported := a.get("/Game/russian/export?format=rpy&tl=script.rpy"); strings.Contains(exported, "\x00") {
		t.Errorf("export contained raw NUL byte")
	}
}
