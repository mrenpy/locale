package db

import (
	"testing"
)

func TestClearShown(t *testing.T) {
	d := open(t)
	ann, _ := d.CreateUser("ann", "x", "admin")
	bob, _ := d.CreateUser("bob", "x", "translator")
	pid, _ := d.CreateProject("Game")
	importTL(t, d, pid, blankTL, false)

	// what a search found: two translations with the same wrong word, one of
	// them approved, and a model's draft
	sure := set(t, d, pid, "Are you sure?", "e", "Ты уверин?", bob)
	mary := set(t, d, pid, "Are you sure?", "m", "Ты уверина?", bob)
	d.SetTranslation(mary, "russian", "Ты уверина?", "approved", ann, SourceEdit)
	back := set(t, d, pid, "Back", "ui", "Назад", bob)
	var quick int64
	d.QueryRow(`SELECT id FROM strings WHERE project_id = ? AND source_text = 'Quick save complete.'`, pid).Scan(&quick)
	d.SaveMachineTranslations("russian", []MachineLine{{StringID: quick, Text: "Быстрое уверин."}}, bob)

	pick := func(id int64) Pick {
		t.Helper()
		s, err := d.StringByID(id)
		if err != nil {
			t.Fatal(err)
		}
		tr, _ := d.TranslationFor(id, "russian")
		return Pick{Num: s.Num, Mark: TextMark(tr.Text)}
	}
	page := []Pick{pick(sure), pick(mary), pick(back), pick(quick)}

	// one of them is fixed by hand before the button is pressed
	d.SetTranslation(back, "russian", "Вернуться", "translated", bob, SourceEdit)

	cleared, changed, err := d.ClearShown(pid, "russian", append(page, Pick{Num: 999, Mark: "abc"}, page[0]), ann)
	if err != nil {
		t.Fatal(err)
	}
	if cleared != 3 || changed != 2 {
		t.Errorf("cleared %d, changed %d", cleared, changed)
	}
	// the strings are untranslated again — approved or a draft, it makes no difference
	for _, id := range []int64{sure, mary, quick} {
		if tr, _ := d.TranslationFor(id, "russian"); tr.Text != "" || tr.Status != "untranslated" || tr.Machine {
			t.Errorf("string %d after clearing: %+v", id, tr)
		}
	}
	if tr, _ := d.TranslationFor(back, "russian"); tr.Text != "Вернуться" {
		t.Errorf("the translation that was fixed meanwhile: %q", tr.Text)
	}
	if _, stats, _ := d.FileStats(pid, "russian"); stats.Translated+stats.Approved != 1 {
		t.Errorf("translated after clearing: %+v", stats)
	}
	if n, _ := d.MachineCount(pid, "russian", ""); n != 0 {
		t.Errorf("drafts after clearing: %d", n)
	}

	// a second press on the same page finds nothing to remove
	if cleared, changed, _ := d.ClearShown(pid, "russian", page, ann); cleared != 0 || changed != 4 {
		t.Errorf("a second time: cleared %d, changed %d", cleared, changed)
	}

	// nothing is lost: the text is the version before the empty one, to be brought back
	vs, _ := d.History(mary, "russian", 5)
	if len(vs) != 3 || vs[0].Text != "" || vs[0].Status != "untranslated" || vs[0].User != "ann" || vs[1].Text != "Ты уверина?" || vs[1].Status != "approved" {
		t.Fatalf("history: %+v", vs)
	}
	d.SetTranslation(mary, "russian", vs[1].Text, "translated", ann, SourceRestore)
	if tr, _ := d.TranslationFor(mary, "russian"); tr.Text != "Ты уверина?" {
		t.Errorf("restored: %q", tr.Text)
	}
}
