package db

import (
	"strings"
	"testing"

	"locale/internal/rpy"
)

func TestGlossary(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")

	err := d.SaveGlossary(pid, "russian", []Term{
		{Term: "Sylvie", Translation: "Сильви", Note: "не склоняется"},
		{Term: "Student Council", Translation: "студсовет"},
		{Term: "council", Translation: "совет"},
		{Term: "", Translation: "ничей"}, // no term: dropped
		{Term: "Sylvie", Translation: "Сильви", Note: "не склоняется, ударение на «и»"},
	})
	if err != nil {
		t.Fatal(err)
	}
	terms, _ := d.Glossary(pid, "russian")
	var names []string
	for _, term := range terms {
		names = append(names, term.Term)
	}
	if strings.Join(names, "|") != "council|Student Council|Sylvie" || terms[2].Note != "не склоняется, ударение на «и»" {
		t.Errorf("glossary: %+v", terms)
	}
	if other, _ := d.Glossary(pid, "english"); len(other) != 0 {
		t.Errorf("another language got the terms: %+v", other)
	}

	match := func(text string) string {
		var out []string
		for _, term := range MatchTerms(terms, text) {
			out = append(out, term.Term)
		}
		return strings.Join(out, "|")
	}
	for text, want := range map[string]string{
		"I asked Sylvie about it.":             "Sylvie",
		"SYLVIE! Wait!":                        "Sylvie", // case does not matter
		"Sylvie's bag":                         "Sylvie",
		"The student council met Sylvie.":      "Student Council|Sylvie", // the longer term, not "council" inside it
		"The council and the Student Council.": "council|Student Council",
		"She is a councillor.":                 "", // not inside another word
		"Nothing here.":                        "",
	} {
		if got := match(text); got != want {
			t.Errorf("MatchTerms(%q) = %q, want %q", text, got, want)
		}
	}

	// saving again replaces the list
	d.SaveGlossary(pid, "russian", []Term{{Term: "Eileen", Translation: "Эйлин"}})
	if terms, _ := d.Glossary(pid, "russian"); len(terms) != 1 || terms[0].Term != "Eileen" {
		t.Errorf("after replacing: %+v", terms)
	}
}

func TestReplaceIn(t *testing.T) {
	cases := []struct {
		name string
		text string
		o    ReplaceOptions
		want string
		n    int
	}{
		{"plain", "Сильвия и Сильвия.", ReplaceOptions{Find: "Сильвия", Replace: "Сильви"}, "Сильви и Сильви.", 2},
		{"any case by default", "СИЛЬВИЯ пришла.", ReplaceOptions{Find: "сильвия", Replace: "Сильви"}, "Сильви пришла.", 1},
		{"case respected on request", "СИЛЬВИЯ и Сильвия.", ReplaceOptions{Find: "Сильвия", Replace: "Сильви", MatchCase: true}, "СИЛЬВИЯ и Сильви.", 1},
		{"inside words by default", "Сильвией довольны.", ReplaceOptions{Find: "Сильви", Replace: "Силви"}, "Силвией довольны.", 1},
		{"whole words on request", "Сильвией и Сильви.", ReplaceOptions{Find: "Сильви", Replace: "Силви", WholeWord: true}, "Сильвией и Силви.", 1},
		{"variables are left alone", "Привет, [name]! Твоё name?", ReplaceOptions{Find: "name", Replace: "имя"}, "Привет, [name]! Твоё имя?", 1},
		{"tags are left alone", "{b}b{/b} и b", ReplaceOptions{Find: "b", Replace: "б", WholeWord: true}, "{b}б{/b} и б", 2},
		{"unless markup is what is searched", "Привет, [name]!", ReplaceOptions{Find: "[name]", Replace: "[player]"}, "Привет, [player]!", 1},
		{"deleting", "Ну, Сильви, ну.", ReplaceOptions{Find: ", Сильви", Replace: ""}, "Ну, ну.", 1},
		{"nothing to find", "Привет.", ReplaceOptions{Find: "пока", Replace: "до встречи"}, "Привет.", 0},
		{"same text", "Привет.", ReplaceOptions{Find: "Привет", Replace: "Привет"}, "Привет.", 0},
		{"empty search", "Привет.", ReplaceOptions{Find: "", Replace: "x"}, "Привет.", 0},
	}
	for _, c := range cases {
		after, old, new := replaceIn(c.text, c.o)
		if after != c.want || len(old) != c.n || len(new) != c.n {
			t.Errorf("%s: got %q (%d), want %q (%d)", c.name, after, len(old), c.want, c.n)
		}
		for i := range old {
			if !strings.EqualFold(c.text[old[i].Start:old[i].End], c.o.Find) || after[new[i].Start:new[i].End] != c.o.Replace {
				t.Errorf("%s: spans point at %q and %q", c.name, c.text[old[i].Start:old[i].End], after[new[i].Start:new[i].End])
			}
		}
	}
}

func TestApplyReplace(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	uid, _ := d.CreateUser("ann", "x", "admin")
	entries, _ := rpy.Parse("x.rpy", []byte(`# game/script.rpy:1
translate russian r_1:

    # s "Hi, [name]!"
    s "Привет от Сильвии, [name]!"

# game/script.rpy:2
translate russian r_2:

    # m "Sylvie is here."
    m "Сильвия здесь."

# game/other.rpy:3
translate russian r_3:

    # m "Sylvie?"
    m "Сильвия?"

# game/script.rpy:4
translate russian r_4:

    # m "Bye."
    m "Пока."
`))
	if _, err := d.ImportEntries(pid, entries, false, uid); err != nil {
		t.Fatal(err)
	}
	rows, _, _ := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 50)
	byID := map[string]int64{}
	for _, r := range rows {
		byID[r.RenpyID] = r.ID
	}
	d.SetTranslation(byID["r_2"], "russian", "Сильвия здесь.", "approved", uid, SourceEdit)
	d.SetObsolete(byID["r_3"], true)

	// preview: living strings of the chosen file only
	o := ReplaceOptions{Find: "Сильвия", Replace: "Сильви", File: "script.rpy"}
	hits, err := d.FindReplace(pid, "russian", o)
	if err != nil || len(hits) != 1 || hits[0].RenpyID != "r_2" || hits[0].After != "Сильви здесь." || hits[0].Count != 1 {
		t.Fatalf("preview: %+v err=%v", hits, err)
	}
	if tr, _ := d.TranslationFor(byID["r_2"], "russian"); tr.Text != "Сильвия здесь." {
		t.Errorf("the preview changed something: %q", tr.Text)
	}

	n, occ, err := d.ApplyReplace(pid, "russian", o, uid)
	if err != nil || n != 1 || occ != 1 {
		t.Fatalf("apply: %d translations, %d occurrences, err=%v", n, occ, err)
	}
	// the text changed, the approval stayed, the history has the change and who made it
	tr, _ := d.TranslationFor(byID["r_2"], "russian")
	if tr.Text != "Сильви здесь." || tr.Status != "approved" || tr.UpdatedByName != "ann" {
		t.Errorf("after replace: %+v", tr)
	}
	vs, _ := d.History(byID["r_2"], "russian", 10)
	if vs[0].Source != SourceReplace || vs[0].Text != "Сильви здесь." || vs[0].Status != "approved" || vs[1].Text != "Сильвия здесь." {
		t.Errorf("history: %+v", vs)
	}
	// obsolete strings and other files were not touched
	if tr, _ := d.TranslationFor(byID["r_3"], "russian"); tr.Text != "Сильвия?" {
		t.Errorf("an obsolete string was changed: %q", tr.Text)
	}

	// a replacement that breaks markup shows in the checks at once
	d.ApplyReplace(pid, "russian", ReplaceOptions{Find: "[name]", Replace: "[имя]"}, uid)
	if e, _, _ := d.IssueCounts(pid, "russian", ""); e != 1 {
		t.Errorf("errors after a bad replace: %d", e)
	}
	// a replacement that would leave a translation empty is not made
	if n, _, _ := d.ApplyReplace(pid, "russian", ReplaceOptions{Find: "Пока.", Replace: ""}, uid); n != 0 {
		t.Errorf("a translation was emptied by a replace")
	}
}

// FindReplace pre-filtering keeps case-insensitive Cyrillic, case-sensitive
// and whole-word searches exact while skipping non-matching lines.
func TestFindReplacePrefilter(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	uid, _ := d.CreateUser("ann", "x", "admin")
	entries, _ := rpy.Parse("script.rpy", []byte(`# game/script.rpy:1
translate russian p_1:

    # e "One"
    e "Ёжик и ёлка."

# game/script.rpy:2
translate russian p_2:

    # e "Two"
    e "Просто текст без совпадений."

# game/script.rpy:3
translate russian p_3:

    # e "Three"
    e "Встретил ЁЖИКА вчера."
`))
	if _, err := d.ImportEntries(pid, entries, false, uid); err != nil {
		t.Fatal(err)
	}

	hits, err := d.FindReplace(pid, "russian", ReplaceOptions{Find: "ёжик", Replace: "еж"})
	if err != nil || len(hits) != 2 {
		t.Fatalf("case-insensitive Cyrillic: %+v err=%v", hits, err)
	}
	hits, err = d.FindReplace(pid, "russian", ReplaceOptions{Find: "ёжик", Replace: "еж", MatchCase: true})
	if err != nil || len(hits) != 0 {
		t.Fatalf("case-sensitive mismatch: %+v err=%v", hits, err)
	}
	hits, err = d.FindReplace(pid, "russian", ReplaceOptions{Find: "Ёжик", Replace: "Еж", MatchCase: true, WholeWord: true})
	if err != nil || len(hits) != 1 || hits[0].RenpyID != "p_1" || hits[0].After != "Еж и ёлка." {
		t.Fatalf("case-sensitive whole word: %+v err=%v", hits, err)
	}
}
