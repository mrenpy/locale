package db

import (
	"testing"
)

func TestApproveShown(t *testing.T) {
	d := open(t)
	ann, _ := d.CreateUser("ann", "x", "admin")
	bob, _ := d.CreateUser("bob", "x", "translator")
	pid, _ := d.CreateProject("Game")
	other, _ := d.CreateProject("Other")
	importTL(t, d, pid, blankTL, false)
	importTL(t, d, other, blankTL, false)

	// four translations on a reviewer's page: one of them a model's draft
	sure := set(t, d, pid, "Are you sure?", "e", "Ты уверен?", bob)
	back := set(t, d, pid, "Back", "ui", "Назад", bob)
	dots := set(t, d, pid, "...", "e", "...", bob)
	var quick int64
	d.QueryRow(`SELECT id FROM strings WHERE project_id = ? AND source_text = 'Quick save complete.'`, pid).Scan(&quick)
	d.SaveMachineTranslations("russian", []MachineLine{{StringID: quick, Text: "Быстрое сохранение завершено."}}, bob)

	pick := func(id int64) Pick {
		t.Helper()
		s, err := d.StringByID(id)
		if err != nil {
			t.Fatal(err)
		}
		tr, _ := d.TranslationFor(id, "russian")
		return Pick{Num: s.Num, Mark: TextMark(tr.Text)}
	}
	page := []Pick{pick(sure), pick(back), pick(dots), pick(quick)}

	// while the reviewer reads, one translation is edited and one is emptied
	d.SetTranslation(back, "russian", "Вернуться", "translated", bob, SourceEdit)
	d.SetTranslation(dots, "russian", "", "translated", bob, SourceEdit)

	// a string that is not in the project, one named twice, a mark that never was
	page = append(page, Pick{Num: 999, Mark: "abc"}, pick(sure), Pick{Num: page[3].Num + 0, Mark: page[3].Mark})
	approved, changed, err := d.ApproveShown(pid, "russian", page, ann)
	if err != nil {
		t.Fatal(err)
	}
	if approved != 2 || changed != 3 {
		t.Errorf("approved %d, changed %d", approved, changed)
	}
	for id, want := range map[int64]string{sure: "approved", back: "translated", dots: "untranslated", quick: "approved"} {
		if tr, _ := d.TranslationFor(id, "russian"); tr.Status != want {
			t.Errorf("string %d: %s, want %s", id, tr.Status, want)
		}
	}
	// the approval is the reviewer's, in the history too; the model's draft is hers now
	tr, _ := d.TranslationFor(quick, "russian")
	if tr.Machine || tr.UpdatedByName != "ann" || tr.Text != "Быстрое сохранение завершено." {
		t.Errorf("the approved draft: %+v", tr)
	}
	if vs, _ := d.History(sure, "russian", 5); len(vs) != 2 || vs[0].Status != "approved" || vs[0].User != "ann" || vs[0].Text != "Ты уверен?" {
		t.Errorf("history: %+v", vs)
	}

	// a second click on the same page approves nothing more and complains of nothing new
	approved, changed, _ = d.ApproveShown(pid, "russian", page[:4], ann)
	if approved != 0 || changed != 2 {
		t.Errorf("a second time: approved %d, changed %d", approved, changed)
	}
	// numbers are the project's own: the same page sent to another project finds other strings
	if approved, _, _ := d.ApproveShown(other, "russian", page[:4], ann); approved != 0 {
		t.Errorf("approved in another project: %d", approved)
	}
	// an obsolete string is not approved
	d.SetObsolete(back, true)
	if approved, changed, _ := d.ApproveShown(pid, "russian", []Pick{pick(back)}, ann); approved != 0 || changed != 1 {
		t.Errorf("an obsolete string: approved %d, changed %d", approved, changed)
	}
}

// A warning on an approved translation is not repeated: it was seen and meant.
func TestApprovedTranslationsCarryNoWarnings(t *testing.T) {
	d := open(t)
	ann, _ := d.CreateUser("ann", "x", "admin")
	pid, _ := d.CreateProject("Game")
	importTL(t, d, pid, blankTL, false)

	warned := set(t, d, pid, "Are you sure?", "e", "Ты уверен?  ", ann)   // a stray space: a warning
	broken := set(t, d, pid, "Are you sure?", "m", "Ты {b}уверена?", ann) // an unclosed tag: an error
	counts := func() (int, int, int, int) {
		t.Helper()
		errs, warns, err := d.IssueCounts(pid, "russian", "")
		if err != nil {
			t.Fatal(err)
		}
		_, inErrs, _ := d.ListStrings(pid, Filter{Lang: "russian", Status: StatusErrors}, 1, 50)
		_, inWarns, _ := d.ListStrings(pid, Filter{Lang: "russian", Status: StatusWarnings}, 1, 50)
		return errs, warns, inErrs, inWarns
	}
	if errs, warns, inErrs, inWarns := counts(); errs != 1 || warns != 1 || inErrs != 1 || inWarns != 1 {
		t.Fatalf("before approval: %d errors, %d warnings; listed %d and %d", errs, warns, inErrs, inWarns)
	}

	// approved as they are: the warning is settled, the error is not
	d.SetTranslation(warned, "russian", "Ты уверен?  ", "approved", ann, SourceEdit)
	d.SetTranslation(broken, "russian", "Ты {b}уверена?", "approved", ann, SourceEdit)
	if errs, warns, inErrs, inWarns := counts(); errs != 1 || warns != 0 || inErrs != 1 || inWarns != 0 {
		t.Errorf("after approval: %d errors, %d warnings; listed %d and %d", errs, warns, inErrs, inWarns)
	}
	// the verdict itself is kept: taking the approval back brings the warning back
	d.SetTranslation(warned, "russian", "Ты уверен?  ", "translated", ann, SourceEdit)
	if _, warns, _, inWarns := counts(); warns != 1 || inWarns != 1 {
		t.Errorf("after the approval was taken back: %d warnings, %d listed", warns, inWarns)
	}
}
