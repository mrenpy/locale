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
