package web

import (
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"

	"locale/internal/db"
)

func TestAcceptFindingTextMarkMismatchMarksOutdated(t *testing.T) {
	a := newApp(t, &reviewMock{})
	rows, _, _ := a.db.ListStrings(1, db.Filter{Lang: "russian"}, 1, 50)
	row := rows[0]
	if err := a.db.SetTranslation(row.ID, "russian", "Первая версия", "translated", 1, db.SourceEdit); err != nil {
		t.Fatal(err)
	}
	fid, err := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: row.ID, Language: "russian",
		Category: "non_idiomatic", Reason: "Awkward.", State: db.FindingSuggested,
		TranslationMark: db.TextMark("Первая версия"),
		Suggestion:      "Предложение модели", Rationale: "Better.",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Translator edits the string before accepting the suggestion.
	if err := a.db.SetTranslation(row.ID, "russian", "Ручная правка", "translated", 1, db.SourceEdit); err != nil {
		t.Fatal(err)
	}

	// Editor page lazily flags the finding as outdated.
	page := a.get(fmt.Sprintf("/Game/russian/%d", row.Num))
	if !strings.Contains(page, "предложение устарело") {
		t.Errorf("editor should show outdated notice when TextMark changed")
	}

	// POST accept marks outdated and leaves the manual edit untouched.
	flash := flashOf(a.post(fmt.Sprintf("/Game/russian/review/%d/accept", fid), nil))
	if !strings.Contains(flash, "устарело") {
		t.Errorf("accept flash = %q, want outdated message", flash)
	}
	tr, _ := a.db.TranslationFor(row.ID, "russian")
	if tr.Text != "Ручная правка" {
		t.Errorf("translation was overwritten: %q", tr.Text)
	}
	f, _ := a.db.Finding(fid)
	if f.State != db.FindingOutdated {
		t.Errorf("finding state = %q, want outdated", f.State)
	}
}

func TestAcceptFindingQAErrorRefused(t *testing.T) {
	a := newApp(t, &reviewMock{})
	rows, _, _ := a.db.ListStrings(1, db.Filter{Lang: "russian"}, 1, 50)
	row := rows[0]
	if err := a.db.SetTranslation(row.ID, "russian", "Хороший перевод", "translated", 1, db.SourceEdit); err != nil {
		t.Fatal(err)
	}
	// Directly insert a finding whose suggestion breaks Ren'Py markup (unknown variable).
	fid, err := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: row.ID, Language: "russian",
		Category: "grammar", Reason: "Broken.", State: db.FindingSuggested,
		TranslationMark: db.TextMark("Хороший перевод"),
		Suggestion:      "Сломано [nonexistent_var]", Rationale: "Corrupted.",
	})
	if err != nil {
		t.Fatal(err)
	}

	flash := flashOf(a.post(fmt.Sprintf("/Game/russian/review/%d/accept", fid), nil))
	if !strings.Contains(flash, "ломает разметку") {
		t.Errorf("qa=Error accept flash = %q, want markup error refusal", flash)
	}
	tr, _ := a.db.TranslationFor(row.ID, "russian")
	if tr.Text != "Хороший перевод" {
		t.Errorf("translation changed despite qa=Error: %q", tr.Text)
	}
	f, _ := a.db.Finding(fid)
	if f.State != db.FindingSuggested {
		t.Errorf("finding state = %q, want suggested", f.State)
	}
}

func TestAcceptFindingTranslatedAndApprovedAndHistoryAndPermissions(t *testing.T) {
	a := newApp(t, &reviewMock{})
	bob := a.translator() // non-admin project member
	// Outsider: translator who is NOT a member of project 1.
	jar, _ := cookiejar.New(nil)
	outsider := &http.Client{Jar: jar}
	resp, err := outsider.PostForm(a.url+"/register", url.Values{"username": {"eve"}, "password": {"test-pass"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	eveUser, err := a.db.UserByName("eve")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.db.SetUserRole(eveUser.ID, "translator"); err != nil {
		t.Fatal(err)
	}

	rows, _, _ := a.db.ListStrings(1, db.Filter{Lang: "russian"}, 1, 50)
	if len(rows) < 3 {
		t.Fatalf("expected at least 3 strings, got %d", len(rows))
	}
	r1, r2, r3 := rows[0], rows[1], rows[2]

	// Prepare r1 (approved, will be accepted WITHOUT approve=1 -> drops to translated)
	// and r2 (approved, will be accepted WITH approve=1 -> stays approved)
	// and r3 (open finding, dismissed).
	_ = a.db.SetTranslation(r1.ID, "russian", "Старый 1", "approved", 1, db.SourceEdit)
	_ = a.db.SetTranslation(r2.ID, "russian", "Старый 2", "approved", 1, db.SourceEdit)
	_ = a.db.SetTranslation(r3.ID, "russian", "Старый 3", "translated", 1, db.SourceEdit)

	f1, _ := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: r1.ID, Language: "russian",
		Category: "non_idiomatic", Reason: "R1", State: db.FindingSuggested,
		TranslationMark: db.TextMark("Старый 1"), WasApproved: true,
		Suggestion: "Новый 1", Rationale: "Better 1",
	})
	f2, _ := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: r2.ID, Language: "russian",
		Category: "grammar", Reason: "R2", State: db.FindingSuggested,
		TranslationMark: db.TextMark("Старый 2"), WasApproved: true,
		Suggestion: "Новый 2", Rationale: "Better 2",
	})
	f3, _ := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: r3.ID, Language: "russian",
		Category: "ambiguity", Reason: "R3", State: db.FindingOpen,
		TranslationMark: db.TextMark("Старый 3"),
	})

	// Outsider gets 404 (project isolation).
	if code, _, _ := a.fetch(outsider, "POST", fmt.Sprintf("/Game/russian/review/%d/accept", f1), nil); code != http.StatusNotFound {
		t.Errorf("outsider accept: HTTP %d, want 404", code)
	}

	// Non-admin project member (bob) accepts f1 without approve=1 -> status translated, source=review, machine=false.
	code, _, _ := a.fetch(bob, "POST", fmt.Sprintf("/Game/russian/review/%d/accept", f1), nil)
	if code != http.StatusSeeOther {
		t.Fatalf("translator accept f1: HTTP %d", code)
	}
	tr1, _ := a.db.TranslationFor(r1.ID, "russian")
	if tr1.Text != "Новый 1" || tr1.Status != "translated" || tr1.Machine {
		t.Errorf("tr1 after accept without approve: %+v", tr1)
	}
	hist1, _ := a.db.History(r1.ID, "russian", 5)
	if len(hist1) == 0 || hist1[0].Source != db.SourceReview || hist1[0].Status != "translated" || hist1[0].User != "bob" {
		t.Errorf("hist1 = %+v, want source=review status=translated user=bob", hist1)
	}
	if got, _ := a.db.Finding(f1); got.State != db.FindingAccepted {
		t.Errorf("f1 state = %q, want accepted", got.State)
	}

	// Editor page shows "проверка модели" in history for source=review.
	editPage := a.get(fmt.Sprintf("/Game/russian/%d", r1.Num))
	if !strings.Contains(editPage, "проверка модели") {
		t.Errorf("editor history missing 'проверка модели' label")
	}

	// Non-admin project member accepts f2 WITH approve=1 -> status approved, source=review.
	code, _, _ = a.fetch(bob, "POST", fmt.Sprintf("/Game/russian/review/%d/accept?approve=1", f2), nil)
	if code != http.StatusSeeOther {
		t.Fatalf("translator accept+approve f2: HTTP %d", code)
	}
	tr2, _ := a.db.TranslationFor(r2.ID, "russian")
	if tr2.Text != "Новый 2" || tr2.Status != "approved" || tr2.Machine {
		t.Errorf("tr2 after accept+approve: %+v", tr2)
	}
	hist2, _ := a.db.History(r2.ID, "russian", 5)
	if len(hist2) == 0 || hist2[0].Source != db.SourceReview || hist2[0].Status != "approved" {
		t.Errorf("hist2 = %+v, want source=review status=approved", hist2)
	}

	// Dismiss open finding f3 -> rejected, translation untouched.
	code, _, _ = a.fetch(bob, "POST", fmt.Sprintf("/Game/russian/review/%d/dismiss", f3), nil)
	if code != http.StatusSeeOther {
		t.Fatalf("translator dismiss f3: HTTP %d", code)
	}
	if tr3, _ := a.db.TranslationFor(r3.ID, "russian"); tr3.Text != "Старый 3" {
		t.Errorf("tr3 changed on dismiss: %q", tr3.Text)
	}
	if got, _ := a.db.Finding(f3); got.State != db.FindingRejected {
		t.Errorf("f3 state = %q, want rejected", got.State)
	}

	// Reject a suggested finding -> rejected without altering translation.
	f4, _ := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: r3.ID, Language: "russian",
		Category: "continuity", Reason: "R4", State: db.FindingSuggested,
		TranslationMark: db.TextMark("Старый 3"),
		Suggestion:      "Отклонённый вариант", Rationale: "Rationale",
	})
	code, _, _ = a.fetch(bob, "POST", fmt.Sprintf("/Game/russian/review/%d/reject", f4), nil)
	if code != http.StatusSeeOther {
		t.Fatalf("translator reject f4: HTTP %d", code)
	}
	if tr3, _ := a.db.TranslationFor(r3.ID, "russian"); tr3.Text != "Старый 3" {
		t.Errorf("tr3 changed on reject: %q", tr3.Text)
	}
	if got, _ := a.db.Finding(f4); got.State != db.FindingRejected {
		t.Errorf("f4 state = %q, want rejected", got.State)
	}
}
