package db

import (
	"testing"
	"time"
)

// A link works once, and only until it runs out, and while the admin who
// made it is still an admin; a newer one for the same account replaces it;
// using it sets the password and ends the account's sessions at once;
// clearing out removes the used and the run-out ones.
func TestResetLinksWorkOnce(t *testing.T) {
	d := open(t)
	id, _ := d.CreateUser("ann", "hash", "admin")
	if _, err := d.CreateReset("late", id, id, -time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ResetUser("late"); err != ErrResetUsed {
		t.Errorf("a link that ran out: %v", err)
	}
	d.CreateReset("first", id, id, time.Hour)
	d.CreateReset("second", id, id, time.Hour)
	if _, err := d.ResetUser("first"); err != ErrResetUsed {
		t.Errorf("a replaced link: %v", err)
	}
	if u, err := d.ResetUser("second"); err != nil || u.Username != "ann" {
		t.Fatalf("the link: %+v, %v", u, err)
	}
	if err := d.OpenSession("s", id, "hash", "", time.Hour, true); err != nil {
		t.Fatal(err)
	}
	if u, err := d.UseReset("second", "new-hash"); err != nil || u.ID != id {
		t.Fatalf("using the link: %+v, %v", u, err)
	}
	if _, err := d.UseReset("second", "newer-hash"); err != ErrResetUsed {
		t.Errorf("a link used twice: %v", err)
	}
	if h, _ := d.PassHashForUser(id); h != "new-hash" {
		t.Errorf("the password: %q", h)
	}
	if _, err := d.UserBySession("s"); err == nil {
		t.Errorf("a session outlived the new password")
	}
	bob, _ := d.CreateUser("bob", "hash", "admin")
	d.CreateReset("by bob", id, bob, time.Hour)
	d.SetUserRole(bob, "translator")
	if _, err := d.ResetUser("by bob"); err != ErrResetUsed {
		t.Errorf("a link by someone no longer an admin: %v", err)
	}
	if _, err := d.UseReset("by bob", "bobs-hash"); err != ErrResetUsed {
		t.Errorf("using a link by someone no longer an admin: %v", err)
	}
	d.CreateReset("open", id, id, time.Hour)
	d.CreateReset("run out", bob, id, -time.Second)
	if err := d.DeleteOldResets(); err != nil {
		t.Fatal(err)
	}
	var n int
	d.QueryRow(`SELECT COUNT(*) FROM password_resets`).Scan(&n)
	if n != 1 {
		t.Errorf("links after clearing out: %d, want the open one", n)
	}
}
