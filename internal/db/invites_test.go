package db

import (
	"errors"
	"testing"
	"time"
)

func TestInvites(t *testing.T) {
	d := open(t)
	admin, _ := d.CreateUser("ann", "x", "admin")
	first, err := d.CreateInvite("tok-1", admin, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	d.CreateInvite("tok-old", admin, -time.Minute) // ran out already
	if !d.InviteValid("tok-1") || d.InviteValid("tok-old") || d.InviteValid("nonsense") || d.InviteValid("") {
		t.Errorf("validity")
	}
	// the database keeps no token, only its hash
	var stored string
	d.QueryRow(`SELECT token_hash FROM invites WHERE id = 1`).Scan(&stored)
	if stored == "tok-1" || len(stored) != 64 {
		t.Errorf("stored: %q", stored)
	}

	id, used, err := d.CreateInvitedUser("tok-1", "bob", "x", "translator")
	if err != nil {
		t.Fatal(err)
	}
	if used.ID != first || used.CreatedBy != "ann" {
		t.Errorf("the invite used: %+v, want %d made by ann", used, first)
	}
	if u, _ := d.UserByName("bob"); u.Role != "translator" || u.ID != id {
		t.Errorf("the invited user: %+v", u)
	}
	// one invite, one account; a failed attempt leaves no account behind
	if _, _, err := d.CreateInvitedUser("tok-1", "carol", "x", "translator"); !errors.Is(err, ErrInviteUsed) {
		t.Errorf("the invite used again: %v", err)
	}
	if _, err := d.UserByName("carol"); err == nil {
		t.Errorf("an account was made with a used invite")
	}
	if _, _, err := d.CreateInvitedUser("tok-old", "carol", "x", "translator"); !errors.Is(err, ErrInviteUsed) {
		t.Errorf("an invite that ran out: %v", err)
	}
	// deleting the account does not open its invite again
	d.DeleteUser(id)
	if d.InviteValid("tok-1") {
		t.Errorf("deleting the user reopened the invite")
	}

	// the list: open ones only, the ones that ran out forgotten
	d.CreateInvite("tok-2", admin, time.Hour)
	list, err := d.OpenInvites()
	if err != nil || len(list) != 1 || list[0].CreatedBy != "ann" || time.Until(list[0].ExpiresAt) < 50*time.Minute {
		t.Errorf("open invites: %+v, %v", list, err)
	}
	var left int
	d.QueryRow(`SELECT COUNT(*) FROM invites WHERE token_hash = ?`, inviteHash("tok-old")).Scan(&left)
	if left != 0 {
		t.Errorf("an invite that ran out is still kept")
	}
	if ok, _ := d.RevokeInvite(list[0].ID); !ok || d.InviteValid("tok-2") {
		t.Errorf("revoking")
	}
	if ok, _ := d.RevokeInvite(1); ok {
		t.Errorf("a used invite was revoked")
	}
}

func TestStaleApplicants(t *testing.T) {
	d := open(t)
	d.CreateUser("ann", "x", "admin")
	d.CreateApplicant("old", "x", 20)
	d.CreateApplicant("new", "x", 20)
	d.CreateUser("translator", "x", "translator")
	// a translator of long standing an admin set to wait: not a request
	paused, _ := d.CreateUser("paused", "x", "translator")
	d.SetUserRole(paused, "pending")
	// and an account set to wait before requests were told apart
	d.CreateUser("legacy", "x", "pending")
	d.Exec(`UPDATE users SET created_at = datetime('now', '-15 days') WHERE username IN ('old', 'translator', 'paused', 'legacy')`)
	d.Exec(`UPDATE users SET applied_at = datetime('now', '-15 days') WHERE username = 'old'`)
	if n, _ := d.CountApplicants(); n != 2 {
		t.Errorf("applicants: %d", n)
	}
	if u, _ := d.UserByName("paused"); d.IsApplicant(u.ID) {
		t.Errorf("an account an admin set to wait counts as a request")
	}
	n, err := d.DeleteStaleApplicants(14 * 24 * time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("removed %d, %v", n, err)
	}
	for name, want := range map[string]bool{"old": false, "new": true, "translator": true, "ann": true, "paused": true, "legacy": true} {
		if _, err := d.UserByName(name); (err == nil) != want {
			t.Errorf("%s kept: %v", name, err == nil)
		}
	}
	// no more than the limit wait
	if _, err := d.CreateApplicant("third", "x", 1); !errors.Is(err, ErrTooManyApplicants) {
		t.Errorf("past the limit: %v", err)
	}
	if _, err := d.UserByName("third"); err == nil {
		t.Errorf("an applicant past the limit was made")
	}
	// the users list says who asked, and when
	list, _ := d.ListUsers()
	for _, u := range list {
		if (u.AppliedAt != "") != (u.Username == "new") {
			t.Errorf("%s asked at %q", u.Username, u.AppliedAt)
		}
	}
	// an answer, whichever, ends the request
	u, _ := d.UserByName("new")
	d.SetUserRole(u.ID, "translator")
	d.SetUserRole(u.ID, "pending")
	if d.IsApplicant(u.ID) {
		t.Errorf("a request answered is a request still")
	}
}

func TestSessionsByWayOpened(t *testing.T) {
	d := open(t)
	u, _ := d.CreateUser("ann", "x", "admin")
	if err := d.OpenSession("plain", u, "x", "", time.Hour, false); err != nil {
		t.Fatal(err)
	}
	if err := d.OpenSession("secure", u, "x", "", time.Hour, true); err != nil {
		t.Fatal(err)
	}
	if err := d.OpenSession("other", u, "x", "", time.Hour, true); err != nil {
		t.Fatal(err)
	}
	if n, err := d.EndPlainSessions(); err != nil || n != 1 {
		t.Errorf("ended %d, %v", n, err)
	}
	if _, err := d.UserBySession("plain"); err == nil {
		t.Errorf("a plain session lives on")
	}
	d.EndOtherSessions(u, "secure")
	if _, err := d.UserBySession("secure"); err != nil {
		t.Errorf("the kept session ended")
	}
	if _, err := d.UserBySession("other"); err == nil {
		t.Errorf("another session lives on")
	}
}
