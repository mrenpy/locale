package db

import "testing"

// Suggestions are counted a day at a time: up to the limit, any number with
// no limit; one given back can be asked again; another day starts afresh;
// counts older than a month are forgotten.
func TestSuggestionsCountAgainstTheDaysLimit(t *testing.T) {
	d := open(t)
	bob, _ := d.CreateUser("bob", "x", "translator")
	ann, _ := d.CreateUser("ann", "x", "admin")
	if n, err := d.SuggestQuota(); err != nil || n != DefaultSuggestQuota {
		t.Errorf("the limit nobody set: %d, %v", n, err)
	}
	d.SetSuggestQuota(0)
	if n, _ := d.SuggestQuota(); n != 0 {
		t.Errorf("no limit: %d", n)
	}

	const day = "2026-01-15"
	take := func(user int64, day string, quota int) bool {
		t.Helper()
		ok, err := d.TakeSuggestion(user, day, quota)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !take(bob, day, 2) || !take(bob, day, 2) || take(bob, day, 2) {
		t.Errorf("a limit of two")
	}
	d.GiveBackSuggestion(bob, day)
	if !take(bob, day, 2) || take(bob, day, 2) {
		t.Errorf("one given back")
	}
	if !take(bob, "2026-01-16", 2) {
		t.Errorf("the next day")
	}
	for range 5 {
		if !take(ann, day, 0) {
			t.Fatalf("no limit")
		}
	}
	used, err := d.SuggestionsOn(day)
	if err != nil || len(used) != 2 || used[0] != (Usage{"ann", "admin", 5}) || used[1] != (Usage{"bob", "translator", 2}) {
		t.Errorf("the day's counts: %+v, %v", used, err)
	}

	take(bob, "2000-01-01", 2)
	take(bob, Today(), 2)
	if err := d.DeleteOldUsage(); err != nil {
		t.Fatal(err)
	}
	if old, _ := d.SuggestionsOn("2000-01-01"); len(old) != 0 {
		t.Errorf("counts from long ago kept")
	}
	if now, _ := d.SuggestionsOn(Today()); len(now) != 1 {
		t.Errorf("today's count gone")
	}
}
