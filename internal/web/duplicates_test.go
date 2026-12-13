package web

import (
	"fmt"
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

	// Diverge ch3_yes_3 to "Ага": now all three "Yes" strings appear under "Дубликаты".
	if err := a.db.SetTranslation(y3.ID, "russian", "Ага", "translated", 1, db.SourceEdit); err != nil {
		t.Fatal(err)
	}

	page = a.get("/Game/russian")
	if !strings.Contains(page, `href="/Game/russian?status=duplicates"`) {
		t.Fatalf("project page missing duplicates tab link after divergence")
	}
	if !strings.Contains(page, `Дубликаты <span class="n">3</span>`) {
		t.Errorf("duplicates tab missing expected count 3")
	}

	// Filtering by status=duplicates lists only the divergent "Yes" strings.
	dupPage := a.get("/Game/russian?status=duplicates")
	if !strings.Contains(dupPage, "Yes") {
		t.Errorf("duplicates filter missing divergent source text")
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
