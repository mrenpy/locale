package rpy

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const sample = "\xef\xbb\xbf# game/script.rpy:19\n" + `translate russian start_915cb944:

    # "It's only the lecture."
    "Только лекция."

# game/script.rpy:21
translate russian start_attrs:

    # e happy "Wait. \ What?" with vpunch
    e happy "Стой. \ Что?" with vpunch

# game/script.rpy:23
translate russian start_named:

    # "Sylvie" "Hi \"there\"\nfriend"
    "Сильви" "Привет \"там\"\nдруг"

# game/script.rpy:25
translate russian start_voice:

    # voice "v/1.ogg"
    # s "Sure." nointeract
    voice "v/1.ogg"
    s "Конечно." nointeract

# game/script.rpy:27
translate russian start_empty:

    # m "Not yet translated"
    m ""

# game/script.rpy:29
translate russian start_noflags:

    # m "Hand-edited line" with vpunch
    "Строка без хвоста"

translate russian python:
    gui.language = "unicode"
    e "this is code, not dialogue"

translate russian style default:
    font "DejaVuSans.ttf"

translate russian strings:

    # screens.rpy:95
    old "Back"
    new "Назад"

    # screens.rpy:96
    old "It's 100%\tdone\\ok"
    new ""

    old "No translation line"

    # screens.rpy:99
    old "Last"
    new "Последний"
`

func TestParse(t *testing.T) {
	got, err := Parse("sample.rpy", []byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Kind: KindDialog, Lang: "russian", RenpyID: "start_915cb944", Source: "It's only the lecture.", Target: "Только лекция.", SourceRef: "game/script.rpy:19", Seq: 0, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "start_attrs", Source: "Wait.  What?", Target: "Стой.  Что?", Speaker: "e happy", SayFlags: "with vpunch", SourceRef: "game/script.rpy:21", Seq: 1, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "start_named", Source: "Hi \"there\"\nfriend", Target: "Привет \"там\"\nдруг", Speaker: `"Сильви"`, SourceRef: "game/script.rpy:23", Seq: 2, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "start_voice", Source: "Sure.", Target: "Конечно.", Speaker: "s", SayFlags: "nointeract", Pre: `voice "v/1.ogg"`, SourceRef: "game/script.rpy:25", Seq: 3, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "start_empty", Source: "Not yet translated", Target: "", Speaker: "m", SourceRef: "game/script.rpy:27", Seq: 4, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "start_noflags", Source: "Hand-edited line", Target: "Строка без хвоста", Speaker: "m", SayFlags: "with vpunch", SourceRef: "game/script.rpy:29", Seq: 5, HasTarget: true},
		{Kind: KindStrings, Lang: "russian", Source: "Back", Target: "Назад", SourceRef: "screens.rpy:95", Seq: 6, HasTarget: true},
		{Kind: KindStrings, Lang: "russian", Source: "It's 100%\tdone\\ok", Target: "", SourceRef: "screens.rpy:96", Seq: 7, HasTarget: true},
		{Kind: KindStrings, Lang: "russian", Source: "No translation line", Seq: 8},
		{Kind: KindStrings, Lang: "russian", Source: "Last", Target: "Последний", SourceRef: "screens.rpy:99", Seq: 9, HasTarget: true},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d\n%+v", len(got), len(want), got)
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("entry %d:\n got %+v\nwant %+v", i, got[i], want[i])
		}
	}
}

// Export followed by Parse must give back the same entries.
func TestRoundTrip(t *testing.T) {
	first, _ := Parse("sample.rpy", []byte(sample))
	var exportable []Entry
	for _, e := range first {
		if e.HasTarget {
			exportable = append(exportable, e)
		}
	}
	out := Export(exportable, "russian")
	second, err := Parse("export.rpy", []byte(out))
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != len(exportable) {
		t.Fatalf("round trip: got %d entries, want %d\n%s", len(second), len(exportable), out)
	}
	for i := range exportable {
		want := exportable[i]
		want.Seq = i
		if !reflect.DeepEqual(second[i], want) {
			t.Errorf("entry %d:\n got %+v\nwant %+v\n%s", i, second[i], want, out)
		}
	}
	// a second export must be byte-identical
	if again := Export(second, "russian"); again != out {
		t.Errorf("export is not stable:\n%s\n---\n%s", out, again)
	}
}

func TestEscapeSay(t *testing.T) {
	cases := map[string]string{
		"plain":              `plain`,
		"two  spaces":        `two \ spaces`,
		"three   spaces":     `three \ \ spaces`,
		"line\nbreak":        `line\nbreak`,
		"crlf\r\nbreak":      `crlf\nbreak`,
		`quote " slash \`:    `quote \" slash \\`,
		"tags {b}[name]{/b}": `tags {b}[name]{/b}`,
	}
	for in, want := range cases {
		if got := escapeSay(in); got != want {
			t.Errorf("escapeSay(%q) = %q, want %q", in, got, want)
		}
	}
	// Ren'Py-only escapes are normalized on the way in
	for in, want := range map[string]string{
		`a  b`:      "a b",
		`a \ b`:     "a  b",
		`\{b\}`:     "{{b}",
		`100\%`:     "100%%",
		`it\'s`:     "it's",
		`caf\u00e9`: "café",
	} {
		if got := unescapeSay(in); got != want {
			t.Errorf("unescapeSay(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTLPath(t *testing.T) {
	cases := []struct {
		file   string
		engine bool
		want   string
	}{
		{"script.rpy", false, "script.rpy"},
		{"chapters/one.rpy", false, "chapters/one.rpy"},
		{"mods/extra.rpym", false, "mods/extra.rpy"},
		{"renpy/common/00library.rpy", true, "common.rpy"},
		{"00action_file.rpy", true, "common.rpy"},
		{"", false, "other.rpy"},
		// whatever an imported file claims, the path stays inside the folder it is unpacked into
		{"../../../evil.rpy", false, "evil.rpy"},
		{"/etc/passwd", false, "etc/passwd.rpy"},
		{`C:\Windows\system32\x.rpy`, false, "C_/Windows/system32/x.rpy"},
		{"a/./b/../c.rpy", false, "a/b/c.rpy"},
		{"..", false, "other.rpy"},
		{`we?ird*.rpy`, false, "we_ird_.rpy"},
	}
	for _, c := range cases {
		got := TLPath(c.file, c.engine)
		if got != c.want {
			t.Errorf("TLPath(%q, %v) = %q, want %q", c.file, c.engine, got, c.want)
		}
		for _, part := range strings.Split(got, "/") {
			if part == "" || part == "." || part == ".." || strings.ContainsAny(got, `\:`) {
				t.Errorf("TLPath(%q) = %q is not a safe relative path", c.file, got)
			}
		}
	}
}

// The bundled sample files must survive parse → export → parse unchanged.
func TestSampleFiles(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("..", "..", "renpy", "*.rpy"))
	if len(files) == 0 {
		t.Skip("no sample files")
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		first, _ := Parse(f, data)
		if len(first) == 0 {
			t.Errorf("%s: no entries parsed", f)
			continue
		}
		second, _ := Parse(f, []byte(Export(first, "")))
		if !reflect.DeepEqual(first, second) {
			t.Errorf("%s: round trip changed entries (%d vs %d)", f, len(first), len(second))
		}
		t.Logf("%s: %d entries", filepath.Base(f), len(first))
	}
}
