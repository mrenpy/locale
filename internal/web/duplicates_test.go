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

func TestDuplicatesTabAndEditorWarning(t *testing.T) {
	a := newApp(t, nil)

	// Import three "Yes" strings: initially all translated identically as "Да".
	const sameTL = `# game/chapter2.rpy:10
translate russian ch2_yes_1:

    # "Yes"
    "Да"

# game/chapter2.rpy:20
translate russian ch2_yes_2:

    # "Yes"
    "Да"

# game/chapter3.rpy:30
translate russian ch3_yes_3:

    # "Yes"
    "Да"
`
	a.upload(a.client, "/Game/import", map[string]string{"chapter2.rpy": sameTL})

	// Identical translations ("Да", "Да", "Да") must NOT trigger the tab or warning.
	page := a.get("/Game/russian")
	if strings.Contains(page, "status=duplicates") {
		t.Fatalf("duplicates tab should stay hidden when all duplicates have the same translation")
	}
	allRows, _, err := a.db.ListStrings(1, db.Filter{Lang: "russian"}, 1, 50)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]db.StringRow{}
	for _, r := range allRows {
		byID[r.RenpyID] = r
	}
	y1, y2, y3 := byID["ch2_yes_1"], byID["ch2_yes_2"], byID["ch3_yes_3"]
	if strings.Contains(a.get(fmt.Sprintf("/Game/russian/%d", y1.Num)), "duplicate-warning") {
		t.Errorf("editor should not show duplicate-warning when all translations match")
	}

	// Diverge ch3_yes_3 to "Ага": now 1 divergent group ("Yes") appears under "Дубликаты".
	if err := a.db.SetTranslation(y3.ID, "russian", "Ага", "translated", 1, db.SourceEdit); err != nil {
		t.Fatal(err)
	}

	page = a.get("/Game/russian")
	if !strings.Contains(page, `href="/Game/russian?status=duplicates"`) {
		t.Fatalf("project page missing duplicates tab link after divergence")
	}
	if !strings.Contains(page, `Дубликаты <span class="n">1</span>`) {
		t.Errorf("duplicates tab missing expected group count 1")
	}

	// Filtering by status=duplicates renders the grouped merge UI card with both variants.
	dupPage := a.get("/Game/russian?status=duplicates")
	for _, want := range []string{
		"duplicate-card", "data-diff", "Yes",
		"Вариант А", "встречается 2 раза", "Да",
		"Вариант Б", "встречается 1 раз", "Ага",
		"Оставить этот", "Оба варианта корректны", "Применить свой вариант",
	} {
		if !strings.Contains(dupPage, want) {
			t.Errorf("duplicates page missing %q", want)
		}
	}
	if strings.Contains(dupPage, "Hi there! How was class?") {
		t.Errorf("duplicates filter leaked unique string")
	}

	// Editor for ch2_yes_1 ("Да"): must show ONLY ch3_yes_3 ("Ага"), hiding ch2_yes_2 ("Да").
	ed1 := a.get(fmt.Sprintf("/Game/russian/%d", y1.Num))
	wantLink3 := fmt.Sprintf(`href="/Game/russian/%d" target="_blank"`, y3.Num)
	for _, want := range []string{"duplicate-warning", "ещё 1 раз", wantLink3, "chapter3.rpy:30", "Ага"} {
		if !strings.Contains(ed1, want) {
			t.Errorf("editor for y1 ('Да') missing %q", want)
		}
	}
	if strings.Contains(ed1, fmt.Sprintf(`href="/Game/russian/%d" target="_blank"`, y2.Num)) {
		t.Errorf("editor for y1 ('Да') should not list y2 which also has 'Да'")
	}

	// Editor for ch3_yes_3 ("Ага"): must show BOTH ch2_yes_1 and ch2_yes_2 ("Да").
	ed3 := a.get(fmt.Sprintf("/Game/russian/%d", y3.Num))
	for _, want := range []string{
		"duplicate-warning", "ещё 2 раза",
		fmt.Sprintf(`href="/Game/russian/%d" target="_blank"`, y1.Num),
		fmt.Sprintf(`href="/Game/russian/%d" target="_blank"`, y2.Num),
		"chapter2.rpy:10", "chapter2.rpy:20", "Да",
	} {
		if !strings.Contains(ed3, want) {
			t.Errorf("editor for y3 ('Ага') missing %q", want)
		}
	}

	// Unify ch3_yes_3 back to "Да": tab and warnings vanish again.
	if err := a.db.SetTranslation(y3.ID, "russian", "Да", "translated", 1, db.SourceEdit); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(a.get("/Game/russian"), "status=duplicates") {
		t.Errorf("duplicates tab should disappear once translations are unified")
	}
}

func TestMergeAndIgnoreDuplicatesHTTP(t *testing.T) {
	a := newApp(t, nil)
	const dupTL = `# game/dup.rpy:10
translate russian d_yes_1:

    # "Yes"
    "Да"

# game/dup.rpy:20
translate russian d_yes_2:

    # "Yes"
    "Ага"

# game/dup.rpy:30
translate russian d_bye_1:

    # "Bye"
    "Пока"

# game/dup.rpy:40
translate russian d_bye_2:

    # "Bye"
    "Прощай"

# game/dup.rpy:50
translate russian d_right_1:

    # "Right"
    "Верно"

# game/dup.rpy:60
translate russian d_right_2:

    # "Right"
    "Направо"
`
	a.upload(a.client, "/Game/import", map[string]string{"dup.rpy": dupTL})

	// Project member (bob) must be created first because a.translator() promotes user ID 2.
	bob := a.translator()

	// Outsider (non-member translator) gets 404.
	jar, _ := cookiejar.New(nil)
	outsider := &http.Client{Jar: jar}
	resp, err := outsider.PostForm(a.url+"/register", url.Values{"username": {"eve"}, "password": {"test-pass"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	eve, _ := a.db.UserByName("eve")
	_ = a.db.SetUserRole(eve.ID, "translator")
	if code, _, _ := a.fetch(outsider, "POST", "/Game/russian/merge-duplicates?status=duplicates", url.Values{
		"action": {"merge"}, "source_text": {"Yes"}, "winning_text": {"Да"},
	}); code != http.StatusNotFound {
		t.Fatalf("outsider merge-duplicates: HTTP %d, want 404", code)
	}

	// Project member (bob) merges "Yes" -> "Да", keeping the anchor of the next group ("Bye").
	nextAnchor := duplicateAnchor("Bye")
	code, loc, _ := a.fetch(bob, "POST", "/Game/russian/merge-duplicates?status=duplicates", url.Values{
		"action":       {"merge"},
		"source_text":  {"Yes"},
		"winning_text": {"Да"},
		"anchor":       {nextAnchor},
	})
	if code != http.StatusSeeOther || loc != "/Game/russian?status=duplicates#"+nextAnchor {
		t.Fatalf("merge Yes: HTTP %d Location=%q, want 303 /Game/russian?status=duplicates#%s", code, loc, nextAnchor)
	}
	groups, err := a.db.ListDuplicateGroups(1, "russian")
	if err != nil || len(groups) != 2 {
		t.Fatalf("groups after merge Yes: len=%d err=%v", len(groups), err)
	}

	// Apply a custom 3rd variant for "Bye" -> "До свидания".
	code, loc, _ = a.fetch(bob, "POST", "/Game/russian/merge-duplicates?status=duplicates", url.Values{
		"action":       {"merge"},
		"source_text":  {"Bye"},
		"winning_text": {"До свидания"},
	})
	if code != http.StatusSeeOther || loc != "/Game/russian?status=duplicates" {
		t.Fatalf("custom merge Bye: HTTP %d Location=%q", code, loc)
	}
	allRows, _, _ := a.db.ListStrings(1, db.Filter{Lang: "russian", File: "dup.rpy"}, 1, 50)
	for _, r := range allRows {
		if r.SourceText == "Bye" && r.Text != "До свидания" {
			t.Errorf("string %s after custom merge = %q, want 'До свидания'", r.RenpyID, r.Text)
		}
	}

	// Mark "Right" as intentionally divergent (ignore).
	code, loc, _ = a.fetch(bob, "POST", "/Game/russian/merge-duplicates?status=duplicates", url.Values{
		"action":      {"ignore"},
		"source_text": {"Right"},
	})
	if code != http.StatusSeeOther || loc != "/Game/russian?status=duplicates" {
		t.Fatalf("ignore Right: HTTP %d Location=%q", code, loc)
	}
	if n, err := a.db.DuplicateGroupCount(1, "russian", ""); err != nil || n != 0 {
		t.Errorf("DuplicateGroupCount after merge+ignore = (%d, %v), want 0", n, err)
	}
	// Editor for "Right" no longer displays duplicate-warning, while translations stay intact.
	for _, r := range allRows {
		if r.RenpyID == "d_right_1" {
			if strings.Contains(a.get(fmt.Sprintf("/Game/russian/%d", r.Num)), "duplicate-warning") {
				t.Errorf("editor should not show duplicate-warning for ignored duplicate")
			}
			if tr, _ := a.db.TranslationFor(r.ID, "russian"); tr.Text != "Верно" {
				t.Errorf("ignored string translation changed: %q", tr.Text)
			}
		}
	}
}

func TestDuplicateGroupsPagination(t *testing.T) {
	a := newApp(t, nil)
	var b strings.Builder
	for i := 1; i <= 55; i++ {
		fmt.Fprintf(&b, "# game/many.rpy:%d\ntranslate russian g_%d_a:\n\n    # \"Line %02d\"\n    \"Вариант А %02d\"\n\n", i*10, i, i, i)
		fmt.Fprintf(&b, "# game/many.rpy:%d\ntranslate russian g_%d_b:\n\n    # \"Line %02d\"\n    \"Вариант Б %02d\"\n\n", i*10+1, i, i, i)
	}
	a.upload(a.client, "/Game/import", map[string]string{"many.rpy": b.String()})

	p1 := a.get("/Game/russian?status=duplicates")
	if got := strings.Count(p1, `class="card duplicate-card"`); got != 50 {
		t.Errorf("page 1 duplicate cards = %d, want 50", got)
	}
	if !strings.Contains(p1, "1–50 из 55") || !strings.Contains(p1, "page=2") {
		t.Errorf("page 1 missing expected pagination footer (1–50 из 55 + page=2)")
	}

	p2 := a.get("/Game/russian?status=duplicates&page=2")
	if got := strings.Count(p2, `class="card duplicate-card"`); got != 5 {
		t.Errorf("page 2 duplicate cards = %d, want 5", got)
	}
	if !strings.Contains(p2, "51–55 из 55") {
		t.Errorf("page 2 missing expected pagination footer (51–55 из 55)")
	}
}
