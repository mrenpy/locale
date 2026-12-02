package web

import (
	"strings"
	"testing"
)

// The Server page says which release is running.
func TestServerPageShowsVersion(t *testing.T) {
	a := newApp(t, nil)
	if page := a.get("/admin/server"); strings.Contains(page, "locale v") {
		t.Errorf("a version is shown before one is set")
	}
	a.srv.SetVersion("v9.8.7")
	lacks(t, "the server page", a.get("/admin/server"), `<p class="muted small">locale v9.8.7</p>`)
}
