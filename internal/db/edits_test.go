package db

import (
	"path/filepath"
	"testing"
)

// Undoing a person's edits since a day brings back, for every translation
// whose latest version is theirs, the version before their run of changes:
// someone else's (a model's stays a model's, even brought back by an earlier
// undo), their own from before the day, or nothing for a translation they
// began. A translation someone changed after them is left alone, and undoing
// twice changes nothing more.
func TestRevertEditsUndoOnlyWhatIsStillTheirs(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	ann, _ := d.CreateUser("ann", "x", "admin")
	bob, _ := d.CreateUser("bob", "x", "translator")
	carl, _ := d.CreateUser("carl", "x", "translator")
	importTL(t, d, pid, tl, false)
	id := func(source string) int64 {
		t.Helper()
		var id int64
		if err := d.QueryRow(`SELECT id FROM strings WHERE source_text = ?`, source).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	hello, copied, empty, left, quit := id("Hello."), id("Placeholder copy."), id("Empty one."), id("Go left"), id("Quit")
	write := func(s int64, text string, by int64) {
		t.Helper()
		if err := d.SetTranslation(s, "russian", text, "translated", by, SourceEdit); err != nil {
			t.Fatal(err)
		}
	}

	// before the day
	d.SaveMachineTranslations("russian", []MachineLine{{StringID: copied, Text: "Заглушка"}}, ann)
	write(hello, "Привет!!", bob)
	write(quit, "Выйти", carl)
	if _, err := d.Exec(`UPDATE translation_history SET created_at = '2026-01-01 00:00:00'`); err != nil {
		t.Fatal(err)
	}
	const since = "2026-06-01 00:00:00"

	// after it
	write(hello, "Привет, бяка", bob)
	write(copied, "Порча", bob)
	write(empty, "Пусто?", bob)
	write(left, "Направо", bob)
	write(left, "Налево!", carl)
	write(quit, "Порча", bob)
	write(quit, "Совсем порча", bob)

	edits, total, err := d.UserEdits(bob, since, 3)
	if err != nil || total != 6 || len(edits) != 3 || edits[0].Text != "Совсем порча" || edits[0].Slug != "Game" || edits[0].Num == 0 {
		t.Fatalf("bob's edits: %d %+v, %v", total, edits, err)
	}
	if _, total, _ := d.UserEdits(bob, "", 100); total != 7 {
		t.Errorf("bob's edits of all time: %d", total)
	}

	reverted, kept, err := d.RevertEdits(bob, since, ann)
	if err != nil || reverted != 4 || kept != 1 {
		t.Fatalf("reverted %d, left %d, %v", reverted, kept, err)
	}
	for _, c := range []struct {
		name    string
		s       int64
		text    string
		status  string
		machine bool
	}{
		{"their own from before the day", hello, "Привет!!", "translated", false},
		{"a model's", copied, "Заглушка", "translated", true},
		{"one they began", empty, "", "untranslated", false},
		{"changed after them", left, "Налево!", "translated", false},
		{"someone else's, past two of theirs", quit, "Выйти", "translated", false},
	} {
		tr, err := d.TranslationFor(c.s, "russian")
		if err != nil || tr.Text != c.text || tr.Status != c.status || tr.Machine != c.machine {
			t.Errorf("%s: %+v, %v", c.name, tr, err)
		}
	}
	if h, _ := d.History(quit, "russian", 1); len(h) != 1 || h[0].Source != SourceRevert || h[0].User != "ann" {
		t.Errorf("the history of an undone translation: %+v", h)
	}
	if tr, _ := d.TranslationFor(hello, "russian"); tr.UpdatedBy != ann {
		t.Errorf("undone by %d, want ann", tr.UpdatedBy)
	}

	if reverted, kept, err := d.RevertEdits(bob, since, ann); err != nil || reverted != 0 || kept != 5 {
		t.Errorf("undoing again: reverted %d, left %d, %v", reverted, kept, err)
	}

	// the model's text, brought back by the undo above, spoiled and undone again
	write(copied, "Ещё порча", carl)
	if _, _, err := d.RevertEdits(carl, since, ann); err != nil {
		t.Fatal(err)
	}
	if tr, _ := d.TranslationFor(copied, "russian"); tr.Text != "Заглушка" || !tr.Machine {
		t.Errorf("a model's text after two undos: %+v", tr)
	}
}

// A database from before versions kept the model's mark gets it for the
// versions a model wrote, once, on the next start.
func TestModelVersionsGetTheirMarkOnUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := d.CreateProject("Game")
	importTL(t, d, pid, tl, false)
	var id int64
	d.QueryRow(`SELECT id FROM strings WHERE source_text = 'Placeholder copy.'`).Scan(&id)
	d.SaveMachineTranslations("russian", []MachineLine{{StringID: id, Text: "Заглушка"}}, 0)
	d.Exec(`UPDATE translation_history SET machine = 0`) // as an earlier version left it
	d.Close()

	d, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var marked int
	d.QueryRow(`SELECT COUNT(*) FROM translation_history WHERE machine = 1 AND source = ?`, SourceMachine).Scan(&marked)
	if marked != 1 {
		t.Errorf("model's versions marked: %d, want 1", marked)
	}
}
