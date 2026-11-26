package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"locale/internal/db"
	"locale/internal/llm"
)

func TestGlossaryInEditorAndModel(t *testing.T) {
	var asked map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &asked)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"m","choices":[{"finish_reason":"stop","message":{"content":"{\"variants\":[{\"text\":\"Эй…\",\"note\":\"\"}]}"}}]}`)
	}))
	defer api.Close()
	a := newApp(t, llm.NewOpenAICompatible(api.URL, "", "m"))

	// the context page saves notes, characters and the glossary of its language together
	a.post("/projects/1/context?lang=russian", url.Values{
		"about":         {"Все на «ты»."},
		"code":          {"m"},
		"name":          {"Мэри"},
		"note":          {""},
		"g_term":        {"class", "Umm", "", "Nowhere"},
		"g_translation": {"занятия", "Эмм", "без термина", "нигде"},
		"g_note":        {"мн. число", "", "", ""},
	})
	terms, _ := a.db.Glossary(1, "russian")
	if len(terms) != 3 || terms[0].Term != "class" || terms[0].Note != "мн. число" {
		t.Fatalf("saved glossary: %+v", terms)
	}
	if p, _ := a.db.ProjectByID(1); p.Notes != "Все на «ты»." {
		t.Errorf("notes were not saved with the glossary: %q", p.Notes)
	}
	page := a.get("/projects/1/context?lang=russian")
	for _, want := range []string{`value="class"`, `value="занятия"`, `value="мн. число"`, "Глоссарий · russian"} {
		if !strings.Contains(page, want) {
			t.Errorf("context page lacks %q", want)
		}
	}

	// string 1 is `s "Hi there! How was class?"`: its term is offered next to the source
	editor := a.get("/projects/1/strings/1?lang=russian")
	if !strings.Contains(editor, `data-insert="занятия"`) || strings.Contains(editor, `data-insert="нигде"`) {
		t.Errorf("editor shows the wrong terms")
	}
	// string 3 is "Silence.": nothing from the glossary
	if strings.Contains(a.get("/projects/1/strings/3?lang=russian"), `id="gloss"`) {
		t.Errorf("glossary block shown for a line without terms")
	}

	// the model is told the terms of the line it translates, and only those
	a.post("/projects/1/strings/2/suggest?lang=russian", nil)
	user := asked["messages"].([]any)[1].(map[string]any)["content"].(string)
	if !strings.Contains(user, "<glossary>\nUmm — Эмм\n</glossary>") || strings.Contains(user, "занятия (мн. число)") {
		t.Errorf("glossary in the request to the model:\n%s", user)
	}
}

func TestSearchAndReplace(t *testing.T) {
	a := newApp(t, nil)
	const form = "/projects/1/replace"

	// the list links to it for admins
	if !strings.Contains(a.get("/projects/1?lang=russian"), "найти и заменить") {
		t.Errorf("no link to search and replace on the project page")
	}

	// preview: shows the change, changes nothing
	preview := a.get(form + "?lang=russian&find=" + url.QueryEscape("занятия") + "&replace=" + url.QueryEscape("уроки"))
	for _, want := range []string{
		"Найдено 1 вхождение в 1 переводе",
		`<mark class="old">занятия</mark>`,
		`<mark class="new">уроки</mark>`,
		"Заменить в 1 переводе",
	} {
		if !strings.Contains(preview, want) {
			t.Errorf("preview lacks %q", want)
		}
	}
	if tr, _ := a.db.TranslationFor(1, "russian"); tr.Text != "Привет! Как прошли занятия?" {
		t.Fatalf("the preview changed the translation: %q", tr.Text)
	}
	if nothing := a.get(form + "?lang=russian&find=" + url.QueryEscape("такого нет")); !strings.Contains(nothing, "Совпадений нет") {
		t.Errorf("no message for a search without matches")
	}

	// apply
	page := a.post(form, url.Values{"lang": {"russian"}, "find": {"занятия"}, "replace": {"уроки"}})
	if msg := flashOf(page); !strings.Contains(msg, "Заменено: 1 вхождение в 1 переводе") {
		t.Errorf("result: %q", msg)
	}
	if tr, _ := a.db.TranslationFor(1, "russian"); tr.Text != "Привет! Как прошли уроки?" {
		t.Errorf("after replace: %q", tr.Text)
	}
	if editor := a.get("/projects/1/strings/1?lang=russian"); !strings.Contains(editor, "поиск и замена") || !strings.Contains(editor, "Привет! Как прошли занятия?") {
		t.Errorf("the replace is not in the history of the string")
	}
	vs, _ := a.db.History(1, "russian", 10)
	if vs[0].Source != db.SourceReplace {
		t.Errorf("history: %+v", vs)
	}

	// only admins
	jar, _ := cookiejar.New(nil)
	bob := &http.Client{Jar: jar}
	resp, _ := bob.PostForm(a.url+"/register", url.Values{"username": {"bob"}, "password": {"test-pass"}})
	resp.Body.Close()
	a.db.SetUserRole(2, "translator")
	a.db.AddMember(1, 2)
	resp, _ = bob.Get(a.url + form + "?lang=russian")
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("translator opened search and replace: HTTP %d", resp.StatusCode)
	}
	resp, _ = bob.PostForm(a.url+form, url.Values{"lang": {"russian"}, "find": {"уроки"}, "replace": {"x"}})
	resp.Body.Close()
	if tr, _ := a.db.TranslationFor(1, "russian"); resp.StatusCode != http.StatusForbidden || tr.Text != "Привет! Как прошли уроки?" {
		t.Errorf("translator ran a replace: HTTP %d, text %q", resp.StatusCode, tr.Text)
	}
	resp, _ = bob.Get(a.url + "/projects/1?lang=russian")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), "найти и заменить") {
		t.Errorf("translator sees the link to search and replace")
	}
}
