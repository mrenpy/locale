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

func TestResolveFindingRedirectsToNextFindingOrReviewList(t *testing.T) {
	a := newApp(t, &reviewMock{})
	rows, _, err := a.db.ListStrings(1, db.Filter{Lang: "russian"}, 1, 50)
	if err != nil || len(rows) != 3 {
		t.Fatalf("ListStrings: len=%d err=%v", len(rows), err)
	}
	r1, r2, r3 := rows[0], rows[1], rows[2]
	if r1.Num != 1 || r2.Num != 2 || r3.Num != 3 {
		t.Fatalf("unexpected string nums: %d, %d, %d", r1.Num, r2.Num, r3.Num)
	}
	_ = a.db.SetTranslation(r1.ID, "russian", "Перевод 1", "translated", 1, db.SourceEdit)
	_ = a.db.SetTranslation(r2.ID, "russian", "Перевод 2", "translated", 1, db.SourceEdit)
	_ = a.db.SetTranslation(r3.ID, "russian", "Перевод 3", "translated", 1, db.SourceEdit)

	// Findings on Num=1 and Num=3; Num=2 has no finding.
	f1, err := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: r1.ID, Language: "russian",
		Category: "non_idiomatic", Reason: "R1", State: db.FindingSuggested,
		TranslationMark: db.TextMark("Перевод 1"),
		Suggestion:      "Улучшенный 1", Rationale: "Better 1",
	})
	if err != nil {
		t.Fatal(err)
	}
	f3, err := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: r3.ID, Language: "russian",
		Category: "grammar", Reason: "R3", State: db.FindingSuggested,
		TranslationMark: db.TextMark("Перевод 3"),
		Suggestion:      "Улучшенный 3", Rationale: "Better 3",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Accept finding on Num=1 -> skips Num=2 and redirects straight to Num=3, preserving filter.
	code, loc, _ := a.fetch(a.client, "POST", fmt.Sprintf("/Game/russian/review/%d/accept?status=review", f1), nil)
	if code != http.StatusSeeOther {
		t.Fatalf("accept f1: HTTP %d, want 303", code)
	}
	if want := "/Game/russian/3?status=review"; loc != want {
		t.Errorf("accept f1 Location = %q, want %q", loc, want)
	}

	// Reject the last remaining finding on Num=3 -> redirects to the project review list.
	code, loc, _ = a.fetch(a.client, "POST", fmt.Sprintf("/Game/russian/review/%d/reject?status=review", f3), nil)
	if code != http.StatusSeeOther {
		t.Fatalf("reject f3: HTTP %d, want 303", code)
	}
	if want := "/Game/russian?status=review"; loc != want {
		t.Errorf("reject f3 Location = %q, want %q", loc, want)
	}

	// Dismiss open finding on Num=1 while an open finding exists on Num=3 -> skips Num=2 to Num=3,
	// then dismissing Num=3 falls back to the review list.
	f1Open, err := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: r1.ID, Language: "russian",
		Category: "ambiguity", Reason: "Open 1", State: db.FindingOpen,
		TranslationMark: db.TextMark("Улучшенный 1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	f3Open, err := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: r3.ID, Language: "russian",
		Category: "ambiguity", Reason: "Open 3", State: db.FindingOpen,
		TranslationMark: db.TextMark("Перевод 3"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Check editor navigation links on Num=1 under status=review point to Num=3 (skipping Num=2).
	page := a.get("/Game/russian/1?status=review")
	if !strings.Contains(page, `href="/Game/russian/3?status=review"`) {
		t.Errorf("editor NextURL under status=review should point to string 3")
	}

	code, loc, _ = a.fetch(a.client, "POST", fmt.Sprintf("/Game/russian/review/%d/dismiss?status=review", f1Open), nil)
	if code != http.StatusSeeOther || loc != "/Game/russian/3?status=review" {
		t.Errorf("dismiss f1Open: HTTP %d Location=%q, want 303 /Game/russian/3?status=review", code, loc)
	}
	code, loc, _ = a.fetch(a.client, "POST", fmt.Sprintf("/Game/russian/review/%d/dismiss?status=review", f3Open), nil)
	if code != http.StatusSeeOther || loc != "/Game/russian?status=review" {
		t.Errorf("dismiss f3Open: HTTP %d Location=%q, want 303 /Game/russian?status=review", code, loc)
	}

	// Accept+approve on Num=1 with an outdated finding on Num=3 -> skips Num=2 to Num=3,
	// dropping approve=1 from the redirect query while keeping status=review.
	f1Appr, err := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: r1.ID, Language: "russian",
		Category: "non_idiomatic", Reason: "R1 again", State: db.FindingSuggested,
		TranslationMark: db.TextMark("Улучшенный 1"), WasApproved: true,
		Suggestion: "Финальный 1", Rationale: "Final 1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: r3.ID, Language: "russian",
		Category: "grammar", Reason: "Outdated 3", State: db.FindingOutdated,
		TranslationMark: db.TextMark("Старый 3"),
	}); err != nil {
		t.Fatal(err)
	}
	code, loc, _ = a.fetch(a.client, "POST", fmt.Sprintf("/Game/russian/review/%d/accept?approve=1&status=review", f1Appr), nil)
	if code != http.StatusSeeOther || loc != "/Game/russian/3?status=review" {
		t.Errorf("accept+approve f1Appr: HTTP %d Location=%q, want 303 /Game/russian/3?status=review", code, loc)
	}
}

func TestResolveFindingFollowsScriptOrderAcrossFiles(t *testing.T) {
	a := newApp(t, &reviewMock{})
	// newApp imported game/script.rpy (Num 1..3). Now import game/a.rpy so its
	// strings get larger Num (4, 5) while sorting BEFORE script.rpy in script order.
	const earlierFile = `# game/a.rpy:10
translate russian a_1:

    # "Alpha one"
    "Альфа один"

# game/a.rpy:20
translate russian a_2:

    # "Alpha two"
    "Альфа два"
`
	a.upload(a.client, "/Game/import", map[string]string{"a.rpy": earlierFile})

	rows, _, err := a.db.ListStrings(1, db.Filter{Lang: "russian"}, 1, 50)
	if err != nil || len(rows) != 5 {
		t.Fatalf("ListStrings: len=%d err=%v", len(rows), err)
	}
	// Script order: a.rpy:10 (Num 4), a.rpy:20 (Num 5), script.rpy:10 (Num 1), ...
	a1, script1 := rows[0], rows[2]
	if a1.RefFile != "a.rpy" || script1.RefFile != "script.rpy" || a1.Num <= script1.Num {
		t.Fatalf("expected a.rpy Num (%d) > script.rpy Num (%d)", a1.Num, script1.Num)
	}

	fA1, err := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: a1.ID, Language: "russian",
		Category: "non_idiomatic", Reason: "R a1", State: db.FindingSuggested,
		TranslationMark: db.TextMark(a1.Text),
		Suggestion:      "Альфа 1 (лучше)", Rationale: "Better",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: script1.ID, Language: "russian",
		Category: "grammar", Reason: "R script1", State: db.FindingSuggested,
		TranslationMark: db.TextMark(script1.Text),
		Suggestion:      "Привет! Как занятия?", Rationale: "Better",
	}); err != nil {
		t.Fatal(err)
	}

	// Editor NextURL on a.rpy:10 (Num 4) under status=review points to script.rpy:10 (Num 1).
	wantLoc := fmt.Sprintf("/Game/russian/%d?status=review", script1.Num)
	page := a.get(fmt.Sprintf("/Game/russian/%d?status=review", a1.Num))
	if !strings.Contains(page, `href="`+wantLoc+`"`) {
		t.Errorf("editor NextURL on Num=%d should point to %s", a1.Num, wantLoc)
	}

	// Accepting the finding on a.rpy:10 (Num 4) must redirect to the exact same string (Num 1),
	// even though 1 < 4.
	code, loc, _ := a.fetch(a.client, "POST", fmt.Sprintf("/Game/russian/review/%d/accept?status=review", fA1), nil)
	if code != http.StatusSeeOther || loc != wantLoc {
		t.Errorf("accept fA1: HTTP %d Location=%q, want 303 %q", code, loc, wantLoc)
	}
}
