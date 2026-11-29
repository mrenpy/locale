package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"locale/internal/db"
	"locale/internal/llm"
)

const teamRules = "Вместо длинного тире ставь дефис.\nКавычки только прямые."

// What the team asks of a model in every project is set on the server page,
// by an admin, and goes along when the model translates a file.
func TestModelRulesForEveryProject(t *testing.T) {
	model := newModelAPI(t)
	a := newApp(t, model.client())
	a.quick(5)
	a.db.SetProjectNotes(1, "Все на «ты».")
	stored := func() string {
		t.Helper()
		v, err := a.db.Setting(db.SettingModelRules)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	lacks(t, "the server page", a.get("/admin/server"),
		"Общие указания для модели", `<form method="post" action="/admin/model-rules"`,
		`name="rules" rows="8" maxlength="4000"`, `></textarea>`, "включены",
	)
	// as a browser sends it: CRLF, and what the hand left around the text
	code, to, _ := a.fetch(a.client, "POST", "/admin/model-rules", url.Values{"rules": {"  Вместо длинного тире ставь дефис.\r\nКавычки только прямые.\r\n\r\n"}})
	if code != http.StatusSeeOther || to != "/admin/server" {
		t.Fatalf("save: HTTP %d to %q", code, to)
	}
	page := a.get(to)
	if msg := flashOf(page); !strings.Contains(msg, "Указания сохранены") {
		t.Errorf("message: %q", msg)
	}
	if stored() != teamRules || !strings.Contains(page, ">"+teamRules+"</textarea>") {
		t.Errorf("the rules as stored: %q", stored())
	}
	// a project's context page sends its admin there for what is not about the game
	lacks(t, "the context page", a.get("/Game/context"), `общие для всех проектов`, `<a href="/admin/server">`)

	// a file is translated with them: they stand before the notes about the game
	if job := a.translateFile("script.rpy"); job.state != jobDone {
		t.Fatalf("run: %+v", job)
	}
	system := model.systems[0]
	rules, notes := strings.Index(system, "<team_rules>\n"+teamRules+"\n</team_rules>"), strings.Index(system, "<game_notes>\nВсе на «ты».")
	if rules < 0 || notes < rules {
		t.Errorf("the system message: rules at %d, notes about the game at %d:\n%s", rules, notes, system)
	}

	// a translator has no say in it, and is not told where it is set
	bob := a.translator()
	if code, _, _ := a.fetch(bob, "POST", "/admin/model-rules", url.Values{"rules": {"Переводи как хочешь."}}); code != http.StatusForbidden || stored() != teamRules {
		t.Errorf("a translator setting the rules: HTTP %d, rules %q", code, stored())
	}
	if _, _, page := a.fetch(bob, "GET", "/Game/context", nil); strings.Contains(page, "/admin/server") {
		t.Errorf("a translator is sent to the server page")
	}

	// more than fits is cut, and an emptied field is no rules at all
	a.post("/admin/model-rules", url.Values{"rules": {strings.Repeat("ё", 5000)}})
	if n := utf8.RuneCountInString(stored()); n != 4000 {
		t.Errorf("rules over the limit: %d characters kept", n)
	}
	if msg := flashOf(a.post("/admin/model-rules", url.Values{"rules": {" \r\n "}})); !strings.Contains(msg, "больше нет") || stored() != "" {
		t.Errorf("emptied rules: %q, message %q", stored(), msg)
	}
}

// The same rules go along when a translator asks for suggestions for a line.
func TestModelRulesInSuggestions(t *testing.T) {
	var asked struct {
		Messages []struct{ Role, Content string }
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &asked)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, answer("stop", `{"variants":[{"text":"Эй… {i}Эмм{/i}…","note":""}]}`))
	}))
	defer api.Close()
	a := newApp(t, llm.NewOpenAICompatible(api.URL, "", "m"))

	// nothing set: the model is told nothing about rules
	a.post("/Game/russian/2/suggest", nil)
	if len(asked.Messages) != 2 || strings.Contains(asked.Messages[0].Content, "team_rules") {
		t.Fatalf("a request without rules: %+v", asked.Messages)
	}
	a.post("/admin/model-rules", url.Values{"rules": {teamRules}})
	if block := a.post("/Game/russian/2/suggest", nil); !strings.Contains(block, "Эй… {i}Эмм{/i}…") {
		t.Fatalf("no suggestion:\n%s", block)
	}
	if system := asked.Messages[0].Content; !strings.Contains(system, "<team_rules>\n"+teamRules+"\n</team_rules>") {
		t.Errorf("the system message lacks the rules:\n%s", system)
	}
}

// A character's description has room for how she talks and whom she calls
// what; people are shown the beginning of a long one.
func TestLongCharacterDescription(t *testing.T) {
	a := newApp(t, nil)
	manner := strings.TrimSpace(strings.Repeat("Говорит быстро и сбивчиво. ", 60)) // some 1600 characters
	a.post("/Game/context", url.Values{
		"about": {""},
		"code":  {"m", "s"}, "name": {"Мэри", "Сильви"},
		"note": {strings.Repeat("я", 2500), "Подруга детства.\r\n\r\n" + manner + "\r\n"},
	})
	want := "Подруга детства.\n\n" + manner
	chars, err := a.db.Characters(1)
	if err != nil {
		t.Fatal(err)
	}
	if chars["s"].Note != want {
		t.Errorf("a long description was not kept whole: %d characters of %d", utf8.RuneCountInString(chars["s"].Note), utf8.RuneCountInString(want))
	}
	if n := utf8.RuneCountInString(chars["m"].Note); n != 2000 {
		t.Errorf("a description over the limit: %d characters kept", n)
	}

	lacks(t, "the context page", a.get("/Game/context"),
		`<textarea class="note" name="note" rows="2" maxlength="2000"`, "до 2000 знаков",
		">"+want+"</textarea>", `name="name" value="Сильви" maxlength="80"`,
	)
	// the editor of her line shows the description, the list its beginning in a tooltip
	lacks(t, "the editor", a.get("/Game/russian/1"), `<p class="who-note">`+want+`</p>`)
	tip := regexp.MustCompile(`title="(Сильви \(s\) — [^"]*)"`).FindStringSubmatch(a.get("/Game/russian"))
	if tip == nil || !strings.HasPrefix(tip[1], "Сильви (s) — Подруга детства. Говорит быстро") || !strings.HasSuffix(tip[1], "…") ||
		utf8.RuneCountInString(tip[1]) > 220 {
		t.Errorf("the tooltip of her lines: %q", tip)
	}
}
