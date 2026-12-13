package db

import (
	"testing"

	"locale/internal/rpy"
)

func TestFilterDuplicates(t *testing.T) {
	d := open(t)
	uid, err := d.CreateUser("ann", "hash", "admin")
	if err != nil {
		t.Fatal(err)
	}
	pid, err := d.CreateProject("Game")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.EnsureLanguage(pid, "russian", "russian"); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsureLanguage(pid, "french", "french"); err != nil {
		t.Fatal(err)
	}

	// Build four cases:
	// 1. "Yes" translated consistently as "Да" / "Да" -> MUST NOT show up.
	// 2. "No" translated inconsistently as "Нет" / "Неа" -> MUST show up (2 rows).
	// 3. "Empty" untranslated in both occurrences ("", "") -> MUST NOT show up.
	// 4. "Obs" translated "Раз" (live) and "Два" (obsolete) -> MUST NOT show up.
	// 5. "Unique" -> MUST NOT show up.
	_, err = d.ImportEntries(pid, []rpy.Entry{
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "yes_1", Source: "Yes", SourceRef: "game/a.rpy:10", Target: "Да", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "yes_2", Source: "Yes", SourceRef: "game/b.rpy:10", Target: "Да", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "no_1", Source: "No", SourceRef: "game/a.rpy:20", Target: "Нет", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "no_2", Source: "No", SourceRef: "game/b.rpy:20", Target: "Неа", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "emp_1", Source: "Empty", SourceRef: "game/a.rpy:30"},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "emp_2", Source: "Empty", SourceRef: "game/b.rpy:30"},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "obs_1", Source: "Obs", SourceRef: "game/a.rpy:40", Target: "Раз", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "obs_2", Source: "Obs", SourceRef: "game/b.rpy:40", Target: "Два", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "uniq", Source: "Unique", SourceRef: "game/a.rpy:50", Target: "Одна", HasTarget: true},
	}, false, uid)
	if err != nil {
		t.Fatal(err)
	}
	all, _, err := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 50)
	if err != nil || len(all) != 9 {
		t.Fatalf("ListStrings: len=%d err=%v", len(all), err)
	}
	var yes1, yes2 StringRow
	for _, r := range all {
		switch r.RenpyID {
		case "obs_2":
			if err := d.SetObsolete(r.ID, true); err != nil {
				t.Fatal(err)
			}
		case "yes_1":
			yes1 = r
		case "yes_2":
			yes2 = r
		}
	}
	// Make "Yes" diverge in french only: russian must still hide it, french must show it.
	if err := d.SetTranslation(yes1.ID, "french", "Oui", "translated", uid, SourceEdit); err != nil {
		t.Fatal(err)
	}
	if err := d.SetTranslation(yes2.ID, "french", "Ouais", "translated", uid, SourceEdit); err != nil {
		t.Fatal(err)
	}

	// Russian: only no_1 ("Нет") and no_2 ("Неа") diverge.
	rows, total, err := d.ListStrings(pid, Filter{Lang: "russian", Status: StatusDuplicates}, 1, 50)
	if err != nil {
		t.Fatalf("ListStrings duplicates (russian): %v", err)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("russian duplicates: total=%d len=%d, want 2", total, len(rows))
	}
	if rows[0].RenpyID != "no_1" || rows[1].RenpyID != "no_2" {
		t.Errorf("russian duplicates = %q, %q, want no_1, no_2", rows[0].RenpyID, rows[1].RenpyID)
	}
	if n, err := d.DuplicateCount(pid, "russian", ""); err != nil || n != 2 {
		t.Errorf("DuplicateCount(russian, all) = (%d, %v), want (2, nil)", n, err)
	}
	if n, err := d.DuplicateCount(pid, "russian", "a.rpy"); err != nil || n != 1 {
		t.Errorf("DuplicateCount(russian, a.rpy) = (%d, %v), want (1, nil)", n, err)
	}

	// French: only yes_1 ("Oui") and yes_2 ("Ouais") diverge.
	frRows, frTotal, err := d.ListStrings(pid, Filter{Lang: "french", Status: StatusDuplicates}, 1, 50)
	if err != nil || frTotal != 2 || len(frRows) != 2 || frRows[0].RenpyID != "yes_1" || frRows[1].RenpyID != "yes_2" {
		t.Errorf("french duplicates: total=%d rows=%+v err=%v", frTotal, frRows, err)
	}
	if n, err := d.DuplicateCount(pid, "french", ""); err != nil || n != 2 {
		t.Errorf("DuplicateCount(french, all) = (%d, %v), want (2, nil)", n, err)
	}

	// Once yes_2 diverges in russian ("Да" vs "Ага"), russian filter includes yes_1 and yes_2 too.
	if err := d.SetTranslation(yes2.ID, "russian", "Ага", "translated", uid, SourceEdit); err != nil {
		t.Fatal(err)
	}
	if n, err := d.DuplicateCount(pid, "russian", ""); err != nil || n != 4 {
		t.Errorf("DuplicateCount after divergence = (%d, %v), want (4, nil)", n, err)
	}
}

func TestDuplicateOccurrences(t *testing.T) {
	d := open(t)
	uid, _ := d.CreateUser("ann", "hash", "admin")
	pid, _ := d.CreateProject("Game")
	_ = d.EnsureLanguage(pid, "russian", "russian")
	_ = d.EnsureLanguage(pid, "french", "french")

	_, err := d.ImportEntries(pid, []rpy.Entry{
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "y_1", Source: "Yes", SourceRef: "game/a.rpy:10", Target: "Да", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "y_same", Source: "Yes", SourceRef: "game/a.rpy:20", Target: "Да", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "y_diff", Source: "Yes", SourceRef: "game/b.rpy:20", Target: "Ага", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "y_empty", Source: "Yes", SourceRef: "game/c.rpy:30"},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "y_obs", Source: "Yes", SourceRef: "game/d.rpy:40", Target: "Устаревшая", HasTarget: true},
	}, false, uid)
	if err != nil {
		t.Fatal(err)
	}
	rows, _, err := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 50)
	if err != nil || len(rows) != 5 {
		t.Fatalf("ListStrings: len=%d err=%v", len(rows), err)
	}
	byID := map[string]StringRow{}
	for _, r := range rows {
		byID[r.RenpyID] = r
	}
	if err := d.SetObsolete(byID["y_obs"].ID, true); err != nil {
		t.Fatal(err)
	}
	// French translation on y_same must not leak into russian query.
	if err := d.SetTranslation(byID["y_same"].ID, "french", "Ouais", "translated", uid, SourceEdit); err != nil {
		t.Fatal(err)
	}

	// From y_1 ("Да"): must skip y_1 (excluded), y_same (same translation "Да"), and y_obs (obsolete);
	// must return only y_diff ("Ага") and y_empty ("").
	occ, err := d.DuplicateOccurrences(pid, "russian", "Yes", byID["y_1"].ID, "Да")
	if err != nil {
		t.Fatalf("DuplicateOccurrences: %v", err)
	}
	if len(occ) != 2 {
		t.Fatalf("len(occ) = %d, want 2 (y_diff and y_empty)", len(occ))
	}
	if occ[0].ID != byID["y_diff"].ID || occ[0].Text != "Ага" {
		t.Errorf("occ[0] = %+v, want y_diff with 'Ага'", occ[0])
	}
	if occ[1].ID != byID["y_empty"].ID || occ[1].Text != "" {
		t.Errorf("occ[1] = %+v, want y_empty untranslated", occ[1])
	}

	// Once y_diff and y_empty are unified to "Да", DuplicateOccurrences returns empty.
	_ = d.SetTranslation(byID["y_diff"].ID, "russian", "Да", "translated", uid, SourceEdit)
	_ = d.SetTranslation(byID["y_empty"].ID, "russian", "Да", "translated", uid, SourceEdit)
	occ, err = d.DuplicateOccurrences(pid, "russian", "Yes", byID["y_1"].ID, "Да")
	if err != nil || len(occ) != 0 {
		t.Errorf("DuplicateOccurrences after unification = (%d, %v), want (0, nil)", len(occ), err)
	}
}
