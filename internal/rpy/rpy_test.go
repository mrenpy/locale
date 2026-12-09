package rpy

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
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

// A file full of blank lines must not allocate a slice of millions of strings.
func TestParseManyNewlinesUsesBoundedMemory(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(bytes.Repeat([]byte("\n"), 4<<20))
	buf.WriteString("# game/script.rpy:1\ntranslate russian tail_1:\n\n    # e \"Hi.\"\n    e \"Привет.\"\n")
	data := buf.Bytes()

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := Parse("newlines.rpy", data)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Target != "Привет." {
		t.Fatalf("entries after newlines: %+v", got)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 4<<20 {
		t.Errorf("Parse allocated %d bytes for 4 MB of newlines, want under 4 MB", allocated)
	}
}

// Single-line triple-quoted literals parse cleanly; unclosed or multiline ones
// are skipped without leaking trailing quotes into SayFlags or Speaker.
func TestTripleQuotedStrings(t *testing.T) {
	src := `# game/script.rpy:10
translate russian tq_dialog:

    # e """Hello "world"!""" with vpunch
    e """Привет "мир"!""" with vpunch

# game/script.rpy:11
translate russian tq_single:

    # e '''It\'s fine'''
    e '''Всё \'ок\''''

# game/script.rpy:12
translate russian tq_narrator:

    # """Narration."""
    """Повествование."""

# game/script.rpy:13
translate russian tq_escaped:

    # e """a \"\"\" b \\"""
    e """а \"\"\" б \\"""

# game/script.rpy:14
translate russian tq_multiline_tr:

    # e "One line."
    e """Первая
    вторая"""

# game/script.rpy:15
translate russian tq_multiline_both:

    # e """Original
    # second"""
    e """Перевод
    вторая"""

translate russian strings:

    # screens.rpy:1
    old """Start "game\"""" # note
    new """Начать "игру\"""" # note

    # screens.rpy:2
    old '''Quit'''
    new '''Выход'''

    # screens.rpy:3
    old "Broken new"
    new """unclosed
    second"""

    # screens.rpy:4
    old """unclosed old
    second"""
    new "ignored"
`
	got, err := Parse("triple.rpy", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Kind: KindDialog, Lang: "russian", RenpyID: "tq_dialog", Source: `Hello "world"!`, Target: `Привет "мир"!`, Speaker: "e", SayFlags: "with vpunch", SourceRef: "game/script.rpy:10", Seq: 0, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "tq_single", Source: `It's fine`, Target: `Всё 'ок'`, Speaker: "e", SourceRef: "game/script.rpy:11", Seq: 1, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "tq_narrator", Source: "Narration.", Target: "Повествование.", SourceRef: "game/script.rpy:12", Seq: 2, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "tq_escaped", Source: `a """ b \`, Target: `а """ б \`, Speaker: "e", SourceRef: "game/script.rpy:13", Seq: 3, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "tq_multiline_tr", Source: "One line.", Speaker: "e", SourceRef: "game/script.rpy:14", Seq: 4, HasTarget: false},
		{Kind: KindStrings, Lang: "russian", Source: `Start "game"`, Target: `Начать "игру"`, SourceRef: "screens.rpy:1", Seq: 5, HasTarget: true},
		{Kind: KindStrings, Lang: "russian", Source: "Quit", Target: "Выход", SourceRef: "screens.rpy:2", Seq: 6, HasTarget: true},
		{Kind: KindStrings, Lang: "russian", Source: "Broken new", SourceRef: "screens.rpy:3", Seq: 7, HasTarget: false},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d\n%+v", len(got), len(want), got)
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("entry %d:\n got %+v\nwant %+v", i, got[i], want[i])
		}
	}
	// exported output must round-trip cleanly with valid Ren'Py syntax
	out := Export(got, "russian")
	again, err := Parse("export.rpy", []byte(out))
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != len(want) {
		t.Fatalf("round trip: got %d entries, want %d\n%s", len(again), len(want), out)
	}
	for i, e := range again {
		if strings.Contains(e.SayFlags, `"`) || strings.Contains(e.Speaker, `""`) {
			t.Errorf("entry %d leaked quotes into metadata: speaker=%q flags=%q", i, e.Speaker, e.SayFlags)
		}
	}
}

// Python and Ren'Py reject source files containing raw NUL bytes.
func TestExportNeverEmitsRawNUL(t *testing.T) {
	if got := escapeSay("a\x00b"); strings.Contains(got, "\x00") || got != "ab" {
		t.Errorf("escapeSay with NUL: %q", got)
	}
	if got := escapeStr("a\x00b"); strings.Contains(got, "\x00") {
		t.Errorf("escapeStr emitted raw NUL: %q", got)
	}
	out := Export([]Entry{
		{Kind: KindDialog, Lang: "russian", RenpyID: "d_1", Source: "Hi\x00.", Target: "При\x00вет.", Speaker: "e", HasTarget: true},
		{Kind: KindStrings, Lang: "russian", Source: "Key\x001", Target: "Знач\x001", HasTarget: true},
	}, "russian")
	if strings.Contains(out, "\x00") {
		t.Errorf("Export emitted raw NUL byte:\n%q", out)
	}
}

// \UXXXXXXXX and \xNN escapes decode cleanly in both say statements and strings
// blocks; quoted speakers may carry sprite attributes; trailing non-say
// statements inside a dialogue block do not drop the translation.
func TestExtraEscapesStringSpeakerAttrsAndTrailingStmts(t *testing.T) {
	if got := unescapeSay(`Hi \U0001f60a!\x20Next`); got != "Hi 😊! Next" {
		t.Errorf("unescapeSay(\\U/\\x) = %q, want %q", got, "Hi 😊! Next")
	}
	if got := unescapeStr(`Hi \U0001f60a!\x20Next`); got != "Hi 😊! Next" {
		t.Errorf("unescapeStr(\\U/\\x) = %q, want %q", got, "Hi 😊! Next")
	}

	src := `# game/script.rpy:1
translate russian quoted_attr:

    # "Sylvie" happy "Hello!" with vpunch
    "Сильви" happy "Привет!" with vpunch

# game/script.rpy:2
translate russian quoted_multi_attr:

    # "Sylvie" @ happy -sad "Wait."
    "Сильви" @ happy -sad "Подожди."

# game/script.rpy:3
translate russian narrator_with_quoted:

    # "Plain line." with "dissolve"
    "Обычная строка." with "dissolve"

# game/script.rpy:4
translate russian narrator_comment_quoted:

    # "Plain line." # comment "not text"
    "Обычная строка." # comment "not text"

# game/script.rpy:5
translate russian trailing_code:

    # voice "v/1.ogg"
    # e "Nice to meet you."
    voice "v/1.ogg"
    e "Приятно познакомиться."
    $ met = True

# game/script.rpy:6
translate russian trailing_nvl:

    # e "Last line."
    e "Последняя строка."
    nvl clear

# game/script.rpy:7
translate russian emoji_say:

    # e "Smile \U0001f60a\x20!"
    e "Улыбка \U0001f60a\x20!"

translate russian strings:

    # screens.rpy:1
    old "Smile \U0001f60a\x20!"
    new "Улыбка \U0001f60a\x20!"
`
	got, err := Parse("extra.rpy", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Kind: KindDialog, Lang: "russian", RenpyID: "quoted_attr", Source: "Hello!", Target: "Привет!", Speaker: `"Сильви" happy`, SayFlags: "with vpunch", SourceRef: "game/script.rpy:1", Seq: 0, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "quoted_multi_attr", Source: "Wait.", Target: "Подожди.", Speaker: `"Сильви" @ happy -sad`, SourceRef: "game/script.rpy:2", Seq: 1, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "narrator_with_quoted", Source: "Plain line.", Target: "Обычная строка.", SayFlags: `with "dissolve"`, SourceRef: "game/script.rpy:3", Seq: 2, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "narrator_comment_quoted", Source: "Plain line.", Target: "Обычная строка.", SayFlags: `# comment "not text"`, SourceRef: "game/script.rpy:4", Seq: 3, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "trailing_code", Source: "Nice to meet you.", Target: "Приятно познакомиться.", Speaker: "e", Pre: `voice "v/1.ogg"`, SourceRef: "game/script.rpy:5", Seq: 4, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "trailing_nvl", Source: "Last line.", Target: "Последняя строка.", Speaker: "e", SourceRef: "game/script.rpy:6", Seq: 5, HasTarget: true},
		{Kind: KindDialog, Lang: "russian", RenpyID: "emoji_say", Source: "Smile 😊 !", Target: "Улыбка 😊 !", Speaker: "e", SourceRef: "game/script.rpy:7", Seq: 6, HasTarget: true},
		{Kind: KindStrings, Lang: "russian", Source: "Smile 😊 !", Target: "Улыбка 😊 !", SourceRef: "screens.rpy:1", Seq: 7, HasTarget: true},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d\n%+v", len(got), len(want), got)
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("entry %d:\n got %+v\nwant %+v", i, got[i], want[i])
		}
	}
	// round-trip must preserve emoji without doubling backslashes
	out := Export(got, "russian")
	if strings.Contains(out, `\\U`) {
		t.Errorf("export doubled backslash on \\U:\n%s", out)
	}
	again, err := Parse("export.rpy", []byte(out))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again, want) {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v", again, want)
	}
}
