package db

import (
	"strings"
	"testing"
)

func TestMachineTranslations(t *testing.T) {
	d := open(t)
	ann, _ := d.CreateUser("ann", "x", "admin")
	pid, _ := d.CreateProject("Game")
	importTL(t, d, pid, tl, false) // "Hello." and two interface strings are translated; two lines are not

	// the file as a model is shown it: in script order, with what is translated
	rows, err := d.FileStrings(pid, "russian", "script.rpy")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, r.SourceText+"="+r.Text)
	}
	if s := strings.Join(got, " | "); s != "Hello.=Привет. | Placeholder copy.= | Go left=Налево | Empty one.=" {
		t.Fatalf("file: %s", s)
	}
	hello, placeholder, empty := rows[0], rows[1], rows[3]

	machine := func() string {
		t.Helper()
		list, _, err := d.ListStrings(pid, Filter{Lang: "russian", Status: StatusMachine}, 1, 50)
		if err != nil {
			t.Fatal(err)
		}
		var texts []string
		for _, r := range list {
			if !r.Machine {
				t.Errorf("%q is listed as the model's but not marked so", r.Text)
			}
			texts = append(texts, r.Text)
		}
		return strings.Join(texts, " | ")
	}
	if got := machine(); got != "" {
		t.Errorf("the model's translations before there are any: %s", got)
	}

	// the model's answer: a line a person has translated is left alone, and so
	// is a string that is no longer there
	written, gone, err := d.SaveMachineTranslations("russian", []MachineLine{
		{StringID: hello.ID, Text: "Здравствуй."},
		{StringID: placeholder.ID, Text: "Текст-заглушка."},
		{StringID: empty.ID, Text: "Пустая {b}строка."},
		{StringID: 9999, Text: "Ничья."},
		{StringID: placeholder.ID, Text: ""},
	}, ann)
	if err != nil || written != 2 || gone != 1 {
		t.Fatalf("written %d, gone %d, err=%v", written, gone, err)
	}
	if tr, _ := d.TranslationFor(hello.ID, "russian"); tr.Text != "Привет." || tr.Machine {
		t.Errorf("a person's translation was touched: %+v", tr)
	}
	tr, _ := d.TranslationFor(placeholder.ID, "russian")
	if tr.Text != "Текст-заглушка." || tr.Status != "translated" || !tr.Machine || tr.UpdatedByName != "ann" {
		t.Errorf("the model's translation: %+v", tr)
	}
	// it is checked like any other: an unclosed tag is an error
	if errs, _, _ := d.IssueCounts(pid, "russian", ""); errs != 1 {
		t.Errorf("errors among the model's translations: %d", errs)
	}
	if vs, _ := d.History(placeholder.ID, "russian", 10); len(vs) != 1 || vs[0].Source != SourceMachine || vs[0].User != "ann" {
		t.Errorf("history: %+v", vs)
	}
	if got := machine(); got != "Текст-заглушка. | Пустая {b}строка." {
		t.Errorf("the model's translations: %s", got)
	}
	for file, want := range map[string]int{"": 2, "script.rpy": 2, "renpy/common/00library.rpy": 0} {
		if n, _ := d.MachineCount(pid, "russian", file); n != want {
			t.Errorf("count in %q: %d, want %d", file, n, want)
		}
	}
	// they count as translated
	if _, stats, _ := d.FileStats(pid, "russian"); stats.Translated != 5 {
		t.Errorf("translated: %d", stats.Translated)
	}

	// a second run has nothing to add to them
	if written, _, _ := d.SaveMachineTranslations("russian", []MachineLine{{StringID: placeholder.ID, Text: "Иначе."}}, ann); written != 0 {
		t.Errorf("a translation was written over: %d", written)
	}

	// a replacement over the project changes the text, not whose it is
	if n, _, err := d.ApplyReplace(pid, "russian", ReplaceOptions{Find: "заглушка", Replace: "затычка"}, ann); err != nil || n != 1 {
		t.Fatalf("replace: %d err=%v", n, err)
	}
	if tr, _ := d.TranslationFor(placeholder.ID, "russian"); tr.Text != "Текст-затычка." || !tr.Machine {
		t.Errorf("after a replacement: %+v", tr)
	}

	// once a person approves or edits it, the translation is theirs
	d.SetTranslation(placeholder.ID, "russian", "Текст-затычка.", "approved", ann, SourceEdit)
	if tr, _ := d.TranslationFor(placeholder.ID, "russian"); tr.Machine || tr.Status != "approved" {
		t.Errorf("after approval: %+v", tr)
	}
	d.SetTranslation(empty.ID, "russian", "Пустая {b}строка.{/b}", "translated", ann, SourceEdit)
	if got := machine(); got != "" {
		t.Errorf("the model's translations after people went over them: %s", got)
	}

	// an obsolete string is not written to, nor counted
	d.SetTranslation(empty.ID, "russian", "", "translated", ann, SourceEdit)
	d.SetObsolete(empty.ID, true)
	if written, gone, _ := d.SaveMachineTranslations("russian", []MachineLine{{StringID: empty.ID, Text: "Пусто."}}, ann); written != 0 || gone != 1 {
		t.Errorf("an obsolete string: written %d, gone %d", written, gone)
	}

	// an import that replaces translations takes the mark off
	other, _ := d.CreateProject("Other")
	importTL(t, d, other, tl, false)
	rows, _ = d.FileStrings(other, "russian", "script.rpy")
	d.SaveMachineTranslations("russian", []MachineLine{{StringID: rows[1].ID, Text: "От модели."}}, 0)
	if n, _ := d.MachineCount(other, "russian", ""); n != 1 {
		t.Fatalf("count before the import: %d", n)
	}
	importTL(t, d, other, strings.Replace(tl, `e "Placeholder copy."`+"\n\n# game/script.rpy:20", `e "Из файла."`+"\n\n# game/script.rpy:20", 1), true)
	if tr, _ := d.TranslationFor(rows[1].ID, "russian"); tr.Text != "Из файла." || tr.Machine {
		t.Errorf("after an overwriting import: %+v", tr)
	}
}

// Search-and-replace over a model's translation keeps the machine flag in
// translation_history as well as in translations, so undoing a person's later
// edit brings the line back to the "От модели" tab.
func TestReplacePreservesMachineFlagAcrossRevert(t *testing.T) {
	d := open(t)
	ann, _ := d.CreateUser("ann", "x", "admin")
	bob, _ := d.CreateUser("bob", "x", "translator")
	pid, _ := d.CreateProject("Game")
	importTL(t, d, pid, tl, false)
	rows, err := d.FileStrings(pid, "russian", "script.rpy")
	if err != nil {
		t.Fatal(err)
	}
	placeholder := rows[1]

	if n, _, err := d.SaveMachineTranslations("russian", []MachineLine{{StringID: placeholder.ID, Text: "Текст-заглушка."}}, ann); err != nil || n != 1 {
		t.Fatalf("model: %d, %v", n, err)
	}
	if n, _, err := d.ApplyReplace(pid, "russian", ReplaceOptions{Find: "заглушка", Replace: "затычка"}, ann); err != nil || n != 1 {
		t.Fatalf("replace: %d, %v", n, err)
	}
	if err := d.SetTranslation(placeholder.ID, "russian", "Правка боба.", "translated", bob, SourceEdit); err != nil {
		t.Fatal(err)
	}
	if n, _, err := d.RevertEdits(bob, "", ann); err != nil || n != 1 {
		t.Fatalf("revert: %d, %v", n, err)
	}
	tr, err := d.TranslationFor(placeholder.ID, "russian")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Text != "Текст-затычка." || !tr.Machine {
		t.Errorf("after revert of edit over replaced machine translation: %+v, want Text=%q Machine=true", tr, "Текст-затычка.")
	}
	if n, _ := d.MachineCount(pid, "russian", ""); n != 1 {
		t.Errorf("MachineCount after revert = %d, want 1", n)
	}
}
