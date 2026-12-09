package db

import (
	"strings"
	"testing"
)

// A game as its template comes from Ren'Py: nothing translated. Two lines of
// Eileen's are the same, one of them with an attribute; Mary says the same
// words too; three lines have no words in them.
const blankTL = `# game/script.rpy:1
translate russian start_1:

    # e "Are you sure?"
    e ""

# game/script.rpy:2
translate russian start_2:

    # e happy "Are you sure?"
    e happy ""

# game/script.rpy:3
translate russian start_3:

    # m "Are you sure?"
    m ""

# game/script.rpy:4
translate russian start_4:

    # e "..."
    e ""

# game/script.rpy:5
translate russian start_5:

    # "!!!"
    ""

# game/script.rpy:6
translate russian start_6:

    # e "{i}[name]{/i}?!"
    e ""

# game/script.rpy:7
translate russian start_7:

    # "Are you sure?"
    ""

translate russian strings:

    # renpy/common/00action_file.rpy:26
    old "Quick save complete."
    new ""

    # game/screens.rpy:10
    old "Back"
    new ""

    # game/screens.rpy:11
    old "Are you sure?"
    new ""

    # game/screens.rpy:12
    old "Brand new button"
    new ""
`

// translations returns "source=translation" of every string of a project, in order.
func translations(t *testing.T, d *DB, pid int64) []string {
	t.Helper()
	rows, _, err := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		who := ""
		if r.Speaker != "" {
			who = r.Speaker + ": "
		}
		out = append(out, who+r.SourceText+"="+r.Text)
	}
	return out
}

// set translates a string of a project: the line of dialogue said by speaker
// ("" is the narrator), or with speaker "ui" the interface string.
func set(t *testing.T, d *DB, pid int64, source, speaker, text string, user int64) int64 {
	t.Helper()
	kind := "dialog"
	if speaker == "ui" {
		kind, speaker = "strings", ""
	}
	var id int64
	if err := d.QueryRow(`SELECT id FROM strings WHERE project_id = ? AND kind = ? AND source_text = ? AND speaker = ? ORDER BY id`,
		pid, kind, source, speaker).Scan(&id); err != nil {
		t.Fatalf("no %s string %q said by %q: %v", kind, source, speaker, err)
	}
	if err := d.SetTranslation(id, "russian", text, "translated", user, SourceEdit); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAutoFill(t *testing.T) {
	d := open(t)
	ann, _ := d.CreateUser("ann", "x", "admin")

	// two games translated earlier
	first, _ := d.CreateProject("First")
	second, _ := d.CreateProject("Second")
	importTL(t, d, first, blankTL, false)
	importTL(t, d, second, blankTL, false)
	set(t, d, first, "Quick save complete.", "ui", "Быстрое сохранение завершено.", ann)
	set(t, d, second, "Quick save complete.", "ui", "Быстрое сохранение завершено.", ann)
	old := set(t, d, first, "Back", "ui", "Вернуться", ann)
	set(t, d, second, "Back", "ui", "Назад", ann) // the newer of two that differ
	if _, err := d.Exec(`UPDATE translations SET updated_at = datetime('now', '-1 day') WHERE string_id = ?`, old); err != nil {
		t.Fatal(err)
	}
	set(t, d, first, "Are you sure?", "ui", "Вы уверены?", ann)
	// dialogue of another game is no guide, whoever says it there
	set(t, d, first, "Are you sure?", "e", "Ты уверена?", ann)

	// the new game
	pid, _ := d.CreateProject("Third")
	importTL(t, d, pid, blankTL, false)
	res, err := d.AutoFill(pid, "russian", ann)
	if err != nil {
		t.Fatal(err)
	}
	if res.Symbols != 3 || res.Memory != 3 || res.Total() != 6 {
		t.Errorf("result: %+v", res)
	}
	want := []string{ // in the order of the list: screens.rpy, script.rpy, Ren'Py's own
		"Back=Назад", "Are you sure?=Вы уверены?", "Brand new button=",
		"e: Are you sure?=", "e happy: Are you sure?=", "m: Are you sure?=",
		"e: ...=...", "!!!=!!!", "e: {i}[name]{/i}?!={i}[name]{/i}?!", "Are you sure?=",
		"Quick save complete.=Быстрое сохранение завершено.",
	}
	if got := translations(t, d, pid); strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Errorf("after the first fill:\n got %s\nwant %s", strings.Join(got, " | "), strings.Join(want, " | "))
	}
	// what was filled is an ordinary translation with a note of where it came from
	var id int64
	d.QueryRow(`SELECT id FROM strings WHERE project_id = ? AND source_text = 'Back'`, pid).Scan(&id)
	if tr, _ := d.TranslationFor(id, "russian"); tr.Status != "translated" || tr.Machine || tr.UpdatedByName != "ann" {
		t.Errorf("a filled translation: %+v", tr)
	}
	if vs, _ := d.History(id, "russian", 5); len(vs) != 1 || vs[0].Source != SourceAuto || vs[0].User != "ann" {
		t.Errorf("its history: %+v", vs)
	}
	// nothing is done twice
	if res, _ := d.AutoFill(pid, "russian", ann); res.Total() != 0 {
		t.Errorf("a second fill: %+v", res)
	}
	// nor is anything done for a language nobody has translated into
	if res, _ := d.AutoFill(pid, "german", ann); res.Memory != 0 || res.Symbols != 3 {
		t.Errorf("another language: %+v", res)
	}

	// Eileen's line gets translated: her same line elsewhere in the game
	// follows, attribute or not; Mary's and the narrator's do not
	set(t, d, pid, "Are you sure?", "e", "Ты уверен?", ann)
	if res, _ := d.AutoFill(pid, "russian", ann); res.Memory != 1 || res.Symbols != 0 {
		t.Errorf("after a line was translated: %+v", res)
	}
	got := translations(t, d, pid)
	if got[3] != "e: Are you sure?=Ты уверен?" || got[4] != "e happy: Are you sure?=Ты уверен?" || got[5] != "m: Are you sure?=" || got[9] != "Are you sure?=" {
		t.Errorf("after a line was translated: %s", strings.Join(got, " | "))
	}
}

func TestAutoFillLeavesDoubtAlone(t *testing.T) {
	d := open(t)
	ann, _ := d.CreateUser("ann", "x", "admin")
	other, _ := d.CreateProject("Other")
	pid, _ := d.CreateProject("Game")
	importTL(t, d, other, blankTL, false)
	importTL(t, d, pid, blankTL, false)

	// a line the same character says twice, translated two ways already
	extra := strings.ReplaceAll(strings.ReplaceAll(blankTL, "start_", "again_"), "translate russian strings:", "translate russian strings:\n\n    old \"Unused\"\n    new \"\"")
	importTL(t, d, pid, extra, false)
	var ids []int64
	rows, _ := d.Query(`SELECT id FROM strings WHERE project_id = ? AND source_text = 'Are you sure?' AND speaker = 'm' ORDER BY id`, pid)
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	if len(ids) != 2 {
		t.Fatalf("Mary's lines: %d", len(ids))
	}
	d.SetTranslation(ids[0], "russian", "Уверен?", "translated", ann, SourceEdit)
	set(t, d, pid, "Are you sure?", "e", "Ты уверен?", ann)
	set(t, d, pid, "Are you sure?", "e happy", "А ты уверен?", ann)

	// in the other game: a model's unchecked draft, and a translation the checks call broken
	var back, quick int64
	d.QueryRow(`SELECT id FROM strings WHERE project_id = ? AND source_text = 'Back'`, other).Scan(&back)
	d.QueryRow(`SELECT id FROM strings WHERE project_id = ? AND source_text = 'Quick save complete.'`, other).Scan(&quick)
	d.SaveMachineTranslations("russian", []MachineLine{{StringID: back, Text: "Спина"}}, ann)
	d.SetTranslation(quick, "russian", "Быстрое {b}сохранение.", "translated", ann, SourceEdit)

	res, err := d.AutoFill(pid, "russian", ann)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(translations(t, d, pid), " | ")
	// Mary's second line follows her first; Eileen's other lines have two
	// translations to choose from and are left; the draft and the broken
	// translation are not passed on
	if !strings.Contains(got, "m: Are you sure?=Уверен? | ") || strings.Count(got, "m: Are you sure?=Уверен?") != 2 {
		t.Errorf("Mary's lines: %s", got)
	}
	if strings.Count(got, "e: Are you sure?=Ты уверен?") != 1 || strings.Count(got, "e: Are you sure?= |") != 1 {
		t.Errorf("Eileen's lines: %s", got)
	}
	if !strings.Contains(got, "Back= |") || !strings.Contains(got, "Quick save complete.=") || strings.Contains(got, "Спина") || strings.Contains(got, "{b}сохранение") {
		t.Errorf("a draft or a broken translation was passed on: %s", got)
	}
	if res.Memory != 1 || res.Symbols != 6 {
		t.Errorf("result: %+v", res)
	}

	// an obsolete string is not filled
	var unused int64
	d.QueryRow(`SELECT id FROM strings WHERE project_id = ? AND source_text = 'Unused'`, pid).Scan(&unused)
	set(t, d, other, "Brand new button", "ui", "Совсем новая кнопка", ann)
	var button int64
	d.QueryRow(`SELECT id FROM strings WHERE project_id = ? AND source_text = 'Brand new button'`, pid).Scan(&button)
	d.SetObsolete(button, true)
	if res, _ := d.AutoFill(pid, "russian", ann); res.Total() != 0 {
		t.Errorf("an obsolete string was filled: %+v", res)
	}
}

// AutoFill fills repeated lines of dialogue and interface strings consistently
// while leaving any ambiguous (3-way or 2-way) dialogue line untouched.
func TestAutoFillRepeatedAndThreeWayAmbiguous(t *testing.T) {
	d := open(t)
	ann, _ := d.CreateUser("ann", "x", "admin")
	donor, _ := d.CreateProject("Donor")
	pid, _ := d.CreateProject("Target")

	importTL(t, d, donor, `translate russian strings:

    old "Save"
    new "Сохранить"

    old "Load"
    new "Загрузить"
`, false)

	importTL(t, d, pid, `# game/script.rpy:1
translate russian d_ok1:

    # "Sylvie" "Wait."
    "Sylvie" "Подожди."

# game/script.rpy:2
translate russian d_ok2:

    # "Sylvie" "Wait."
    "Sylvie" ""

# game/script.rpy:3
translate russian d_ok3:

    # "Other" "Wait."
    "Other" ""

# game/script.rpy:4
translate russian d_amb1:

    # e "Yes."
    e "Да."

# game/script.rpy:5
translate russian d_amb2:

    # e happy "Yes."
    e happy "Ага."

# game/script.rpy:6
translate russian d_amb3:

    # e sad "Yes."
    e sad "Конечно."

# game/script.rpy:7
translate russian d_amb4:

    # e "Yes."
    e ""

translate russian strings:

    old "Save"
    new ""

    old "Unknown"
    new ""
`, false)

	res, err := d.AutoFill(pid, "russian", ann)
	if err != nil {
		t.Fatal(err)
	}
	if res.Memory != 2 || res.Symbols != 0 {
		t.Fatalf("autofill result: %+v, want Memory=2 Symbols=0", res)
	}
	trByID := func(rid string) string {
		var text string
		d.QueryRow(`SELECT COALESCE(t.text,'') FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = 'russian'
			WHERE s.project_id = ? AND s.renpy_id = ?`, pid, rid).Scan(&text)
		return text
	}
	if got := trByID("d_ok2"); got != "Подожди." {
		t.Errorf("quoted speaker match: %q, want Подожди.", got)
	}
	if got := trByID("d_ok3"); got != "" {
		t.Errorf("different quoted speaker filled: %q", got)
	}
	if got := trByID("d_amb4"); got != "" {
		t.Errorf("three-way ambiguous dialogue filled: %q", got)
	}
}
