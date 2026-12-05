package web

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

var reResetLink = regexp.MustCompile(`/reset\?key=([0-9a-f]{64})`)

// resetLink makes a link to set a new password for the account id, as an
// admin does on the Users page, and returns its key.
func (a *app) resetLink(id string) string {
	a.t.Helper()
	m := reResetLink.FindStringSubmatch(flashOf(a.post("/admin/users/"+id+"/reset", url.Values{})))
	if m == nil {
		a.t.Fatal("no link made")
	}
	return m[1]
}

// An admin makes a link for someone who forgot their password. It works
// once; a newer one replaces it; setting a password through it ends every
// session of the account, and codes from an app stay on. Only an admin
// makes links, and not for their own account.
func TestResetLinksWorkOnceAndKeepCodes(t *testing.T) {
	a := newApp(t, nil)
	logged := watchLog(t)
	bob := a.translator()
	first := a.resetLink("2")
	key := a.resetLink("2")
	if _, _, page := a.fetch(anonymous(), "GET", "/reset?key="+first, nil); !strings.Contains(page, "Ссылка не действует") {
		t.Errorf("a replaced link still works")
	}
	if _, _, page := a.fetch(anonymous(), "GET", "/reset?key="+key, nil); !strings.Contains(page, "<b>bob</b>") || !strings.Contains(page, `name="key" value="`+key+`"`) {
		t.Errorf("the link's page:\n%s", page)
	}

	c := anonymous()
	if _, to, _ := a.fetch(c, "POST", "/reset", url.Values{"key": {key}, "password": {"bob"}}); to != "/reset?key="+key {
		t.Errorf("a password that will not do: to %q", to)
	}
	if _, to, _ := a.fetch(c, "POST", "/reset", url.Values{"key": {key}, "password": {"brand-new-pass"}}); to != "/login" {
		t.Fatalf("the new password: to %q", to)
	}
	if code, _, _ := a.fetch(bob, "GET", "/Game", nil); code != http.StatusSeeOther {
		t.Errorf("a session outlived the new password: HTTP %d", code)
	}
	if _, to, _ := a.fetch(anonymous(), "POST", "/login", url.Values{"username": {"bob"}, "password": {"test-pass"}}); to != "/login" {
		t.Errorf("the old password still works: to %q", to)
	}
	if _, to, _ := a.fetch(anonymous(), "POST", "/login", url.Values{"username": {"bob"}, "password": {"brand-new-pass"}}); to != "/" {
		t.Errorf("the new password: to %q", to)
	}
	if _, to, _ := a.fetch(anonymous(), "POST", "/reset", url.Values{"key": {key}, "password": {"another-pass"}}); to != "/login" {
		t.Errorf("a used link, again: to %q", to)
	}

	// the address is not a project's
	a.post("/new", url.Values{"name": {"reset"}})
	if p, err := a.db.ProjectByID(2); err != nil || strings.EqualFold(p.Slug, "reset") {
		t.Errorf("a project took the address of the links: %+v, %v", p, err)
	}

	// only an admin makes links, and not for themselves
	bob = anonymous()
	a.login(bob, "bob", "brand-new-pass")
	if code, _, _ := a.fetch(bob, "POST", "/admin/users/1/reset", url.Values{}); code != http.StatusForbidden {
		t.Errorf("a translator made a link: HTTP %d", code)
	}
	if msg := flashOf(a.post("/admin/users/1/reset", url.Values{})); !strings.Contains(msg, "Свой пароль") || reResetLink.MatchString(msg) {
		t.Errorf("a link for oneself: %q", msg)
	}

	// codes stay on: the link changes the password only
	a.turnOnCodes(bob, "brand-new-pass")
	key = a.resetLink("2")
	a.fetch(anonymous(), "POST", "/reset", url.Values{"key": {key}, "password": {"bob-newer-pass"}})
	if _, to, _ := a.fetch(anonymous(), "POST", "/login", url.Values{"username": {"bob"}, "password": {"bob-newer-pass"}}); to != "/login/code" {
		t.Errorf("a new password through a link took the codes away: to %q", to)
	}
	lines := strings.Join(auditLines(t, logged), "\n")
	for _, want := range []string{
		`audit: reset link made: ip=127.0.0.1 user="ann" account="bob"`,
		`audit: password reset: ip=127.0.0.1 user="bob"`,
	} {
		if !strings.Contains(lines, want) {
			t.Errorf("no %q among\n%s", want, lines)
		}
	}
}
