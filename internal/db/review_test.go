package db

import (
	"testing"

	"locale/internal/rpy"
)

func TestReviewFindingLifecycle(t *testing.T) {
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
	_, err = d.ImportEntries(pid, []rpy.Entry{
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "s_1", Source: "Hello", Speaker: "e", SourceRef: "game/script.rpy:10", Target: "Привет", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "s_2", Source: "Bye", Speaker: "e", SourceRef: "game/other.rpy:10", Target: "Пока", HasTarget: true},
	}, false, uid)
	if err != nil {
		t.Fatal(err)
	}
	rows, _, err := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 50)
	if err != nil || len(rows) != 2 {
		t.Fatalf("ListStrings: %d, %v", len(rows), err)
	}
	s1, s2 := rows[0], rows[1]

	runAID, err := d.CreateRun(LLMRun{ProjectID: pid, Language: "russian", Kind: RunKindReviewA, CreatedBy: uid})
	if err != nil {
		t.Fatal(err)
	}
	runBID, err := d.CreateRun(LLMRun{ProjectID: pid, Language: "russian", Kind: RunKindReviewB, CreatedBy: uid})
	if err != nil {
		t.Fatal(err)
	}

	mark1 := TextMark(s1.Text)
	f1ID, err := d.CreateFinding(Finding{
		ProjectID:       pid,
		StringID:        s1.ID,
		Language:        "russian",
		RunAID:          runAID,
		Scope:           RunScopeProject,
		Category:        "non_idiomatic",
		Reason:          "Sounds translated literally.",
		TranslationMark: mark1,
		WasApproved:     false,
	})
	if err != nil {
		t.Fatalf("CreateFinding: %v", err)
	}
	got, err := d.Finding(f1ID)
	if err != nil {
		t.Fatalf("Finding: %v", err)
	}
	if got.State != FindingOpen || got.TranslationMark != mark1 || got.RunAID != runAID {
		t.Fatalf("created finding: %+v", got)
	}

	// Phase B updates open finding to suggested.
	updated, err := d.UpdateFindingB(f1ID, "Здравствуй", "More natural.", "register_mismatch", FindingSuggested, runBID)
	if err != nil || !updated {
		t.Fatalf("UpdateFindingB: updated=%v err=%v", updated, err)
	}
	got, _ = d.Finding(f1ID)
	if got.State != FindingSuggested || got.Suggestion != "Здравствуй" || got.Rationale != "More natural." || got.Category != "register_mismatch" || got.RunBID != runBID {
		t.Fatalf("after UpdateFindingB: %+v", got)
	}

	// Filter{Status: StatusReview} lists s1 and LiveFindingsCount == 1.
	revRows, revTotal, err := d.ListStrings(pid, Filter{Lang: "russian", Status: StatusReview}, 1, 50)
	if err != nil || revTotal != 1 || len(revRows) != 1 || revRows[0].ID != s1.ID {
		t.Fatalf("StatusReview filter: total=%d rows=%+v err=%v", revTotal, revRows, err)
	}
	if cnt, err := d.LiveFindingsCount(pid, "russian"); err != nil || cnt != 1 {
		t.Fatalf("LiveFindingsCount: %d, %v", cnt, err)
	}
	fmap, err := d.FindingsForStrings(pid, "russian", []int64{s1.ID, s2.ID})
	if err != nil || len(fmap) != 1 || fmap[s1.ID].ID != f1ID {
		t.Fatalf("FindingsForStrings: %+v, %v", fmap, err)
	}

	// Human resolves finding to accepted.
	if err := d.ResolveFinding(f1ID, FindingAccepted, uid); err != nil {
		t.Fatalf("ResolveFinding: %v", err)
	}
	got, _ = d.Finding(f1ID)
	if got.State != FindingAccepted || got.ResolvedBy != uid || got.ResolvedAt == "" {
		t.Fatalf("after ResolveFinding: %+v", got)
	}
	// A late UpdateFindingB must NOT overwrite an already-resolved finding.
	if updated, err := d.UpdateFindingB(f1ID, "Late", "Late", "", FindingSuggested, runBID); err != nil || updated {
		t.Fatalf("UpdateFindingB on resolved finding: updated=%v err=%v", updated, err)
	}
	got, _ = d.Finding(f1ID)
	if got.State != FindingAccepted || got.Suggestion != "Здравствуй" {
		t.Fatalf("resolved finding was mutated: %+v", got)
	}
	if cnt, _ := d.LiveFindingsCount(pid, "russian"); cnt != 0 {
		t.Errorf("LiveFindingsCount after accept = %d, want 0", cnt)
	}
}

func TestSupersedeOpenAndScope(t *testing.T) {
	d := open(t)
	uid, _ := d.CreateUser("ann", "hash", "admin")
	pid, _ := d.CreateProject("Game")
	_ = d.EnsureLanguage(pid, "russian", "russian")
	_, err := d.ImportEntries(pid, []rpy.Entry{
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "a_1", Source: "A1", SourceRef: "game/a.rpy:10", Target: "А1", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "a_2", Source: "A2", SourceRef: "game/a.rpy:20", Target: "А2", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "b_1", Source: "B1", SourceRef: "game/b.rpy:10", Target: "Б1", HasTarget: true},
	}, false, uid)
	if err != nil {
		t.Fatal(err)
	}
	rows, _, _ := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 50)
	// rows are in script order: a_1 (a.rpy), a_2 (a.rpy), b_1 (b.rpy)
	fOpenA, _ := d.CreateFinding(Finding{ProjectID: pid, StringID: rows[0].ID, Language: "russian", Category: "grammar", State: FindingOpen, TranslationMark: TextMark(rows[0].Text)})
	fAccA, _ := d.CreateFinding(Finding{ProjectID: pid, StringID: rows[1].ID, Language: "russian", Category: "grammar", State: FindingOpen, TranslationMark: TextMark(rows[1].Text)})
	_ = d.ResolveFinding(fAccA, FindingAccepted, uid)
	fOpenB, _ := d.CreateFinding(Finding{ProjectID: pid, StringID: rows[2].ID, Language: "russian", Category: "grammar", State: FindingOpen, TranslationMark: TextMark(rows[2].Text)})

	// File-scoped supersede on a.rpy touches fOpenA only, leaving fAccA (accepted) and fOpenB (b.rpy) intact.
	n, err := d.SupersedeOpen(pid, "russian", RunScopeFile, "a.rpy")
	if err != nil || n != 1 {
		t.Fatalf("SupersedeOpen file: n=%d err=%v", n, err)
	}
	if f, _ := d.Finding(fOpenA); f.State != FindingSuperseded {
		t.Errorf("fOpenA state = %q, want superseded", f.State)
	}
	if f, _ := d.Finding(fAccA); f.State != FindingAccepted {
		t.Errorf("fAccA state = %q, want accepted", f.State)
	}
	if f, _ := d.Finding(fOpenB); f.State != FindingOpen {
		t.Errorf("fOpenB state = %q, want open", f.State)
	}

	// MarkOutdated moves open/suggested to outdated, and project-scoped supersede clears it.
	if err := d.MarkOutdated(fOpenB); err != nil {
		t.Fatal(err)
	}
	if f, _ := d.Finding(fOpenB); f.State != FindingOutdated {
		t.Errorf("fOpenB state = %q, want outdated", f.State)
	}
	n, err = d.SupersedeOpen(pid, "russian", RunScopeProject, "")
	if err != nil || n != 1 {
		t.Fatalf("SupersedeOpen project: n=%d err=%v", n, err)
	}
	if f, _ := d.Finding(fOpenB); f.State != FindingSuperseded {
		t.Errorf("fOpenB after project supersede = %q, want superseded", f.State)
	}
	if f, _ := d.Finding(fAccA); f.State != FindingAccepted {
		t.Errorf("fAccA after project supersede = %q, want accepted", f.State)
	}
}

func TestNextAndPrevFindingStringID(t *testing.T) {
	d := open(t)
	uid, _ := d.CreateUser("ann", "hash", "admin")
	pid, _ := d.CreateProject("Game")
	_ = d.EnsureLanguage(pid, "russian", "russian")
	_ = d.EnsureLanguage(pid, "french", "french")
	// Import deliberately out of script order so s.num differs from
	// (ref_rank, ref_file, ref_line, id):
	//   Num 1: game/z.rpy:10            (rank 0) -> 3rd live in script order
	//   Num 2: renpy/common/00gui.rpy:5 (rank 1) -> 4th live in script order
	//   Num 3: game/b.rpy:10            (rank 0) -> no russian finding (french only)
	//   Num 4: game/b.rpy:20            (rank 0) -> accepted finding (closed)
	//   Num 5: game/b.rpy:30            (rank 0) -> obsolete string with open finding
	//   Num 6: game/a.rpy:20            (rank 0) -> 2nd live in script order
	//   Num 7: game/a.rpy:10            (rank 0) -> 1st live in script order
	_, err := d.ImportEntries(pid, []rpy.Entry{
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "z_1", Source: "Z1", SourceRef: "game/z.rpy:10", Target: "З1", HasTarget: true},
		{Kind: rpy.KindStrings, Lang: "russian", RenpyID: "", Source: "Engine", SourceRef: "renpy/common/00gui.rpy:5", Target: "Движок", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "b_1", Source: "B1", SourceRef: "game/b.rpy:10", Target: "Б1", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "b_2", Source: "B2", SourceRef: "game/b.rpy:20", Target: "Б2", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "b_3", Source: "B3", SourceRef: "game/b.rpy:30", Target: "Б3", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "a_2", Source: "A2", SourceRef: "game/a.rpy:20", Target: "А2", HasTarget: true},
		{Kind: rpy.KindDialog, Lang: "russian", RenpyID: "a_1", Source: "A1", SourceRef: "game/a.rpy:10", Target: "А1", HasTarget: true},
	}, false, uid)
	if err != nil {
		t.Fatal(err)
	}
	// ListStrings returns script order:
	//   rows[0]: a.rpy:10 (Num 7)
	//   rows[1]: a.rpy:20 (Num 6)
	//   rows[2]: b.rpy:10 (Num 3)
	//   rows[3]: b.rpy:20 (Num 4)
	//   rows[4]: b.rpy:30 (Num 5)
	//   rows[5]: z.rpy:10 (Num 1)
	//   rows[6]: renpy/common/00gui.rpy:5 (Num 2)
	rows, _, err := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 50)
	if err != nil || len(rows) != 7 {
		t.Fatalf("ListStrings: len=%d err=%v", len(rows), err)
	}
	a1, a2, b1, b2, b3, z1, eng := rows[0], rows[1], rows[2], rows[3], rows[4], rows[5], rows[6]
	if a1.Num <= z1.Num {
		t.Fatalf("expected a.rpy:10 Num (%d) > z.rpy:10 Num (%d) for out-of-order test", a1.Num, z1.Num)
	}

	_, _ = d.CreateFinding(Finding{ProjectID: pid, StringID: a1.ID, Language: "russian", State: FindingSuggested, TranslationMark: TextMark(a1.Text)})
	_, _ = d.CreateFinding(Finding{ProjectID: pid, StringID: a2.ID, Language: "russian", State: FindingOpen, TranslationMark: TextMark(a2.Text)})
	_, _ = d.CreateFinding(Finding{ProjectID: pid, StringID: b1.ID, Language: "french", State: FindingOpen, TranslationMark: ""})
	fClosed, _ := d.CreateFinding(Finding{ProjectID: pid, StringID: b2.ID, Language: "russian", State: FindingSuggested, TranslationMark: TextMark(b2.Text)})
	_ = d.ResolveFinding(fClosed, FindingAccepted, uid)
	_, _ = d.CreateFinding(Finding{ProjectID: pid, StringID: b3.ID, Language: "russian", State: FindingOpen, TranslationMark: TextMark(b3.Text)})
	_ = d.SetObsolete(b3.ID, true)
	_, _ = d.CreateFinding(Finding{ProjectID: pid, StringID: z1.ID, Language: "russian", State: FindingOutdated, TranslationMark: TextMark(z1.Text)})
	_, _ = d.CreateFinding(Finding{ProjectID: pid, StringID: eng.ID, Language: "russian", State: FindingOpen, TranslationMark: TextMark(eng.Text)})

	// Expected live sequence in script order: a1 -> a2 -> z1 -> eng.
	for _, tc := range []struct {
		afterID int64
		want    int
	}{
		{0, a1.Num},
		{a1.ID, a2.Num},
		{a2.ID, z1.Num}, // skips b1 (french), b2 (accepted), b3 (obsolete); z1.Num < a2.Num!
		{z1.ID, eng.Num},
		{eng.ID, 0},
	} {
		got, err := d.NextFindingStringID(pid, "russian", tc.afterID)
		if err != nil || got != tc.want {
			t.Errorf("NextFindingStringID(afterID=%d) = (%d, %v), want (%d, nil)", tc.afterID, got, err, tc.want)
		}
	}

	for _, tc := range []struct {
		beforeID int64
		want     int
	}{
		{0, 0},
		{eng.ID, z1.Num},
		{z1.ID, a2.Num},
		{a2.ID, a1.Num},
		{a1.ID, 0},
	} {
		got, err := d.PrevFindingStringID(pid, "russian", tc.beforeID)
		if err != nil || got != tc.want {
			t.Errorf("PrevFindingStringID(beforeID=%d) = (%d, %v), want (%d, nil)", tc.beforeID, got, err, tc.want)
		}
	}

	// Verify exact agreement with Navigate(row, Filter{Status: StatusReview}) on every live string.
	rf := Filter{Lang: "russian", Status: StatusReview}
	for _, r := range []StringRow{a1, a2, b1, z1, eng} {
		s := r.String
		nav, err := d.Navigate(&s, rf)
		if err != nil {
			t.Fatalf("Navigate(%d): %v", s.Num, err)
		}
		gotNext, err := d.NextFindingStringID(pid, "russian", s.ID)
		if err != nil || gotNext != nav.Next {
			t.Errorf("string num=%d: NextFindingStringID=%d (err=%v), Navigate.Next=%d", s.Num, gotNext, err, nav.Next)
		}
		gotPrev, err := d.PrevFindingStringID(pid, "russian", s.ID)
		if err != nil || gotPrev != nav.Prev {
			t.Errorf("string num=%d: PrevFindingStringID=%d (err=%v), Navigate.Prev=%d", s.Num, gotPrev, err, nav.Prev)
		}
	}
}
