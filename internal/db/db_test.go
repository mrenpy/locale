package db

import (
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"locale/internal/rpy"
)

func open(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

const tl = `# game/script.rpy:10
translate russian start_a:

    # e "Hello."
    e "Привет."

# game/script.rpy:12
translate russian start_b:

    # e "Placeholder copy."
    e "Placeholder copy."

# game/script.rpy:20
translate russian start_c:

    # "Empty one."
    ""

translate russian strings:

    # script.rpy:15
    old "Go left"
    new "Налево"

    # renpy/common/00library.rpy:5
    old "Quit"
    new "Выход"
`

func importTL(t *testing.T, d *DB, pid int64, src string, overwrite bool) ImportResult {
	t.Helper()
	entries, err := rpy.Parse("x.rpy", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.ImportEntries(pid, entries, overwrite, 0)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestImportAndNavigate(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	uid, _ := d.CreateUser("ann", "x", "admin")

	res := importTL(t, d, pid, tl, false)
	if res.New != 5 || res.TrAdded != 3 || res.Untranslated != 2 {
		t.Fatalf("first import: %+v", res)
	}

	// script order: menu choice (line 15) between the dialogue lines, engine strings last
	f := Filter{Lang: "russian"}
	rows, total, err := d.ListStrings(pid, f, 1, 50)
	if err != nil || total != 5 {
		t.Fatalf("list: total=%d err=%v", total, err)
	}
	var order []string
	for _, r := range rows {
		order = append(order, r.SourceText)
	}
	if got := strings.Join(order, "|"); got != "Hello.|Placeholder copy.|Go left|Empty one.|Quit" {
		t.Errorf("order: %s", got)
	}
	if rows[1].Status != "untranslated" || rows[3].Status != "untranslated" || rows[0].Status != "translated" {
		t.Errorf("statuses: %s %s %s", rows[0].Status, rows[1].Status, rows[3].Status)
	}

	_, stats, _ := d.FileStats(pid, "russian")
	if stats.Total != 5 || stats.Translated != 3 || stats.Remaining() != 2 {
		t.Errorf("stats: %+v", stats)
	}

	// navigation inside the "untranslated" filter
	uf := Filter{Lang: "russian", Status: "untranslated"}
	first, _ := d.FirstMatch(pid, uf)
	if first != rows[1].Num {
		t.Fatalf("first untranslated = %d, want %d", first, rows[1].Num)
	}
	s, _ := d.StringByNum(pid, first)
	nav, err := d.Navigate(s, uf)
	if err != nil || nav.Total != 2 || nav.Pos != 0 || !nav.In || nav.Prev != 0 || nav.Next != rows[3].Num {
		t.Errorf("nav: %+v err=%v", nav, err)
	}

	// translating it takes it out of the filter, but next still works from its place
	if err := d.SetTranslation(s.ID, "russian", "Заглушка.", "translated", uid, SourceEdit); err != nil {
		t.Fatal(err)
	}
	nav, _ = d.Navigate(s, uf)
	if nav.Total != 1 || nav.In || nav.Next != rows[3].Num {
		t.Errorf("nav after save: %+v", nav)
	}

	// search folds case for Cyrillic and matches block ids
	for q, want := range map[string]int{"привет": 1, "НАЛЕВО": 1, "start_c": 1, "100%": 0, "o": 4} {
		if _, n, _ := d.ListStrings(pid, Filter{Lang: "russian", Q: q}, 1, 50); n != want {
			t.Errorf("search %q: %d results, want %d", q, n, want)
		}
	}

	before, after, _ := d.Context(s, "russian", 3)
	if len(before) != 1 || len(after) != 2 || after[0].SourceText != "Go left" {
		t.Errorf("context: %d before, %d after", len(before), len(after))
	}
}

func TestReimportKeepsWork(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	uid, _ := d.CreateUser("ann", "x", "admin")
	importTL(t, d, pid, tl, false)

	rows, _, _ := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 50)
	hello := rows[0].ID
	d.SetTranslation(hello, "russian", "Здравствуй.", "approved", uid, SourceEdit)

	// the same file again: nothing changes, the approval survives
	res := importTL(t, d, pid, tl, false)
	if res.New != 0 || res.Existing != 5 || res.TrAdded != 0 || res.TrUpdated != 0 || res.TrKept != 1 {
		t.Errorf("re-import: %+v", res)
	}
	tr, _ := d.TranslationFor(hello, "russian")
	if tr.Text != "Здравствуй." || tr.Status != "approved" {
		t.Errorf("re-import changed the translation: %+v", tr)
	}

	// overwrite takes the file's text, but an empty or placeholder line never wipes work
	empty, placeholder := rows[3].ID, rows[1].ID
	d.SetTranslation(empty, "russian", "Пустая.", "translated", uid, SourceEdit)
	d.SetTranslation(placeholder, "russian", "Заглушка.", "translated", uid, SourceEdit)
	res = importTL(t, d, pid, tl, true)
	if res.TrUpdated != 1 {
		t.Errorf("overwrite: %+v", res)
	}
	if tr, _ := d.TranslationFor(hello, "russian"); tr.Text != "Привет." || tr.Status != "translated" {
		t.Errorf("overwrite did not apply: %+v", tr)
	}
	if tr, _ := d.TranslationFor(empty, "russian"); tr.Text != "Пустая." {
		t.Errorf("empty line wiped a translation: %+v", tr)
	}
	if tr, _ := d.TranslationFor(placeholder, "russian"); tr.Text != "Заглушка." {
		t.Errorf("placeholder wiped a translation: %+v", tr)
	}
}

func TestSuggestions(t *testing.T) {
	d := open(t)
	ann, _ := d.CreateUser("ann", "x", "admin")
	bob, _ := d.CreateUser("bob", "x", "translator")
	p1, _ := d.CreateProject("One")
	p2, _ := d.CreateProject("Two")
	d.AddMember(p2, bob)
	importTL(t, d, p1, tl, false)
	importTL(t, d, p2, strings.ReplaceAll(tl, "Привет.", "Здорово."), false)

	rows, _, _ := d.ListStrings(p2, Filter{Lang: "russian"}, 1, 50)
	s, _ := d.StringByID(rows[0].ID)

	// admin sees suggestions from all live projects
	sg, err := d.FindSuggestions(s, "russian", 5, ann, true)
	if err != nil || len(sg) != 1 || sg[0].Text != "Привет." || sg[0].SameProject || sg[0].Project != "One" {
		t.Errorf("admin suggestions: %+v err=%v", sg, err)
	}
	// translator who is not in One must not see One's title or translation
	if sg, err := d.FindSuggestions(s, "russian", 5, bob, false); err != nil || len(sg) != 0 {
		t.Errorf("non-member suggestions leaked: %+v err=%v", sg, err)
	}
	// once added to One, bob sees it
	d.AddMember(p1, bob)
	if sg, err := d.FindSuggestions(s, "russian", 5, bob, false); err != nil || len(sg) != 1 || sg[0].Project != "One" {
		t.Errorf("member suggestions: %+v err=%v", sg, err)
	}
	// obsolete strings are never suggested
	rows1, _, _ := d.ListStrings(p1, Filter{Lang: "russian"}, 1, 50)
	d.SetObsolete(rows1[0].ID, true)
	if sg, err := d.FindSuggestions(s, "russian", 5, ann, true); err != nil || len(sg) != 0 {
		t.Errorf("obsolete string suggested: %+v err=%v", sg, err)
	}
}

func TestHistory(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	ann, _ := d.CreateUser("ann", "x", "admin")
	bob, _ := d.CreateUser("bob", "x", "translator")
	importTL(t, d, pid, tl, false)
	rows, _, _ := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 50)
	hello, placeholder := rows[0].ID, rows[1].ID

	// what the import brought is the first version; a string it left
	// untranslated has no history
	summary := func(id int64) string {
		vs, err := d.History(id, "russian", 50)
		if err != nil {
			t.Fatal(err)
		}
		var parts []string
		for _, v := range vs {
			parts = append(parts, v.Source+":"+v.User+":"+v.Status+":"+v.Text)
		}
		return strings.Join(parts, " | ")
	}
	if got := summary(hello); got != "import::translated:Привет." {
		t.Errorf("after import: %s", got)
	}
	if got := summary(placeholder); got != "" {
		t.Errorf("untranslated string has history: %s", got)
	}

	// every change of text or status is a version, newest first
	d.SetTranslation(hello, "russian", "Здравствуй.", "translated", bob, SourceEdit)
	d.SetTranslation(hello, "russian", "Здравствуй.", "approved", ann, SourceEdit)
	d.SetTranslation(hello, "russian", "", "translated", bob, SourceEdit)
	want := "edit:bob:untranslated: | edit:ann:approved:Здравствуй. | edit:bob:translated:Здравствуй. | import::translated:Привет."
	if got := summary(hello); got != want {
		t.Errorf("after edits:\n got %s\nwant %s", got, want)
	}

	// an earlier version can be found and put back; nothing is lost on the way
	vs, _ := d.History(hello, "russian", 50)
	old, err := d.VersionByID(vs[1].ID)
	if err != nil || old.Text != "Здравствуй." || old.StringID != hello || old.Language != "russian" {
		t.Fatalf("version: %+v err=%v", old, err)
	}
	d.SetTranslation(hello, "russian", old.Text, "translated", ann, SourceRestore)
	if tr, _ := d.TranslationFor(hello, "russian"); tr.Text != "Здравствуй." || tr.Status != "translated" {
		t.Errorf("restored: %+v", tr)
	}
	if got := summary(hello); !strings.HasPrefix(got, "restore:ann:translated:Здравствуй. | edit:bob:untranslated: | ") {
		t.Errorf("after restore: %s", got)
	}

	// an overwriting import is a version too, signed by whoever ran it
	entries, _ := rpy.Parse("x.rpy", []byte(tl))
	if _, err := d.ImportEntries(pid, entries, true, ann); err != nil {
		t.Fatal(err)
	}
	if got := summary(hello); !strings.HasPrefix(got, "import:ann:translated:Привет. | restore:ann:") {
		t.Errorf("after overwrite: %s", got)
	}

	// a deleted account leaves its versions behind, unsigned
	d.DeleteUser(bob)
	if got := summary(hello); !strings.Contains(got, "edit::untranslated:") {
		t.Errorf("after deleting the author: %s", got)
	}
}

func TestBackup(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	importTL(t, d, pid, tl, false)
	dir := filepath.Join(t.TempDir(), "backups")

	if list, err := ListBackups(dir); err != nil || list != nil {
		t.Fatalf("no directory yet: %v %v", list, err)
	}
	for i := 0; i < 3; i++ {
		b, err := d.Backup(dir, 2)
		if err != nil {
			t.Fatal(err)
		}
		if !IsBackupName(b.Name) || b.Size == 0 {
			t.Errorf("backup: %+v", b)
		}
	}
	list, _ := ListBackups(dir)
	if len(list) != 3 {
		t.Fatalf("kept %d copies, want all 3 (the newest few are always kept): %+v", len(list), list)
	}
	// nothing half-written is left about
	if entries, _ := os.ReadDir(dir); len(entries) != 3 {
		t.Errorf("the folder holds %d files", len(entries))
	}

	// a copy is a complete database of its own
	copyDB, err := Open(filepath.Join(dir, list[0].Name))
	if err != nil {
		t.Fatal(err)
	}
	defer copyDB.Close()
	if _, total, _ := copyDB.ListStrings(pid, Filter{Lang: "russian"}, 1, 50); total != 5 {
		t.Errorf("copy holds %d strings, want 5", total)
	}

	for name, want := range map[string]bool{
		"locale-2026-11-27-031500.db":     true,
		"locale-2026-11-27-031500-2.db":   true,
		"locale.db":                       false,
		"../locale-2026-11-27-031500.db":  false,
		`..\locale-2026-11-27-031500.db`:  false,
		"locale-2026-11-27-031500.db-wal": false,
	} {
		if IsBackupName(name) != want {
			t.Errorf("IsBackupName(%q) = %v", name, !want)
		}
	}
}

// The game after an update, as Ren'Py generates it for a language it has no
// translations for: "Hello." was reworded, "Go left" is gone, a line was added.
const freshTL = `# game/script.rpy:10
translate fresh start_a2:

    # e "Hello there."
    e "Hello there."

# game/script.rpy:12
translate fresh start_b:

    # e "Placeholder copy."
    e "Placeholder copy."

# game/script.rpy:13
translate fresh start_new:

    # e "A brand new line."
    e "A brand new line."

# game/script.rpy:21
translate fresh start_c:

    # "Empty one."
    "Empty one."
`

func TestSyncSources(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	uid, _ := d.CreateUser("ann", "x", "admin")
	importTL(t, d, pid, tl, false)
	f := Filter{Lang: "russian"}
	before, _, _ := d.ListStrings(pid, f, 1, 50)
	hello, left := before[0].ID, before[2].ID
	d.SetTranslation(left, "russian", "Налево!", "approved", uid, SourceEdit)

	entries, _ := rpy.Parse("fresh.rpy", []byte(freshTL))
	res, err := d.SyncSources(pid, entries, false)
	if err != nil {
		t.Fatal(err)
	}
	// script.rpy: start_a ("Hello.") and "Go left" are gone; 00library.rpy is not in the set
	if res.Current != 4 || res.New != 2 || res.Obsoleted != 2 || res.Revived != 0 ||
		strings.Join(res.Files, ",") != "script.rpy" || strings.Join(res.Untouched, ",") != "renpy/common/00library.rpy" {
		t.Fatalf("sync: %+v", res)
	}

	// the set's language and its placeholder "translations" are not taken
	if langs, _ := d.ListLanguages(pid); strings.Join(langs, ",") != "russian" {
		t.Errorf("languages: %v", langs)
	}

	// obsolete strings leave the list, the progress and the export — with the new order and locations
	rows, total, _ := d.ListStrings(pid, f, 1, 50)
	var order []string
	for _, r := range rows {
		order = append(order, r.SourceText)
	}
	if got := strings.Join(order, "|"); total != 5 || got != "Hello there.|Placeholder copy.|A brand new line.|Empty one.|Quit" {
		t.Errorf("list after sync (%d): %s", total, got)
	}
	if rows[3].SourceRef != "game/script.rpy:21" {
		t.Errorf("location not refreshed: %s", rows[3].SourceRef)
	}
	_, stats, _ := d.FileStats(pid, "russian")
	if stats.Total != 5 || stats.Done() != 1 { // only "Quit" is translated among the living
		t.Errorf("stats: %+v", stats)
	}
	if _, n, _ := d.LanguageProgress(pid); n != 5 {
		t.Errorf("project total: %d", n)
	}
	exp, _ := d.AllStringsForExport(pid, "russian")
	for _, r := range exp {
		if r.ID == hello || r.ID == left {
			t.Errorf("obsolete string %q is exported", r.SourceText)
		}
	}

	// they are a list of their own, translations intact
	gone, n, _ := d.ListStrings(pid, Filter{Lang: "russian", Status: StatusObsolete}, 1, 50)
	if n != 2 || gone[0].Text != "Привет." || gone[1].Text != "Налево!" || gone[1].Status != "approved" || !gone[0].Obsolete {
		t.Errorf("obsolete list: %+v", gone)
	}
	if c, _ := d.ObsoleteCount(pid, ""); c != 2 {
		t.Errorf("obsolete count: %d", c)
	}
	if c, _ := d.ObsoleteCount(pid, "screens.rpy"); c != 0 {
		t.Errorf("obsolete count in another file: %d", c)
	}

	// navigation and context skip them
	fresh, _ := d.StringByID(rows[0].ID)
	if nav, _ := d.Navigate(fresh, f); nav.Total != 5 || nav.Next != rows[1].Num {
		t.Errorf("nav: %+v", nav)
	}
	if _, after, _ := d.Context(fresh, "russian", 5); len(after) != 3 {
		t.Errorf("context holds %d lines, want 3", len(after))
	}

	// the reworded line finds the translation of the wording it replaced
	similar, err := d.SimilarObsolete(fresh, "russian", 50, 3)
	if err != nil || len(similar) != 1 || similar[0].SourceText != "Hello." || similar[0].Text != "Привет." || similar[0].Score < 50 {
		t.Errorf("similar: %+v err=%v", similar, err)
	}
	other, _ := d.StringByID(rows[2].ID) // "A brand new line." resembles nothing
	if similar, _ := d.SimilarObsolete(other, "russian", 50, 3); len(similar) != 0 {
		t.Errorf("unrelated line got suggestions: %+v", similar)
	}

	// a regular import of the old files does not bring the dead back…
	importTL(t, d, pid, tl, false)
	if c, _ := d.ObsoleteCount(pid, ""); c != 2 {
		t.Errorf("a regular import revived obsolete strings: %d left", c)
	}
	// …a sync with a set that has them does, and buries what replaced them
	old, _ := rpy.Parse("old.rpy", []byte(tl))
	res, _ = d.SyncSources(pid, old, false)
	if res.Revived != 2 || res.Obsoleted != 2 || res.New != 0 {
		t.Errorf("sync back: %+v", res)
	}
	if tr, _ := d.TranslationFor(left, "russian"); tr.Text != "Налево!" || tr.Status != "approved" {
		t.Errorf("translation lost on the way: %+v", tr)
	}

	// marking by hand
	d.SetObsolete(hello, true)
	if s, _ := d.StringByID(hello); !s.Obsolete {
		t.Errorf("SetObsolete did not mark the string")
	}
}

const checkedTL = `# game/script.rpy:10
translate russian c_ok:

    # e "Hi, [name]!"
    e "Привет, [name]!"

# game/script.rpy:11
translate russian c_error:

    # e "She laughs."
    e "[смеётся] Она смеётся."

# game/script.rpy:12
translate russian c_warning:

    # e "Wait.{w} Now."
    e "Жди. Сейчас."
`

func TestStoredChecks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := d.CreateProject("Game")
	uid, _ := d.CreateUser("ann", "x", "admin")
	importTL(t, d, pid, checkedTL, false)

	counts := func(want string) {
		t.Helper()
		e, w, err := d.IssueCounts(pid, "russian", "")
		if got := strconv.Itoa(e) + " errors, " + strconv.Itoa(w) + " warnings"; err != nil || got != want {
			t.Errorf("issue counts: %s (err=%v), want %s", got, err, want)
		}
	}
	list := func(status string) string {
		rows, _, _ := d.ListStrings(pid, Filter{Lang: "russian", Status: status}, 1, 50)
		var ids []string
		for _, r := range rows {
			ids = append(ids, r.RenpyID)
		}
		return strings.Join(ids, ",")
	}

	// the import checks what it brings
	counts("1 errors, 1 warnings")
	if list(StatusErrors) != "c_error" || list(StatusWarnings) != "c_warning" {
		t.Errorf("lists: errors=%s warnings=%s", list(StatusErrors), list(StatusWarnings))
	}
	rows, _, _ := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 50)
	ok, bad, warn := rows[0], rows[1], rows[2]
	if ok.QA != 0 || bad.QA != 2 || warn.QA != 1 {
		t.Errorf("stored verdicts: %d %d %d", ok.QA, bad.QA, warn.QA)
	}

	// so does every save: fixing clears the verdict, breaking sets it
	d.SetTranslation(bad.ID, "russian", "[[смеётся] Она смеётся.", "translated", uid, SourceEdit)
	counts("0 errors, 1 warnings")
	d.SetTranslation(ok.ID, "russian", "Привет, {b}[name]!", "translated", uid, SourceEdit)
	counts("1 errors, 1 warnings")
	d.SetTranslation(ok.ID, "russian", "", "translated", uid, SourceEdit) // cleared: nothing to check
	counts("0 errors, 1 warnings")

	// when the source changes under a translation, it is checked against the new one
	d.SetTranslation(ok.ID, "russian", "Привет, [name]!", "translated", uid, SourceEdit)
	counts("0 errors, 1 warnings")
	importTL(t, d, pid, strings.Replace(checkedTL, `# e "Hi, [name]!"`, `# e "Hi there!"`, 1), false)
	counts("1 errors, 1 warnings") // [name] is now a variable the source does not have

	// obsolete strings are not counted
	d.SetObsolete(ok.ID, true)
	counts("0 errors, 1 warnings")
	d.SetObsolete(ok.ID, false)

	// verdicts written by older rules are redone when the database is opened
	if _, err := d.Exec(`UPDATE translations SET qa = 0; UPDATE meta SET value = 'older' WHERE key = 'qa_version'`); err != nil {
		t.Fatal(err)
	}
	counts("0 errors, 0 warnings")
	d.Close()
	d, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	counts("1 errors, 1 warnings")
}

const percentTL = `# game/script.rpy:10
translate russian p_line:

    # e "I am sure."
    e ""

translate russian strings:

    # game/screens.rpy:5
    old "Volume: full"
    new ""
`

// Ren'Py formats a line of dialogue with % and shows an interface string as
// written, so a translation that ends in a single percent sign is an error
// for the first and clean for the second. Every way a translation gets
// written checks it as what its string is.
func TestEveryWriteChecksAPercentSignByTheKindOfString(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	ann, _ := d.CreateUser("ann", "x", "admin")
	bob, _ := d.CreateUser("bob", "x", "translator")
	importTL(t, d, pid, percentTL, false)
	var line, label int64
	if err := d.QueryRow(`SELECT id FROM strings WHERE project_id = ? AND kind = 'dialog'`, pid).Scan(&line); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT id FROM strings WHERE project_id = ? AND kind = 'strings'`, pid).Scan(&label); err != nil {
		t.Fatal(err)
	}
	const saidLine, saidLabel = "Уверена на 100%", "Громкость: 100%"
	write := func(lineText, labelText string, by int64) {
		t.Helper()
		if err := d.SetTranslation(line, "russian", lineText, "translated", by, SourceEdit); err != nil {
			t.Fatal(err)
		}
		if err := d.SetTranslation(label, "russian", labelText, "translated", by, SourceEdit); err != nil {
			t.Fatal(err)
		}
	}
	stored := func(id int64) (text string, verdict int) {
		t.Helper()
		if err := d.QueryRow(`SELECT text, qa FROM translations WHERE string_id = ? AND language = 'russian'`, id).Scan(&text, &verdict); err != nil {
			t.Fatal(err)
		}
		return text, verdict
	}
	verdicts := func(step string, wantLine int) {
		t.Helper()
		lineText, lineQA := stored(line)
		labelText, labelQA := stored(label)
		if lineText != saidLine || labelText != saidLabel {
			t.Fatalf("%s: texts %q and %q", step, lineText, labelText)
		}
		if lineQA != wantLine || labelQA != 0 {
			t.Errorf("%s: dialogue %d, interface %d; want %d and 0", step, lineQA, labelQA, wantLine)
		}
	}

	// typed in the editor
	write(saidLine, saidLabel, ann)
	verdicts("save", 2)

	// brought by a file
	write("", "", ann)
	translated := strings.Replace(percentTL, `e ""`, `e "`+saidLine+`"`, 1)
	translated = strings.Replace(translated, `new ""`, `new "`+saidLabel+`"`, 1)
	importTL(t, d, pid, translated, false)
	verdicts("import", 2)

	// checked again by newer rules
	if _, err := d.Exec(`UPDATE translations SET qa = 0`); err != nil {
		t.Fatal(err)
	}
	if err := d.RecheckAll(); err != nil {
		t.Fatal(err)
	}
	verdicts("recheck", 2)

	// the source changes under the translation: a line whose original has
	// the same single % is from a game that does not format its dialogue
	importTL(t, d, pid, strings.Replace(percentTL, `"I am sure."`, `"I am 100% sure."`, 1), false)
	verdicts("source with a percent sign", 0)
	importTL(t, d, pid, percentTL, false)
	verdicts("source without one", 2)

	// written by a model
	write("", "", ann)
	if n, _, err := d.SaveMachineTranslations("russian", []MachineLine{{line, saidLine}, {label, saidLabel}}, ann); err != nil || n != 2 {
		t.Fatalf("model: %d written, %v", n, err)
	}
	verdicts("model", 2)

	// search and replace
	write("Уверена на сто", "Громкость: сто", ann)
	if n, _, err := d.ApplyReplace(pid, "russian", ReplaceOptions{Find: "сто", Replace: "100%"}, ann); err != nil || n != 2 {
		t.Fatalf("replace: %d changed, %v", n, err)
	}
	verdicts("replace", 2)

	// brought back by undoing someone's edits
	write("Уверена", "Громкость", bob)
	if n, _, err := d.RevertEdits(bob, "", ann); err != nil || n != 2 {
		t.Fatalf("revert: %d brought back, %v", n, err)
	}
	verdicts("revert", 2)

	// filled in from another project: only an interface string is, and it
	// is checked as one
	other, _ := d.CreateProject("Other")
	importTL(t, d, other, percentTL, false)
	if res, err := d.AutoFill(other, "russian", ann); err != nil || res.Memory != 1 {
		t.Fatalf("autofill: %+v, %v", res, err)
	}
	var filled int64
	if err := d.QueryRow(`SELECT id FROM strings WHERE project_id = ? AND kind = 'strings'`, other).Scan(&filled); err != nil {
		t.Fatal(err)
	}
	if text, verdict := stored(filled); text != saidLabel || verdict != 0 {
		t.Errorf("autofill: %q with verdict %d", text, verdict)
	}
}

// The release before the checks knew the percent sign stored its verdicts as
// rules "1". A database it wrote is checked again when it is opened: a line
// of dialogue it called clean is an error now.
func TestDatabaseOfTheReleaseBeforeThePercentRulesIsCheckedAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := d.CreateProject("Game")
	translated := strings.Replace(percentTL, `e ""`, `e "Уверена на 100%"`, 1)
	translated = strings.Replace(translated, `new ""`, `new "Громкость: 100%"`, 1)
	importTL(t, d, pid, translated, false)
	if _, err := d.Exec(`UPDATE translations SET qa = 0; UPDATE meta SET value = '1' WHERE key = 'qa_version'`); err != nil {
		t.Fatal(err)
	}
	d.Close()

	d, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for kind, want := range map[string]int{"dialog": 2, "strings": 0} {
		var verdict int
		if err := d.QueryRow(`SELECT t.qa FROM translations t JOIN strings s ON s.id = t.string_id WHERE s.kind = ?`, kind).Scan(&verdict); err != nil {
			t.Fatal(err)
		}
		if verdict != want {
			t.Errorf("%s: verdict %d after the upgrade, want %d", kind, verdict, want)
		}
	}
}

// A database written under rules "2" is checked again on start under rules "3":
// an added {a=...} link tag becomes an error, while a format specifier on a
// variable ([score:04d] -> [score]) stops being one.
func TestDatabaseOfVersion2IsCheckedAgainForLinksAndFormats(t *testing.T) {
	const tl = `# game/script.rpy:10
translate russian link_1:

    # e "Hello."
    e "{a=jump:secret}Привет{/a}."

# game/script.rpy:11
translate russian fmt_1:

    # e "Score: [score:04d]"
    e "Счёт: [score]"
`
	path := filepath.Join(t.TempDir(), "v2.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := d.CreateProject("Game")
	importTL(t, d, pid, tl, false)
	// simulate the verdicts rules "2" would have stored
	if _, err := d.Exec(`UPDATE translations SET qa = 1 WHERE string_id = (SELECT id FROM strings WHERE renpy_id = 'link_1');
		UPDATE translations SET qa = 2 WHERE string_id = (SELECT id FROM strings WHERE renpy_id = 'fmt_1');
		UPDATE meta SET value = '2' WHERE key = 'qa_version'`); err != nil {
		t.Fatal(err)
	}
	d.Close()

	d, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for renpyID, want := range map[string]int{"link_1": 2, "fmt_1": 0} {
		var verdict int
		if err := d.QueryRow(`SELECT t.qa FROM translations t JOIN strings s ON s.id = t.string_id WHERE s.renpy_id = ?`, renpyID).Scan(&verdict); err != nil {
			t.Fatal(err)
		}
		if verdict != want {
			t.Errorf("%s: verdict %d after upgrade from v2, want %d", renpyID, verdict, want)
		}
	}
	var ver string
	if err := d.QueryRow(`SELECT value FROM meta WHERE key = 'qa_version'`).Scan(&ver); err != nil {
		t.Fatal(err)
	}
	if ver != "3" {
		t.Errorf("qa_version = %q, want \"3\"", ver)
	}
}

func TestLikeness(t *testing.T) {
	cases := []struct {
		a, b     string
		min, max int
	}{
		{"Hello wrold.", "Hello world.", 80, 99},                                                // a typo fixed
		{"I've had a lot of thoughts.", "I have had a lot of other thoughts.", 60, 95},          // reworded
		{"Same  text", "same text", 100, 100},                                                   // case and spacing do not count
		{"It's a question I wanted to ask.", "When we come out, I spot her right away.", 0, 40}, // different lines
		{"", "", 100, 100},
		{"abc", "", 0, 0},
	}
	for _, c := range cases {
		if got := Likeness(c.a, c.b); got < c.min || got > c.max {
			t.Errorf("Likeness(%q, %q) = %d, want %d–%d", c.a, c.b, got, c.min, c.max)
		}
		if Likeness(c.a, c.b) != Likeness(c.b, c.a) {
			t.Errorf("Likeness(%q, %q) is not symmetric", c.a, c.b)
		}
	}
}

func TestCharacters(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	importTL(t, d, pid, tl+`
# game/script.rpy:30
translate russian start_d:

    # e happy "Again."
    e happy "Снова."

# game/script.rpy:31
translate russian start_e:

    # "Narrator" "Meanwhile."
    "Narrator" "Тем временем."

# game/script.rpy:32
translate russian start_f:

    # m "Hey... Umm..."
    m "Эй… Эмм…"
`, false)

	for speaker, want := range map[string]string{"m": "m", "e happy": "e", `"Narrator"`: "", "": ""} {
		if got := SpeakerCode(speaker); got != want {
			t.Errorf("SpeakerCode(%q) = %q, want %q", speaker, got, want)
		}
	}

	err := d.SaveCharacters(pid, []Character{
		{Code: "m", Name: "Мэри", Note: "главная героиня"},
		{Code: "old", Name: "Вырезанный"},
		{Code: "e"}, // nothing entered: not stored
	})
	if err != nil {
		t.Fatal(err)
	}
	sp, err := d.Speakers(pid)
	if err != nil {
		t.Fatal(err)
	}
	// e speaks three lines (two plain, one `e happy`), m one; "old" no longer speaks
	if len(sp) != 3 || sp[0].Code != "e" || sp[0].Lines != 3 || sp[0].Sample != "Hello." || sp[0].Name != "" ||
		sp[1].Code != "m" || sp[1].Lines != 1 || sp[1].Name != "Мэри" || sp[1].Note != "главная героиня" ||
		sp[2].Code != "old" || sp[2].Lines != 0 {
		t.Errorf("speakers: %+v", sp)
	}

	// clearing both fields removes the entry
	d.SaveCharacters(pid, []Character{{Code: "old"}})
	if chars, _ := d.Characters(pid); len(chars) != 1 || chars["m"].Name != "Мэри" {
		t.Errorf("characters: %+v", chars)
	}

	d.SetProjectNotes(pid, "Все на «ты».")
	if p, _ := d.ProjectByID(pid); p.Notes != "Все на «ты»." {
		t.Errorf("notes: %q", p.Notes)
	}
}

// A database created by the first version gets the new columns filled in.
func TestMigrateLegacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`
CREATE TABLE users(id INTEGER PRIMARY KEY AUTOINCREMENT, username TEXT NOT NULL UNIQUE COLLATE NOCASE, pass_hash TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'pending', created_at TEXT NOT NULL DEFAULT (datetime('now')));
CREATE TABLE projects(id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT (datetime('now')));
CREATE TABLE strings(id INTEGER PRIMARY KEY AUTOINCREMENT, project_id INTEGER NOT NULL, kind TEXT NOT NULL, renpy_id TEXT NOT NULL DEFAULT '', source_text TEXT NOT NULL DEFAULT '', speaker TEXT NOT NULL DEFAULT '', say_flags TEXT NOT NULL DEFAULT '', source_ref TEXT NOT NULL DEFAULT '', seq INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL DEFAULT (datetime('now')), updated_at TEXT NOT NULL DEFAULT (datetime('now')));
CREATE TABLE translations(string_id INTEGER NOT NULL, language TEXT NOT NULL, text TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'untranslated', updated_by INTEGER, updated_at TEXT, PRIMARY KEY(string_id, language));
INSERT INTO projects(name) VALUES('Old');
INSERT INTO strings(project_id, kind, renpy_id, source_text, source_ref) VALUES
  (1, 'dialog', 'start_a', 'Hello.', 'game/script.rpy:19'),
  (1, 'strings', '', 'Back', 'screens.rpy:95'),
  (1, 'strings', '', 'Quit', '00library.rpy:5'),
  (1, 'strings', '', 'No ref', '');
INSERT INTO translations(string_id, language, text, status) VALUES (1, 'russian', 'Раз' || char(13,10) || 'Два', 'translated');
`)
	if err != nil {
		t.Fatal(err)
	}
	raw.Close()

	for i := 0; i < 2; i++ { // migrating twice must be harmless
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		rows, _ := d.Query(`SELECT ref_file || ':' || ref_line || ':' || ref_rank FROM strings ORDER BY id`)
		for rows.Next() {
			var s string
			rows.Scan(&s)
			got = append(got, s)
		}
		rows.Close()
		if want := "script.rpy:19:0|screens.rpy:95:0|00library.rpy:5:1|:0:0"; strings.Join(got, "|") != want {
			t.Errorf("pass %d: %s", i, strings.Join(got, "|"))
		}
		if tr, _ := d.TranslationFor(1, "russian"); tr.Text != "Раз\nДва" {
			t.Errorf("CRLF not normalized: %q", tr.Text)
		}
		// the translation that was already there became the first version, once
		vs, _ := d.History(1, "russian", 10)
		if len(vs) != 1 || vs[0].Source != SourceInitial || vs[0].Text != "Раз\nДва" {
			t.Errorf("pass %d: history %+v", i, vs)
		}
		d.Close()
	}
}

// Set LOCALE_TEST_DB to a real database file to check that a copy of it
// migrates and can be read.
func TestMigrateCopyOfRealDB(t *testing.T) {
	src := os.Getenv("LOCALE_TEST_DB")
	if src == "" {
		t.Skip("LOCALE_TEST_DB not set")
	}
	dst := filepath.Join(t.TempDir(), "copy.db")
	for _, suffix := range []string{"", "-wal"} {
		in, err := os.Open(src + suffix)
		if err != nil {
			if suffix == "" {
				t.Fatal(err)
			}
			continue
		}
		out, _ := os.Create(dst + suffix)
		io.Copy(out, in)
		in.Close()
		out.Close()
	}
	d, err := Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var projects, stringsN, unfiled int
	d.QueryRow(`SELECT COUNT(*) FROM projects`).Scan(&projects)
	d.QueryRow(`SELECT COUNT(*) FROM strings`).Scan(&stringsN)
	d.QueryRow(`SELECT COUNT(*) FROM strings WHERE source_ref != '' AND ref_file = ''`).Scan(&unfiled)
	t.Logf("%d projects, %d strings", projects, stringsN)
	if unfiled != 0 {
		t.Errorf("%d strings were not migrated", unfiled)
	}
	rows, err := d.Query(`SELECT id FROM projects`)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		langs, _ := d.ListLanguages(id)
		for _, l := range langs {
			files, stats, err := d.FileStats(id, l)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := d.ListStrings(id, Filter{Lang: l, Q: "а"}, 1, 50); err != nil {
				t.Fatal(err)
			}
			t.Logf("project %d %s: %d files, %+v", id, l, len(files), stats)
		}
	}

	// what addresses are made of: every project has a name of its own, and
	// its strings are numbered from 1 without repeats (with gaps where files
	// were deleted)
	for _, id := range ids {
		p, err := d.ProjectByID(id)
		if err != nil {
			t.Fatal(err)
		}
		if again, err := d.ProjectBySlug(p.Slug); p.Slug == "" || err != nil || again.ID != id {
			t.Errorf("project %d (%q): slug %q does not lead back to it", id, p.Name, p.Slug)
		}
		var n, distinct, lo, hi int
		d.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT num), COALESCE(MIN(num),0), COALESCE(MAX(num),0)
			FROM strings WHERE project_id = ?`, id).Scan(&n, &distinct, &lo, &hi)
		if n > 0 && (distinct != n || lo < 1 || hi < n) {
			t.Errorf("project %d: %d strings numbered %d…%d, %d distinct", id, n, lo, hi, distinct)
		}
		t.Logf("project %d %q: /%s, %d strings numbered %d…%d", id, p.Name, p.Slug, n, lo, hi)
	}

	// deleting, on this copy: a file of every project, then the projects
	// themselves, until nothing of them is left
	for _, id := range ids {
		files, err := d.SourceFiles(id)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) > 0 {
			n, err := d.DeleteFile(id, files[0].File)
			if err != nil || n != files[0].Strings {
				t.Errorf("project %d: deleting %s removed %d of %d strings, err=%v", id, files[0].File, n, files[0].Strings, err)
			}
		}
		if err := d.DeleteProject(id); err != nil {
			t.Errorf("project %d: %v", id, err)
		}
	}
	for _, table := range []string{"strings", "translations", "translation_history", "machine_suggestions", "glossary", "characters", "languages", "project_members"} {
		var left int
		d.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&left)
		if left != 0 {
			t.Errorf("%s: %d rows left after every project was deleted", table, left)
		}
	}
	var users int
	d.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&users)
	if users == 0 {
		t.Error("the accounts went with the projects")
	}
}

// Migration creates the indexes that keep user edit history, edit reverts and
// per-user project lookups off full table scans.
func TestMigrationCreatesUserHistoryAndMemberIndexes(t *testing.T) {
	d := open(t)
	for _, want := range []string{"idx_history_user", "idx_members_user"} {
		var name string
		if err := d.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, want).Scan(&name); err != nil {
			t.Errorf("missing index %s: %v", want, err)
		}
	}

	// a user with many edits is listed and reverted cleanly using the index
	ann, _ := d.CreateUser("ann", "x", "admin")
	bob, _ := d.CreateUser("bob", "x", "translator")
	pid, _ := d.CreateProject("Big")
	var src strings.Builder
	for i := 1; i <= 120; i++ {
		fmt.Fprintf(&src, "# game/script.rpy:%d\ntranslate russian line_%d:\n\n    # e \"Line %d.\"\n    e \"Строка %d.\"\n\n", i, i, i, i)
	}
	importTL(t, d, pid, src.String(), false)
	rows, _, err := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 200)
	if err != nil || len(rows) != 120 {
		t.Fatalf("list: len=%d err=%v", len(rows), err)
	}
	for _, r := range rows {
		if err := d.SetTranslation(r.ID, "russian", "Порча "+r.RenpyID, "translated", bob, SourceEdit); err != nil {
			t.Fatal(err)
		}
	}
	edits, total, err := d.UserEdits(bob, "2000-01-01 00:00:00", 20)
	if err != nil || total != 120 || len(edits) != 20 {
		t.Fatalf("UserEdits: len=%d total=%d err=%v", len(edits), total, err)
	}
	reverted, left, err := d.RevertEdits(bob, "2000-01-01 00:00:00", ann)
	if err != nil || reverted != 120 || left != 0 {
		t.Fatalf("RevertEdits: reverted=%d left=%d err=%v", reverted, left, err)
	}
}
