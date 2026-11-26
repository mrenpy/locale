package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestChecksInListAndExport(t *testing.T) {
	a := newApp(t, nil)
	save := func(text string) {
		a.post("/projects/1/strings/2/save?lang=russian", url.Values{"text": {text}, "action": {"save"}})
	}
	export := func(query string) (int, string, string) {
		resp, err := a.client.Get(a.url + "/projects/1/export?lang=russian" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body := make([]byte, 1<<16)
		n, _ := resp.Body.Read(body)
		return resp.StatusCode, resp.Header.Get("Content-Disposition"), string(body[:n])
	}

	// a clean project: no check tabs, export just works
	page := a.get("/projects/1?lang=russian")
	if strings.Contains(page, "status=errors") || strings.Contains(page, "status=warnings") {
		t.Errorf("check tabs shown for a clean project")
	}
	if _, disposition, body := export(""); !strings.Contains(disposition, "attachment") || !strings.Contains(body, "translate russian") {
		t.Errorf("export of a clean project: %q", disposition)
	}

	// string 2 is `m "Hey... {i}Umm{/i}..."`; leave its tag open
	save("Эй… {i}Эмм…")
	page = a.get("/projects/1?lang=russian")
	if !strings.Contains(page, "status=errors") {
		t.Fatalf("no Errors tab after saving broken markup")
	}
	errors := a.get("/projects/1?lang=russian&status=errors")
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
	if _, disposition, body := export("&force=1"); !strings.Contains(disposition, "attachment") || !strings.Contains(body, "{i}Эмм") {
		t.Errorf("forced export: %q", disposition)
	}

	// a lesser slip is a remark: listed, but not in the way of the export
	save("Эй… Эмм…")
	page = a.get("/projects/1?lang=russian")
	if strings.Contains(page, "status=errors") || !strings.Contains(page, "status=warnings") {
		t.Errorf("tabs after downgrading the error to a remark")
	}
	if remarks := a.get("/projects/1?lang=russian&status=warnings"); !strings.Contains(remarks, "В переводе не хватает: {/i} {i}") {
		t.Errorf("remarks tab lacks the remark")
	}
	if _, disposition, _ := export(""); !strings.Contains(disposition, "attachment") {
		t.Errorf("a remark stopped the export")
	}

	// fixed: both tabs are gone
	save("Эй… {i}Эмм{/i}…")
	page = a.get("/projects/1?lang=russian")
	if strings.Contains(page, "status=errors") || strings.Contains(page, "status=warnings") {
		t.Errorf("check tabs remain after the fix")
	}

	// the editor moves through the errors list like through any other
	save("Эй… [друг]…")
	resp, err := a.client.Get(a.url + "/projects/1/strings/2?lang=russian&status=errors")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("editor within the errors list: HTTP %d", resp.StatusCode)
	}
}
