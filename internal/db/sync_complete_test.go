package db

import (
	"fmt"
	"strings"
	"testing"

	"locale/internal/rpy"
)

// fileTL is a tl file with one line of dialogue per name, all from one source
// file: line "a" of intro.rpy has the id intro_a.
func fileTL(lang, file string, lines ...string) string {
	label := strings.TrimSuffix(file, ".rpy")
	var b strings.Builder
	for i, l := range lines {
		fmt.Fprintf(&b, "# game/%s:%d\ntranslate %s %s_%s:\n\n    # e \"Line %s.\"\n    e \"\"\n\n", file, i+1, lang, label, l, l)
	}
	return b.String()
}

func parseTL(t *testing.T, src string) []rpy.Entry {
	t.Helper()
	entries, err := rpy.Parse("x.rpy", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// The developer renames one file and deletes another: with a set that is the
// whole game, a sync follows both.
func TestSyncCompleteSet(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	importTL(t, d, pid, fileTL("russian", "intro.rpy", "a", "b")+fileTL("russian", "old_name.rpy", "c", "d")+
		fileTL("russian", "cut.rpy", "e")+`translate russian strings:

    # renpy/common/00library.rpy:5
    old "Quit"
    new "Выход"
`, false)
	ann, _ := d.CreateUser("ann", "x", "admin")
	c, _ := d.StringByNum(pid, 3)
	e, _ := d.StringByNum(pid, 5)
	d.SetTranslation(c.ID, "russian", "Строка c.", "translated", ann, SourceEdit)
	d.SetTranslation(e.ID, "russian", "Строка e.", "translated", ann, SourceEdit)

	files := func() string {
		t.Helper()
		list, _, err := d.FileStats(pid, "russian")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, f := range list {
			out = append(out, fmt.Sprintf("%s:%d", f.File, f.Total))
		}
		return strings.Join(out, " ")
	}
	if got := files(); got != "cut.rpy:1 intro.rpy:2 old_name.rpy:2 renpy/common/00library.rpy:1" {
		t.Fatalf("files before: %s", got)
	}

	// the new version: old_name.rpy is new_name.rpy now and lost line d,
	// cut.rpy is gone, intro.rpy is as it was. The ids did not change — the
	// file's name is no part of them.
	fresh := fileTL("fresh", "intro.rpy", "a", "b") +
		strings.ReplaceAll(fileTL("fresh", "new_name.rpy", "c"), "new_name_c:", "old_name_c:")
	set := parseTL(t, fresh)

	// without the box the two files that left the game are merely reported
	res, err := d.SyncSources(pid, set, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Obsoleted != 0 || len(res.Retired) != 0 || strings.Join(res.Untouched, ",") != "cut.rpy,old_name.rpy,renpy/common/00library.rpy" {
		t.Errorf("partial sync: %+v", res)
	}
	// line c has moved to the new name by itself, with its translation
	if got := files(); got != "cut.rpy:1 intro.rpy:2 new_name.rpy:1 old_name.rpy:1 renpy/common/00library.rpy:1" {
		t.Errorf("files after a partial sync: %s", got)
	}
	if s, _ := d.StringByID(c.ID); s.RefFile != "new_name.rpy" || s.Obsolete {
		t.Errorf("the renamed file's line: %+v", s)
	}
	if tr, _ := d.TranslationFor(c.ID, "russian"); tr.Text != "Строка c." {
		t.Errorf("its translation: %q", tr.Text)
	}

	// with it, what is left under names the game no longer has becomes obsolete;
	// Ren'Py's own strings are not the game's files and stay
	res, err = d.SyncSources(pid, set, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Refused || res.Obsoleted != 2 || strings.Join(res.Retired, ",") != "cut.rpy,old_name.rpy" ||
		strings.Join(res.Untouched, ",") != "renpy/common/00library.rpy" {
		t.Errorf("complete sync: %+v", res)
	}
	if got := files(); got != "intro.rpy:2 new_name.rpy:1 renpy/common/00library.rpy:1" {
		t.Errorf("files after a complete sync: %s", got)
	}
	// obsolete, not deleted: the translation of the cut line is still there
	if s, _ := d.StringByID(e.ID); !s.Obsolete {
		t.Errorf("the cut file's line is not obsolete")
	}
	if tr, _ := d.TranslationFor(e.ID, "russian"); tr.Text != "Строка e." {
		t.Errorf("translation of the cut line: %q", tr.Text)
	}

	// the file comes back in a later version: so do its strings
	res, _ = d.SyncSources(pid, parseTL(t, fresh+fileTL("fresh", "cut.rpy", "e")), true)
	if s, _ := d.StringByID(e.ID); s.Obsolete || res.Revived != 1 || len(res.Retired) != 0 {
		t.Errorf("the file that came back: obsolete=%v, %+v", s.Obsolete, res)
	}
}

// A set that lacks most of the project is a partial upload, whatever the box says.
func TestSyncRefusesAPartialSetCalledComplete(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	var all string
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		all += fileTL("russian", "file_"+name+".rpy", name)
	}
	importTL(t, d, pid, all, false)

	// one file of eight, said to be the whole game
	one := parseTL(t, fileTL("fresh", "file_a.rpy", "a"))
	res, err := d.SyncSources(pid, one, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Refused || len(res.Retired) != 7 || res.Obsoleted != 0 {
		t.Errorf("result: %+v", res)
	}
	if n, _ := d.ObsoleteCount(pid, ""); n != 0 {
		t.Errorf("strings marked obsolete by a refused sync: %d", n)
	}
	// the same set without the claim is an ordinary partial sync
	if res, _ := d.SyncSources(pid, one, false); res.Refused || len(res.Untouched) != 7 {
		t.Errorf("partial: %+v", res)
	}

	// a game that really dropped a few files is believed: three of eight here
	most := ""
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		most += fileTL("fresh", "file_"+name+".rpy", name)
	}
	res, _ = d.SyncSources(pid, parseTL(t, most), true)
	if res.Refused || strings.Join(res.Retired, ",") != "file_f.rpy,file_g.rpy,file_h.rpy" || res.Obsoleted != 3 {
		t.Errorf("three files dropped: %+v", res)
	}
}

// Even in a small project (2-6 files), a set marked complete that drops more
// than half the files is refused instead of marking most of the game obsolete.
func TestSyncRefusesSmallProjectPartialSetCalledComplete(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Small")
	var all string
	for _, name := range []string{"a", "b", "c", "d"} {
		all += fileTL("russian", "file_"+name+".rpy", name)
	}
	importTL(t, d, pid, all, false)

	// one file of four (75% missing) with complete=true must be refused
	one := parseTL(t, fileTL("fresh", "file_a.rpy", "a"))
	res, err := d.SyncSources(pid, one, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Refused || len(res.Retired) != 3 || res.Obsoleted != 0 {
		t.Errorf("1 of 4 complete sync: %+v, want Refused with 3 retired", res)
	}
	if n, _ := d.ObsoleteCount(pid, ""); n != 0 {
		t.Errorf("strings marked obsolete by refused sync: %d", n)
	}

	// two of four (50% missing) is still allowed when retiring files
	two := parseTL(t, fileTL("fresh", "file_a.rpy", "a")+fileTL("fresh", "file_b.rpy", "b"))
	res, err = d.SyncSources(pid, two, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Refused || len(res.Retired) != 2 || res.Obsoleted != 2 {
		t.Errorf("2 of 4 complete sync: %+v", res)
	}
}
