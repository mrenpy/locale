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
	// Three live strings: two share "Yes.", one is unique.
	// Also add an obsolete string with the unique text and a duplicate in another
	// project to verify both are ignored.
	_, err = d.ImportEntries(pid, []rpy.Entry{
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "d_1", Source: "Yes.", SourceRef: "game/a.rpy:10", Target: "Да.", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "d_2", Source: "Unique line.", SourceRef: "game/a.rpy:20", Target: "Уникальная.", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "d_3", Source: "Yes.", SourceRef: "game/b.rpy:15", Target: "Ага.", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "d_4", Source: "Unique line.", SourceRef: "game/b.rpy:30", Target: "Старая.", HasTarget: true},
	}, false, uid)
	if err != nil {
		t.Fatal(err)
	}
	all, _, err := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 50)
	if err != nil || len(all) != 4 {
		t.Fatalf("ListStrings: len=%d err=%v", len(all), err)
	}
	// Mark d_4 obsolete so "Unique line." appears only once among live strings.
	for _, r := range all {
		if r.RenpyID == "d_4" {
			if err := d.SetObsolete(r.ID, true); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Another project sharing "Unique line." must not make it a duplicate in pid.
	pid2, _ := d.CreateProject("Other")
	_ = d.EnsureLanguage(pid2, "russian", "russian")
	_, _ = d.ImportEntries(pid2, []rpy.Entry{
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "o_1", Source: "Unique line.", SourceRef: "game/a.rpy:10"},
	}, false, uid)

	rows, total, err := d.ListStrings(pid, Filter{Lang: "russian", Status: StatusDuplicates}, 1, 50)
	if err != nil {
		t.Fatalf("ListStrings duplicates: %v", err)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("duplicates: total=%d len=%d, want 2", total, len(rows))
	}
	if rows[0].RenpyID != "d_1" || rows[1].RenpyID != "d_3" {
		t.Errorf("duplicates returned %q and %q, want d_1 and d_3", rows[0].RenpyID, rows[1].RenpyID)
	}

	// DuplicateCount matches across the whole project and when narrowed to one file.
	if n, err := d.DuplicateCount(pid, ""); err != nil || n != 2 {
		t.Errorf("DuplicateCount(all) = (%d, %v), want (2, nil)", n, err)
	}
	if n, err := d.DuplicateCount(pid, "a.rpy"); err != nil || n != 1 {
		t.Errorf("DuplicateCount(a.rpy) = (%d, %v), want (1, nil)", n, err)
	}
	if n, err := d.DuplicateCount(pid2, ""); err != nil || n != 0 {
		t.Errorf("DuplicateCount(other) = (%d, %v), want (0, nil)", n, err)
	}
}

func TestDuplicateOccurrences(t *testing.T) {
	d := open(t)
	uid, _ := d.CreateUser("ann", "hash", "admin")
	pid, _ := d.CreateProject("Game")
	_ = d.EnsureLanguage(pid, "russian", "russian")
	_ = d.EnsureLanguage(pid, "french", "french")

	_, err := d.ImportEntries(pid, []rpy.Entry{
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "y_1", Source: "Yes.", SourceRef: "game/a.rpy:10", Target: "Да.", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "y_2", Source: "Yes.", SourceRef: "game/b.rpy:20", Target: "Ага.", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "y_3", Source: "Yes.", SourceRef: "game/c.rpy:30"},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "y_obs", Source: "Yes.", SourceRef: "game/d.rpy:40", Target: "Устаревшая.", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "other", Source: "No.", SourceRef: "game/a.rpy:50", Target: "Нет.", HasTarget: true},
	}, false, uid)
	if err != nil {
		t.Fatal(err)
	}
	rows, _, err := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 50)
	if err != nil || len(rows) != 5 {
		t.Fatalf("ListStrings: len=%d err=%v", len(rows), err)
	}
	var y1, y2, y3, yObs StringRow
	for _, r := range rows {
		switch r.RenpyID {
		case "y_1":
			y1 = r
		case "y_2":
			y2 = r
		case "y_3":
			y3 = r
		case "y_obs":
			yObs = r
		}
	}
	if err := d.SetObsolete(yObs.ID, true); err != nil {
		t.Fatal(err)
	}
	// Add a French translation on y_2 to ensure russian query does not duplicate or mix languages.
	if err := d.SetTranslation(y2.ID, "french", "Oui.", "translated", uid, SourceEdit); err != nil {
		t.Fatal(err)
	}

	occ, err := d.DuplicateOccurrences(pid, "russian", "Yes.", y1.ID)
	if err != nil {
		t.Fatalf("DuplicateOccurrences: %v", err)
	}
	if len(occ) != 2 {
		t.Fatalf("len(occ) = %d, want 2 (y_2 and y_3, excluding y_1 and obsolete y_obs)", len(occ))
	}
	if occ[0].ID != y2.ID || occ[0].Text != "Ага." || occ[0].RefFile != "b.rpy" || occ[0].RefLine != 20 {
		t.Errorf("occ[0] = %+v, want y_2 with russian text 'Ага.'", occ[0])
	}
	if occ[1].ID != y3.ID || occ[1].Text != "" || occ[1].RefFile != "c.rpy" || occ[1].RefLine != 30 {
		t.Errorf("occ[1] = %+v, want y_3 untranslated", occ[1])
	}

	// Unique string returns empty slice.
	none, err := d.DuplicateOccurrences(pid, "russian", "No.", 0)
	if err != nil || len(none) != 1 {
		t.Fatalf("DuplicateOccurrences without exclude: len=%d err=%v", len(none), err)
	}
	none, err = d.DuplicateOccurrences(pid, "russian", "No.", none[0].ID)
	if err != nil || len(none) != 0 {
		t.Errorf("DuplicateOccurrences on unique string = (%d, %v), want (0, nil)", len(none), err)
	}
}
