package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// The settings page holds what sets a project up, so that the list of
// strings keeps only the day's work: every member sees the context and the
// import there, and only admins the team, the languages and deleting.
func TestSettingsPageHoldsWhatSetsAProjectUp(t *testing.T) {
	a := newApp(t, nil)

	project := a.get("/Game/russian")
	lacks(t, "the project page", project, `href="/Game/settings?lang=russian"`, "Управление")
	for _, form := range []string{`action="/Game/import"`, `action="/Game/languages"`, `action="/Game/members/add"`, `action="/Game/delete"`, `action="/Game/sync"`} {
		if strings.Contains(project, form) {
			t.Errorf("the project page still has %s", form)
		}
	}

	lacks(t, "the settings page", a.get("/Game/settings?lang=russian"),
		"Управление проектом", "Контекст и правила", "Ресурсы", "Команда и доступы", "Опасная зона",
		`href="/Game/context?lang=russian"`, `href="/Game/attachments?lang=russian"`,
		`action="/Game/import"`, `action="/Game/sync"`, `id="members"`, `action="/Game/languages"`, `action="/Game/delete"`,
		`href="/Game/russian">← К переводу</a>`,
	)

	// a translator: the context and the import, nothing that is for admins
	bob := a.translator()
	code, _, page := a.fetch(bob, "GET", "/Game/settings", nil)
	if code != http.StatusOK {
		t.Fatalf("a translator opening the settings: HTTP %d", code)
	}
	lacks(t, "the settings page of a translator", page, "Контекст и правила", `action="/Game/import"`)
	for _, admin := range []string{"members/add", `action="/Game/languages"`, `action="/Game/delete"`, "files/delete", `action="/Game/sync"`, "Добавить вложения"} {
		if strings.Contains(page, admin) {
			t.Errorf("a translator is shown %s", admin)
		}
	}
	// and the page of a project he is not in is as missing as one that does not exist
	a.post("/new", url.Values{"name": {"Secret"}})
	if code, _, _ := a.fetch(bob, "GET", "/Secret/settings", nil); code != http.StatusNotFound {
		t.Errorf("a stranger opening the settings: HTTP %d", code)
	}

	// the forms of the page bring one back to it
	if code, to, _ := a.fetch(a.client, "POST", "/Game/members/remove", url.Values{"user_id": {"2"}}); code != http.StatusSeeOther || to != "/Game/settings#members" {
		t.Errorf("removing a member: HTTP %d to %q", code, to)
	}
	if code, to, _ := a.fetch(a.client, "POST", "/Game/languages", url.Values{"code": {"settings"}}); code != http.StatusSeeOther || to != "/Game/settings#languages" {
		t.Errorf("a bad language: HTTP %d to %q", code, to)
	}
	if page := a.get("/Game/settings"); !strings.Contains(flashOf(page), "не может называться «settings»") {
		t.Errorf("flash: %q", flashOf(page))
	}
}
