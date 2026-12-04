package db

import (
	"fmt"
	"strings"
	"testing"
)

// count returns the number of rows a query counts.
func count(t *testing.T, d *DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := d.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// everything of a project, table by table: "strings=5 translations=3 …"
func contents(t *testing.T, d *DB, pid int64) string {
	t.Helper()
	ofStrings := ` WHERE string_id IN (SELECT id FROM strings WHERE project_id = ?)`
	var parts []string
	for _, q := range []struct{ name, query string }{
		{"strings", `SELECT COUNT(*) FROM strings WHERE project_id = ?`},
		{"translations", `SELECT COUNT(*) FROM translations` + ofStrings},
		{"history", `SELECT COUNT(*) FROM translation_history` + ofStrings},
		{"machine", `SELECT COUNT(*) FROM machine_suggestions` + ofStrings},
		{"glossary", `SELECT COUNT(*) FROM glossary WHERE project_id = ?`},
		{"characters", `SELECT COUNT(*) FROM characters WHERE project_id = ?`},
		{"languages", `SELECT COUNT(*) FROM languages WHERE project_id = ?`},
		{"members", `SELECT COUNT(*) FROM project_members WHERE project_id = ?`},
	} {
		parts = append(parts, fmt.Sprintf("%s=%d", q.name, count(t, d, q.query, pid)))
	}
	return strings.Join(parts, " ")
}

// fill gives a project a bit of everything a project can have.
func fill(t *testing.T, d *DB, pid, user int64) {
	t.Helper()
	importTL(t, d, pid, tl, false)
	first, err := d.StringByNum(pid, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetTranslation(first.ID, "russian", "Здравствуй.", "approved", user, SourceEdit); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveMachineSuggestions(first.ID, "russian", []MachineVariant{{Text: "Привет!"}}, "m", user); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveGlossary(pid, "russian", []Term{{Term: "Hello", Translation: "Привет"}}); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveCharacters(pid, []Character{{Code: "e", Name: "Эйлин"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddMember(pid, user); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteProject(t *testing.T) {
	d := open(t)
	ann, _ := d.CreateUser("ann", "x", "translator")
	gone, _ := d.CreateProject("Old Game")
	kept, _ := d.CreateProject("Game")
	fill(t, d, gone, ann)
	fill(t, d, kept, ann)
	before := contents(t, d, kept)
	if strings.Contains(before, "=0") {
		t.Fatalf("the project to compare with lacks something: %s", before)
	}

	if err := d.DeleteProject(gone); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, d, gone); got != "strings=0 translations=0 history=0 machine=0 glossary=0 characters=0 languages=0 members=0" {
		t.Errorf("left of the deleted project: %s", got)
	}
	// nothing is left without an owner either
	for _, table := range []string{"translations", "translation_history", "machine_suggestions"} {
		if n := count(t, d, `SELECT COUNT(*) FROM `+table+` WHERE string_id NOT IN (SELECT id FROM strings)`); n != 0 {
			t.Errorf("%s: %d rows of strings that are gone", table, n)
		}
	}
	if _, err := d.ProjectBySlug("Old_Game"); err == nil {
		t.Error("the deleted project is still found by its address")
	}

	// the other project and the user are as they were
	if got := contents(t, d, kept); got != before {
		t.Errorf("the other project changed:\n got %s\nwant %s", got, before)
	}
	if u, err := d.UserByID(ann); err != nil || u.Username != "ann" {
		t.Errorf("the member of the deleted project: %+v err=%v", u, err)
	}
	if list, _ := d.ListProjects(ann, true); len(list) != 1 || list[0].ID != kept {
		t.Errorf("projects left: %+v", list)
	}

	// its address is free for a new project of the same name
	again, _ := d.CreateProject("Old Game")
	if p, _ := d.ProjectByID(again); p.Slug != "Old_Game" {
		t.Errorf("slug of the new namesake: %q", p.Slug)
	}
	if err := d.DeleteProject(gone); err == nil {
		t.Error("deleting a project that is not there reports no error")
	}
}

func TestDeleteFile(t *testing.T) {
	d := open(t)
	ann, _ := d.CreateUser("ann", "x", "translator")
	pid, _ := d.CreateProject("Game")
	other, _ := d.CreateProject("Other")
	fill(t, d, pid, ann)
	fill(t, d, other, ann)
	otherBefore := contents(t, d, other)

	files := func() string {
		t.Helper()
		list, err := d.SourceFiles(pid)
		if err != nil {
			t.Fatal(err)
		}
		var parts []string
		for _, f := range list {
			parts = append(parts, fmt.Sprintf("%s:%d:%v", f.File, f.Strings, f.Engine))
		}
		return strings.Join(parts, " ")
	}
	if got := files(); got != "script.rpy:4:false renpy/common/00library.rpy:1:true" {
		t.Fatalf("files: %s", got)
	}
	// an obsolete string still belongs to its file
	second, _ := d.StringByNum(pid, 2)
	d.SetObsolete(second.ID, true)
	if got := files(); got != "script.rpy:4:false renpy/common/00library.rpy:1:true" {
		t.Errorf("files with an obsolete string: %s", got)
	}

	// a file the project does not have, and no file at all
	for _, name := range []string{"nope.rpy", ""} {
		if n, err := d.DeleteFile(pid, name); err != nil || n != 0 {
			t.Errorf("deleting %q: %d strings, err=%v", name, n, err)
		}
	}
	if n := count(t, d, `SELECT COUNT(*) FROM strings WHERE project_id = ?`, pid); n != 5 {
		t.Fatalf("strings after deleting nothing: %d", n)
	}

	n, err := d.DeleteFile(pid, "script.rpy")
	if err != nil || n != 4 {
		t.Fatalf("deleted %d strings, err=%v", n, err)
	}
	if got := files(); got != "renpy/common/00library.rpy:1:true" {
		t.Errorf("files left: %s", got)
	}
	// the strings took their translations, history and model answers along;
	// what belongs to the project as a whole stays
	if got := contents(t, d, pid); got != "strings=1 translations=1 history=1 machine=0 glossary=1 characters=1 languages=1 members=1" {
		t.Errorf("left of the project: %s", got)
	}
	if tr, _ := d.TranslationFor(count64(t, d, `SELECT id FROM strings WHERE project_id = ?`, pid), "russian"); tr.Text != "Выход" {
		t.Errorf("translation of the string that stayed: %q", tr.Text)
	}
	if got := contents(t, d, other); got != otherBefore {
		t.Errorf("the same file of another project was touched:\n got %s\nwant %s", got, otherBefore)
	}

	// numbers of deleted strings are not given out again: the file comes back
	// as new strings, numbered after everything the project ever had
	importTL(t, d, pid, tl, false)
	var nums []string
	rows, err := d.Query(`SELECT num FROM strings WHERE project_id = ? ORDER BY num`, pid)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n string
		rows.Scan(&n)
		nums = append(nums, n)
	}
	rows.Close()
	if got := strings.Join(nums, ","); got != "5,6,7,8,9" {
		t.Errorf("numbers after the file came back: %s", got)
	}
	if _, err := d.StringByNum(pid, 1); err == nil {
		t.Error("the number of a deleted string leads to a string again")
	}

	// the same when the highest numbers are the ones deleted
	if n, _ := d.DeleteFile(pid, "script.rpy"); n != 4 {
		t.Fatalf("second delete: %d strings", n)
	}
	importTL(t, d, pid, tl, false)
	if lowest := count(t, d, `SELECT MIN(num) FROM strings WHERE project_id = ? AND ref_file = 'script.rpy'`, pid); lowest != 10 {
		t.Errorf("lowest number after the second return: %d", lowest)
	}
}

func count64(t *testing.T, d *DB, query string, args ...any) int64 {
	t.Helper()
	return int64(count(t, d, query, args...))
}
