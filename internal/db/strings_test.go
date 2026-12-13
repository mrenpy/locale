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

func TestListDuplicateGroupsMergeAndIgnore(t *testing.T) {
	d := open(t)
	uid, _ := d.CreateUser("ann", "hash", "admin")
	pid, _ := d.CreateProject("Game")
	_ = d.EnsureLanguage(pid, "russian", "russian")

	_, err := d.ImportEntries(pid, []rpy.Entry{
		// Group 1 ("Yes"): 2x "Да", 1x "Ага"
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "y1", Source: "Yes", SourceRef: "game/a.rpy:10", Target: "Да", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "y2", Source: "Yes", SourceRef: "game/a.rpy:20", Target: "Ага", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "y3", Source: "Yes", SourceRef: "game/b.rpy:30", Target: "Да", HasTarget: true},
		// Group 2 ("Right"): 1x "Верно", 1x "Направо"
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "r1", Source: "Right", SourceRef: "game/b.rpy:40", Target: "Верно", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "r2", Source: "Right", SourceRef: "game/c.rpy:50", Target: "Направо", HasTarget: true},
		// Non-divergent group ("Same"): 2x "Одинаково" (must not appear)
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "s1", Source: "Same", SourceRef: "game/a.rpy:60", Target: "Одинаково", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "s2", Source: "Same", SourceRef: "game/b.rpy:60", Target: "Одинаково", HasTarget: true},
	}, false, uid)
	if err != nil {
		t.Fatal(err)
	}

	if n, err := d.DuplicateGroupCount(pid, "russian", ""); err != nil || n != 2 {
		t.Fatalf("DuplicateGroupCount(all) = (%d, %v), want (2, nil)", n, err)
	}
	if n, err := d.DuplicateGroupCount(pid, "russian", "c.rpy"); err != nil || n != 1 {
		t.Fatalf("DuplicateGroupCount(c.rpy) = (%d, %v), want (1, nil)", n, err)
	}

	groups, err := d.ListDuplicateGroups(pid, "russian")
	if err != nil || len(groups) != 2 {
		t.Fatalf("ListDuplicateGroups: len=%d err=%v", len(groups), err)
	}
	if groups[0].SourceText != "Yes" || groups[1].SourceText != "Right" {
		t.Fatalf("group order = [%q, %q], want [Yes, Right]", groups[0].SourceText, groups[1].SourceText)
	}
	// Group "Yes": more frequent variant ("Да", 2) comes before ("Ага", 1).
	if len(groups[0].Variants) != 2 || groups[0].Variants[0].Text != "Да" || len(groups[0].Variants[0].StringIDs) != 2 {
		t.Fatalf("Yes variants = %+v, want [Да(2), Ага(1)]", groups[0].Variants)
	}
	if groups[0].Variants[0].Refs[0] != "a.rpy:10" || groups[0].Variants[0].Refs[1] != "b.rpy:30" {
		t.Errorf("Yes[0].Refs = %v, want [a.rpy:10 b.rpy:30]", groups[0].Variants[0].Refs)
	}
	if groups[0].Variants[1].Text != "Ага" || len(groups[0].Variants[1].StringIDs) != 1 || groups[0].Variants[1].Refs[0] != "a.rpy:20" {
		t.Errorf("Yes[1] = %+v, want Ага(1) at a.rpy:20", groups[0].Variants[1])
	}

	// Pagination: 1 group per page.
	p1, total, err := d.ListDuplicateGroupsPage(pid, Filter{Lang: "russian"}, 1, 1)
	if err != nil || total != 2 || len(p1) != 1 || p1[0].SourceText != "Yes" {
		t.Fatalf("page 1 = (%+v, total=%d, err=%v)", p1, total, err)
	}
	p2, total, err := d.ListDuplicateGroupsPage(pid, Filter{Lang: "russian"}, 2, 1)
	if err != nil || total != 2 || len(p2) != 1 || p2[0].SourceText != "Right" {
		t.Fatalf("page 2 = (%+v, total=%d, err=%v)", p2, total, err)
	}

	// Search filter narrows groups by source or translation text.
	qGroups, qTotal, err := d.ListDuplicateGroupsPage(pid, Filter{Lang: "russian", Q: "направо"}, 1, 50)
	if err != nil || qTotal != 1 || len(qGroups) != 1 || qGroups[0].SourceText != "Right" {
		t.Fatalf("search Q='направо' = (%+v, total=%d, err=%v)", qGroups, qTotal, err)
	}

	// Merge "Yes" -> "Да": only y2 ("Ага") should be updated (1 string).
	y2ID := groups[0].Variants[1].StringIDs[0]
	y1ID := groups[0].Variants[0].StringIDs[0]
	histBefore, _ := d.History(y1ID, "russian", 10)
	updated, err := d.MergeDuplicates(pid, "russian", "Yes", "Да", uid)
	if err != nil || updated != 1 {
		t.Fatalf("MergeDuplicates(Yes -> Да) = (%d, %v), want (1, nil)", updated, err)
	}
	trY2, _ := d.TranslationFor(y2ID, "russian")
	if trY2.Text != "Да" || trY2.Status != "translated" || trY2.Machine {
		t.Errorf("y2 after merge = %+v", trY2)
	}
	histY2, _ := d.History(y2ID, "russian", 5)
	if len(histY2) == 0 || histY2[0].Text != "Да" || histY2[0].Source != SourceEdit {
		t.Errorf("y2 history after merge = %+v", histY2)
	}
	histY1After, _ := d.History(y1ID, "russian", 10)
	if len(histY1After) != len(histBefore) {
		t.Errorf("already matching string y1 history grew from %d to %d", len(histBefore), len(histY1After))
	}

	// Ignore "Right": disappears from groups, counts, Filter.from, and DuplicateOccurrences.
	if err := d.IgnoreDuplicate(pid, "Right"); err != nil {
		t.Fatalf("IgnoreDuplicate: %v", err)
	}
	if n, err := d.DuplicateGroupCount(pid, "russian", ""); err != nil || n != 0 {
		t.Errorf("DuplicateGroupCount after merge+ignore = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := d.DuplicateCount(pid, "russian", ""); err != nil || n != 0 {
		t.Errorf("DuplicateCount after merge+ignore = (%d, %v), want (0, nil)", n, err)
	}
	r1ID := groups[1].Variants[0].StringIDs[0]
	if occ, err := d.DuplicateOccurrences(pid, "russian", "Right", r1ID, "Верно"); err != nil || len(occ) != 0 {
		t.Errorf("DuplicateOccurrences on ignored duplicate = (%d, %v), want (0, nil)", len(occ), err)
	}
	// Translations of "Right" remain untouched.
	trR1, _ := d.TranslationFor(r1ID, "russian")
	if trR1.Text != "Верно" {
		t.Errorf("ignored duplicate translation altered: %q", trR1.Text)
	}
}
