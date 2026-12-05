package db

import (
	"path/filepath"
	"testing"
	"time"
)

// A code's period is taken once, and never one before it; a recovery code
// works once; taking the secret away takes the recovery codes with it, and
// so does deleting the account.
func TestTOTPIsKeptAndTaken(t *testing.T) {
	d := open(t)
	id, err := d.CreateUser("ann", "hash", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if u, _ := d.UserByName("ann"); u.TOTP {
		t.Errorf("a new account logs in with codes")
	}
	if ok, err := d.TakeTOTPStep(id, "", 100); ok || err != nil {
		t.Errorf("a period taken with no secret: %v, %v", ok, err)
	}
	if err := d.SetTOTP(id, "SECRET", 100, []string{"h1", "h2", "h2"}); err != nil {
		t.Fatal(err)
	}
	if u, _ := d.UserByName("ann"); !u.TOTP {
		t.Errorf("the secret is not seen")
	}
	if c, err := d.Codes(id); c.Secret != "SECRET" || c.Step != 100 || c.Epoch != 1 || err != nil {
		t.Errorf("codes %+v, %v", c, err)
	}
	if ok, _ := d.TakeTOTPStep(id, "OTHER", 200); ok {
		t.Errorf("a period taken for a secret that is not the user's")
	}
	for _, c := range []struct {
		step int64
		ok   bool
	}{{100, false}, {99, false}, {101, true}, {101, false}, {103, true}, {102, false}} {
		if ok, err := d.TakeTOTPStep(id, "SECRET", c.step); ok != c.ok || err != nil {
			t.Errorf("period %d taken: %v, %v", c.step, ok, err)
		}
	}
	if n, _ := d.RecoveryCodesLeft(id); n != 2 {
		t.Errorf("recovery codes: %d", n)
	}
	if ok, _ := d.UseRecoveryCode(id, "h1"); !ok {
		t.Errorf("a recovery code refused")
	}
	if ok, _ := d.UseRecoveryCode(id, "h1"); ok {
		t.Errorf("a recovery code worked twice")
	}
	if err := d.SetRecoveryCodes(id, []string{"h3"}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := d.UseRecoveryCode(id, "h2"); ok {
		t.Errorf("an old recovery code outlived new ones")
	}
	if had, err := d.ClearTOTP(id); !had || err != nil {
		t.Errorf("clearing: %v, %v", had, err)
	}
	if had, _ := d.ClearTOTP(id); had {
		t.Errorf("cleared twice")
	}
	// every change counts: on, off — and not an off that changed nothing
	if c, _ := d.Codes(id); c.Epoch != 2 || c.Secret != "" {
		t.Errorf("codes after off: %+v", c)
	}
	if n, _ := d.RecoveryCodesLeft(id); n != 0 {
		t.Errorf("recovery codes outlived the secret: %d", n)
	}
	d.SetTOTP(id, "SECRET", 0, []string{"h4"})
	if err := d.DeleteUser(id); err != nil {
		t.Fatal(err)
	}
	if n, _ := d.RecoveryCodesLeft(id); n != 0 {
		t.Errorf("recovery codes outlived the account: %d", n)
	}
}

// A session starts confirmed — the password was just given — and is
// confirmed again when it is given again.
func TestSessionsAreConfirmed(t *testing.T) {
	d := open(t)
	id, _ := d.CreateUser("ann", "hash", "admin")
	before := time.Now().Add(-time.Second)
	if err := d.OpenSession("tok", id, "hash", "", time.Hour, true); err != nil {
		t.Fatal(err)
	}
	if at, err := d.ConfirmedAt("tok"); err != nil || at.Before(before) {
		t.Errorf("a new session confirmed at %v, %v", at, err)
	}
	later := time.Now().Add(time.Hour)
	if err := d.ConfirmSession("tok", later); err != nil {
		t.Fatal(err)
	}
	if at, _ := d.ConfirmedAt("tok"); at.Unix() != later.Unix() {
		t.Errorf("confirmed at %v, want %v", at, later)
	}
	if _, err := d.ConfirmedAt("none"); err == nil {
		t.Errorf("a session that is not there confirmed")
	}
}

// A session opens only while the codes a login was checked against are the
// account's: a login with the password alone that began before codes were
// turned on, or one with a code from a phone replaced meanwhile, is told
// the codes changed; one whose password changed meanwhile is told so.
func TestSessionsNeedTheCodeOnceItIsOn(t *testing.T) {
	d := open(t)
	id, _ := d.CreateUser("ann", "hash", "admin")
	if err := d.SetTOTP(id, "SECRET", 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := d.OpenSession("a", id, "hash", "", time.Hour, true); err != ErrNeedsCode {
		t.Errorf("the password alone, codes on: %v", err)
	}
	if err := d.OpenSession("b", id, "other", "", time.Hour, true); err != ErrPasswordChanged {
		t.Errorf("an old password, codes on: %v", err)
	}
	if err := d.OpenSession("c", id, "hash", "SECRET", time.Hour, true); err != nil {
		t.Errorf("the password and a code: %v", err)
	}
	if err := d.OpenSession("d", id, "hash", "OLD", time.Hour, true); err != ErrNeedsCode {
		t.Errorf("a code from a replaced phone: %v", err)
	}
	if _, err := d.UserBySession("a"); err == nil {
		t.Errorf("a session opened without the code")
	}
}

// A session is kept by its token's hash: the database, and a copy of it,
// hold no token a browser could log in with. Sessions of earlier versions,
// kept by the token itself, are hashed at the next start — once — and go
// on working.
func TestSessionsAreKeptByHash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := d.CreateUser("ann", "hash", "admin")
	if err := d.OpenSession("new-token", id, "hash", "", time.Hour, true); err != nil {
		t.Fatal(err)
	}
	var stored string
	d.QueryRow(`SELECT token FROM sessions`).Scan(&stored)
	if stored != sessionHash("new-token") {
		t.Errorf("a session kept as %q", stored)
	}
	// a session as an earlier version kept it
	if _, err := d.Exec(`INSERT INTO sessions(token, user_id, expires_at, secure) VALUES('old-token', ?, ?, 1)`, id, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	d.Close()
	for i := 0; i < 2; i++ { // the second start hashes nothing again
		d, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, token := range []string{"old-token", "new-token"} {
			if _, err := d.UserBySession(token); err != nil {
				t.Errorf("start %d: the session %s is lost: %v", i+1, token, err)
			}
		}
		var plain int
		d.QueryRow(`SELECT COUNT(*) FROM sessions WHERE token IN ('old-token', 'new-token')`).Scan(&plain)
		if plain != 0 {
			t.Errorf("start %d: %d tokens kept as they are", i+1, plain)
		}
		d.Close()
	}
}
