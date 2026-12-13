package web

import (
	"fmt"
	"strings"
	"testing"

	"locale/internal/db"
)

func TestDuplicatesTabAndEditorWarning(t *testing.T) {
	a := newApp(t, nil)

	// sampleTL has 3 unique lines: the "Дубликаты" tab must stay hidden.
	page := a.get("/Game/russian")
	if strings.Contains(page, "status=duplicates") {
		t.Fatalf("duplicates tab should not appear when project has no duplicate sources")
	}

	// Import a second file repeating "Silence." (which is string 3 in sampleTL)
	// plus another unique line.
	const extraTL = `# game/chapter2.rpy:42
translate russian ch2_silence:

    # "Silence."
    "Тишина."

# game/chapter2.rpy:50
translate russian ch2_unique:

    # "Another unique line."
    "Другая уникальная."
`
	a.upload(a.client, "/Game/import", map[string]string{"chapter2.rpy": extraTL})

	// The project page now shows the "Дубликаты" tab with count 2.
	page = a.get("/Game/russian")
	if !strings.Contains(page, `href="/Game/russian?status=duplicates"`) {
		t.Fatalf("project page missing duplicates tab link")
	}
	if !strings.Contains(page, `Дубликаты <span class="n">2</span>`) {
		t.Errorf("duplicates tab missing expected count 2")
	}

	// Filtering by status=duplicates lists only the 2 "Silence." strings.
	dupPage := a.get("/Game/russian?status=duplicates")
	if !strings.Contains(dupPage, "Silence.") {
		t.Errorf("duplicates filter missing repeated source text")
	}
	if strings.Contains(dupPage, "Another unique line.") || strings.Contains(dupPage, "Hi there! How was class?") {
		t.Errorf("duplicates filter leaked unique strings")
	}

	rows, _, err := a.db.ListStrings(1, db.Filter{Lang: "russian", Status: db.StatusDuplicates}, 1, 50)
	if err != nil || len(rows) != 2 {
		t.Fatalf("ListStrings duplicates: len=%d err=%v", len(rows), err)
	}
	// Open the untranslated occurrence (script.rpy:14) in the editor: it must warn
	// about the duplicate at chapter2.rpy:42 with its translation "Тишина." and target="_blank".
	var scriptRow, ch2Row db.StringRow
	for _, r := range rows {
		if r.RefFile == "script.rpy" {
			scriptRow = r
		} else {
			ch2Row = r
		}
	}
	ed := a.get(fmt.Sprintf("/Game/russian/%d", scriptRow.Num))
	wantLink := fmt.Sprintf(`href="/Game/russian/%d" target="_blank"`, ch2Row.Num)
	for _, want := range []string{"duplicate-warning", "ещё 1 раз", wantLink, "chapter2.rpy:42", "Тишина."} {
		if !strings.Contains(ed, want) {
			t.Errorf("editor for duplicate string missing %q", want)
		}
	}

	// Open the translated occurrence (chapter2.rpy:42): it must show script.rpy:14 as "нет перевода".
	ed2 := a.get(fmt.Sprintf("/Game/russian/%d", ch2Row.Num))
	for _, want := range []string{"duplicate-warning", "script.rpy:14", "нет перевода"} {
		if !strings.Contains(ed2, want) {
			t.Errorf("editor for second duplicate missing %q", want)
		}
	}

	// Opening a unique string (Num=1) must NOT show duplicate-warning.
	edUnique := a.get("/Game/russian/1")
	if strings.Contains(edUnique, "duplicate-warning") {
		t.Errorf("unique string editor should not render duplicate-warning")
	}
}
