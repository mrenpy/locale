package web

import (
	"archive/zip"
	"bytes"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"locale/internal/rpy"
)

// key identifies a translation the way Ren'Py does.
func key(e rpy.Entry) string {
	if e.Kind == rpy.KindDialog {
		return "id:" + e.RenpyID
	}
	return "old:" + e.Source
}

// The archive must put every translation back into the file of game/tl/ it
// came from: unpacked over the folder, it then replaces files one for one.
// The sample files are a real tl folder, so they are the reference.
func TestExportArchiveMatchesTLFolder(t *testing.T) {
	samples, _ := filepath.Glob(filepath.Join("..", "..", "renpy", "*.rpy"))
	if len(samples) == 0 {
		t.Skip("no sample files")
	}
	a := newApp(t, nil)
	a.post("/new", url.Values{"name": {"The Question"}})

	original := map[string]map[string]bool{} // file -> keys it holds
	upload := map[string]string{}
	for _, path := range samples {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(path)
		upload[name] = string(data)
		original[name] = map[string]bool{}
		entries, _ := rpy.Parse(name, data)
		for _, e := range entries {
			original[name][key(e)] = true
		}
	}
	a.upload(a.client, "/The_Question/import", upload)

	resp, err := a.client.Get(a.url + "/The_Question/russian/export?format=zip")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "application/zip" || !strings.Contains(resp.Header.Get("Content-Disposition"), "The_Question_russian_tl.zip") {
		t.Fatalf("headers: %q %q", ct, resp.Header.Get("Content-Disposition"))
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}

	var names []string
	seen := map[string]string{} // key -> file
	total := 0
	for _, f := range zr.File {
		names = append(names, f.Name)
		dir, name, _ := strings.Cut(f.Name, "/")
		if dir != "russian" {
			t.Errorf("%s is not inside the language folder", f.Name)
		}
		rc, _ := f.Open()
		data, _ := io.ReadAll(rc)
		rc.Close()
		entries, _ := rpy.Parse(name, data)
		if len(entries) == 0 {
			t.Errorf("%s holds no translations", f.Name)
		}
		stringsBegan := false
		for _, e := range entries {
			total++
			// (an empty Target is fine: `new ""` in the game's files is kept as it was)
			if e.Lang != "russian" {
				t.Errorf("%s: unexpected entry %+v", f.Name, e)
			}
			if other, dup := seen[key(e)]; dup {
				t.Errorf("%q is in both %s and %s: Ren'Py would refuse to start", key(e), other, f.Name)
			}
			seen[key(e)] = f.Name
			if !original[name][key(e)] {
				t.Errorf("%q went to %s, but the game keeps it in another file", key(e), name)
			}
			// dialogue first, then the strings block
			if e.Kind == rpy.KindStrings {
				stringsBegan = true
			} else if stringsBegan {
				t.Errorf("%s: dialogue after the strings block", f.Name)
			}
		}
	}
	sort.Strings(names)
	if got := strings.Join(names, " "); got != "russian/common.rpy russian/options.rpy russian/screens.rpy russian/script.rpy" {
		t.Errorf("files: %s", got)
	}

	// nothing is lost: every string of the project is in one of the files
	if _, stats, _ := a.db.FileStats(2, "russian"); total != stats.Total || total == 0 {
		t.Errorf("archive holds %d translations, the project %d strings", total, stats.Total)
	}
}

// File names taken from imported files must not let the archive write
// outside the folder it is unpacked into.
func TestExportArchiveKeepsInsideFolder(t *testing.T) {
	a := newApp(t, nil)
	a.post("/new", url.Values{"name": {"Evil"}})
	a.upload(a.client, "/Evil/import", map[string]string{"x.rpy": `# game/../../../outside.rpy:1
translate russian a_1:

    # "Hello."
    "Привет."

translate russian strings:

    # C:\Windows\x.rpy:3
    old "Back"
    new "Назад"
`})
	resp, err := a.client.Get(a.url + "/Evil/russian/export?format=zip")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 2 {
		t.Fatalf("files: %d", len(zr.File))
	}
	for _, f := range zr.File {
		if !strings.HasPrefix(f.Name, "russian/") || strings.Contains(f.Name, "..") || strings.ContainsAny(f.Name, `\:`) {
			t.Errorf("unsafe path in the archive: %q", f.Name)
		}
	}
}

// A template as Ren'Py generates it with empty placeholders, partly translated.
const templateTL = `# game/script.rpy:10
translate russian start_a:

    # s "Hi there! How was class?"
    s "Привет! Как прошли занятия?"

# game/script.rpy:12
translate russian start_b:

    # m "Hey... {i}Umm{/i}..."
    m ""

# game/script.rpy:14
translate russian start_c:

    # "She said \"no\"."
    ""

translate russian strings:

    # game/script.rpy:20
    old "Go left"
    new ""

    # game/script.rpy:22
    old "Go right"
    new "Направо"
`

// A file of the same game that nobody has started on.
const untouchedTL = `# game/ending.rpy:3
translate russian end_a:

    # s "Goodbye."
    s ""
`

// What is not translated yet is exported with the original text: a game
// tested half-translated must show the original there, not blank lines.
func TestExportFillsUntranslatedWithOriginal(t *testing.T) {
	a := newApp(t, nil)
	a.post("/new", url.Values{"name": {"Half"}})
	a.upload(a.client, "/Half/import", map[string]string{"script.rpy": templateTL, "ending.rpy": untouchedTL})

	resp, err := a.client.Get(a.url + "/Half/russian/export?format=zip")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		data, _ := io.ReadAll(rc)
		rc.Close()
		files[strings.TrimPrefix(f.Name, "russian/")] = string(data)
	}
	// the file nothing is translated in is there too: unpacked over game/tl,
	// it takes the place of the template with its empty lines
	if len(files) != 2 || files["script.rpy"] == "" || files["ending.rpy"] == "" {
		t.Fatalf("files in the archive: %d", len(files))
	}
	for name, wants := range map[string][]string{
		"script.rpy": {
			"    s \"Привет! Как прошли занятия?\"\n",
			"    m \"Hey... {i}Umm{/i}...\"\n",
			"    \"She said \\\"no\\\".\"\n",
			"    old \"Go left\"\n    new \"Go left\"\n",
			"    old \"Go right\"\n    new \"Направо\"\n",
		},
		"ending.rpy": {"    s \"Goodbye.\"\n"},
	} {
		for _, want := range wants {
			if !strings.Contains(files[name], want) {
				t.Errorf("%s lacks %q:\n%s", name, want, files[name])
			}
		}
		entries, _ := rpy.Parse(name, []byte(files[name]))
		for _, e := range entries {
			if e.Target == "" {
				t.Errorf("%s: %s is exported empty", name, key(e))
			}
		}
	}
	// a file downloaded alone says the same as in the archive
	if one := a.get("/Half/russian/export?format=rpy&tl=script.rpy"); one != files["script.rpy"] {
		t.Errorf("script.rpy alone differs from the archive's:\n%s", one)
	}

	// in locale itself nothing became translated by this…
	if _, stats, _ := a.db.FileStats(2, "russian"); stats.Total != 6 || stats.Translated != 2 {
		t.Errorf("progress of the project: %+v", stats)
	}
	// …nor does it when the export is read back: a copy of the original is not a translation
	a.post("/new", url.Values{"name": {"Again"}})
	a.upload(a.client, "/Again/import", files)
	if _, stats, _ := a.db.FileStats(3, "russian"); stats.Total != 6 || stats.Translated != 2 {
		t.Errorf("progress after reading the export back: %+v", stats)
	}
	var filled int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM translations t JOIN strings s ON s.id = t.string_id
		WHERE s.project_id = 3 AND t.text != '' AND s.renpy_id IN ('start_b', 'start_c', 'end_a')`).Scan(&filled); err != nil || filled != 0 {
		t.Errorf("untranslated lines read back as translations: %d, err=%v", filled, err)
	}
}

// unpacked is the text of a download: the files of an archive one after
// another, in the order of their names, or the body itself when it is not
// an archive.
func unpacked(raw []byte) string {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return string(raw)
	}
	files := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		data, _ := io.ReadAll(rc)
		rc.Close()
		files[f.Name] = string(data)
	}
	var b strings.Builder
	for _, name := range strings.Fields(names(files)) {
		b.WriteString(files[name])
	}
	return b.String()
}

// exported is what the archive of a language says, all its files together.
func (a *app) exported(path string) string {
	a.t.Helper()
	return unpacked([]byte(a.get(path)))
}

// A file of the game in a folder of its own, nothing translated in it yet.
const chapterTL = `# game/chapters/ending.rpy:3
translate russian end_a:

    # s "Goodbye."
    s ""
`

// Strings of Ren'Py itself, from two of its files.
const engineTL = `translate russian strings:

    # renpy/common/00gui.rpy:10
    old "Yes"
    new "Да"

    # renpy/common/00preferences.rpy:20
    old "Display"
    new ""
`

// One file of game/tl/<lang>/ downloads alone, under the name Ren'Py gives
// it there, with its own strings and no others. Ren'Py's own files all go
// into common.rpy, and it downloads whole: a part of it would take the
// place of all of it in the game.
func TestExportOneFile(t *testing.T) {
	a := newApp(t, nil)
	a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": chapterTL, "common.rpy": engineTL})

	for _, c := range []struct {
		tl, name   string
		has, lacks []string
	}{
		{"script.rpy", "script.rpy", []string{"translate russian start_a:", "Привет! Как прошли занятия?"}, []string{"end_a", `"Yes"`}},
		{"chapters/ending.rpy", "ending.rpy", []string{"translate russian end_a:", `s "Goodbye."`}, []string{"start_a", `"Yes"`}},
		{"common.rpy", "common.rpy", []string{`old "Yes"`, `new "Да"`, `old "Display"`}, []string{"start_a", "end_a"}},
	} {
		resp, err := a.client.Get(a.url + "/Game/russian/export?" + url.Values{"format": {"rpy"}, "tl": {c.tl}}.Encode())
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		body := string(raw)
		if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err != nil || params["filename"] != c.name {
			t.Errorf("%s: downloads as %q, want %s", c.tl, resp.Header.Get("Content-Disposition"), c.name)
		}
		if entries, _ := rpy.Parse(c.name, raw); len(entries) == 0 {
			t.Errorf("%s: no translations in the download:\n%s", c.tl, body)
		}
		for _, want := range c.has {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %q:\n%s", c.tl, want, body)
			}
		}
		for _, other := range c.lacks {
			if strings.Contains(body, other) {
				t.Errorf("%s holds %q of another file:\n%s", c.tl, other, body)
			}
		}
	}

	// a file the project no longer has, and no file at all
	if msg := flashOf(a.get("/Game/russian/export?format=rpy&tl=gone.rpy")); !strings.Contains(msg, "Этих файлов в проекте больше нет") {
		t.Errorf("download of a file the project lacks: %q", msg)
	}
	if code, _, _ := a.fetch(a.client, "GET", "/Game/russian/export?format=rpy", nil); code != http.StatusBadRequest {
		t.Errorf("download of no file: HTTP %d", code)
	}
}

// Every member downloads a file from its "⋯", not only admins, who alone
// have the rest of it. A file with nothing translated has the item turned
// off; one of Ren'Py's files has it while anything in common.rpy is
// translated.
func TestFileMenuOffersTheDownloadToEveryone(t *testing.T) {
	a := newApp(t, nil)
	a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": chapterTL, "common.rpy": engineTL})
	bob := a.translator()
	_, _, page := a.fetch(bob, "GET", "/Game/russian", nil)
	for _, want := range []string{
		`href="/Game/russian/export?format=rpy&amp;tl=script.rpy" download`,
		`href="/Game/russian/export?format=rpy&amp;tl=common.rpy" download`,
		`title="Нет перевода">Экспорт файла`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the translator's list of files lacks %s", want)
		}
	}
	if strings.Count(page, "tl=common.rpy\" download") != 2 {
		t.Errorf("each of Ren'Py's files should download common.rpy")
	}
	if strings.Contains(page, "tl=chapters%2fending.rpy\" download") || strings.Contains(page, "tl=chapters%2Fending.rpy\" download") {
		t.Errorf("a file with nothing translated has the download on")
	}
	if strings.Contains(page, "Удалить файл из проекта") {
		t.Errorf("the translator is offered to delete a file")
	}
	if admin := a.get("/Game/russian"); !strings.Contains(admin, "Удалить файл из проекта") || !strings.Contains(admin, "tl=script.rpy\" download") {
		t.Errorf("the admin's menu lost an item")
	}
}

// The Export menu downloads a choice of files: the archive of the language
// with only the ticked files, laid out as in game/tl/<lang>/. Ticking none
// asks to tick something rather than giving everything; the whole archive,
// and an address without a format, which once gave one combined file, give
// every file.
func TestExportPickedFiles(t *testing.T) {
	a := newApp(t, nil)
	a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": chapterTL, "common.rpy": engineTL})

	page := a.get("/Game/russian")
	for _, want := range []string{
		`action="/Game/russian/export"`, `name="picked" value="1"`, `data-check-all="tl"`,
		`name="tl" value="script.rpy"`, `name="tl" value="chapters/ending.rpy"`, `name="tl" value="common.rpy"`,
		"Скачать выбранные (.zip)",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the Export menu lacks %s", want)
		}
	}
	if strings.Contains(page, "дним файлом") {
		t.Errorf("the page still offers the single combined file")
	}

	files, head := a.archive("/Game/russian/export?format=zip&picked=1&tl=chapters%2Fending.rpy&tl=common.rpy")
	if names(files) != "russian/chapters/ending.rpy russian/common.rpy" {
		t.Errorf("picked archive: %s", names(files))
	}
	if !strings.Contains(head.Get("Content-Disposition"), "Game_russian_tl.zip") || !strings.Contains(files["russian/common.rpy"], `new "Да"`) {
		t.Errorf("picked archive: %q\n%s", head.Get("Content-Disposition"), files["russian/common.rpy"])
	}
	if msg := flashOf(a.get("/Game/russian/export?format=zip&picked=1")); !strings.Contains(msg, "Отметьте файлы") {
		t.Errorf("nothing ticked: %q", msg)
	}
	if msg := flashOf(a.get("/Game/russian/export?format=zip&picked=1&tl=gone.rpy")); !strings.Contains(msg, "Этих файлов в проекте больше нет") {
		t.Errorf("only files the project lacks: %q", msg)
	}
	for _, whole := range []string{"/Game/russian/export?format=zip", "/Game/russian/export"} {
		if files, _ := a.archive(whole); names(files) != "russian/chapters/ending.rpy russian/common.rpy russian/script.rpy" {
			t.Errorf("%s: %s", whole, names(files))
		}
	}
}

// Markup errors stop one file and a choice of files as they stop the whole
// language, but only errors in the files asked for. Their list then offers
// the same download past the stop, not the whole language's.
func TestErrorsStopPickedExport(t *testing.T) {
	a := newApp(t, nil)
	a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": chapterTL})
	// string 2 is in script.rpy; leave its tag open
	a.post("/Game/russian/2/save", url.Values{"text": {"Эй… {i}Эмм…"}, "action": {"save"}})

	// an error in another file is not in the way
	if files, _ := a.archive("/Game/russian/export?format=zip&picked=1&tl=chapters%2Fending.rpy"); names(files) != "russian/chapters/ending.rpy" {
		t.Errorf("a file without errors: %s", names(files))
	}

	// the file with the error stops at the list of its errors…
	code, to, _ := a.fetch(a.client, "GET", "/Game/russian/export?format=rpy&tl=script.rpy", nil)
	if code != http.StatusSeeOther || !strings.Contains(to, "status=errors") || !strings.Contains(to, "file=script.rpy") || !strings.Contains(to, "export=rpy") {
		t.Fatalf("a file with an error: HTTP %d to %q", code, to)
	}
	list := a.get(to)
	again := `href="/Game/russian/export?force=1&amp;format=rpy&amp;tl=script.rpy"`
	if !strings.Contains(list, "Экспорт остановлен: 1 перевод с ошибками") || !strings.Contains(list, again) || !strings.Contains(list, "Скачать script.rpy как есть") {
		t.Errorf("the list of errors does not offer the file as it is:\n%s", list)
	}
	// …which downloads it as it is
	if one := a.get("/Game/russian/export?force=1&format=rpy&tl=script.rpy"); !strings.Contains(one, "{i}Эмм") {
		t.Errorf("the file as it is:\n%s", one)
	}

	// a choice of files comes back the same way
	_, to, _ = a.fetch(a.client, "GET", "/Game/russian/export?format=zip&picked=1&tl=script.rpy&tl=chapters%2Fending.rpy", nil)
	list = a.get(to)
	again = `href="/Game/russian/export?force=1&amp;format=zip&amp;tl=chapters%2fending.rpy&amp;tl=script.rpy"`
	if !strings.Contains(strings.ToLower(list), strings.ToLower(again)) || !strings.Contains(list, "Скачать выбранные как есть") || !strings.Contains(list, "Архив из 2 файлов") {
		t.Errorf("the list of errors does not offer the picked files as they are:\n%s", list)
	}
	if files, _ := a.archive("/Game/russian/export?force=1&format=zip&tl=chapters%2Fending.rpy&tl=script.rpy"); names(files) != "russian/chapters/ending.rpy russian/script.rpy" {
		t.Errorf("the picked files as they are: %s", names(files))
	}
	// the list opened by itself downloads the whole language
	if list := a.get("/Game/russian?status=errors"); !strings.Contains(list, "Экспортировать как есть") || strings.Contains(list, "Скачать выбранные как есть") {
		t.Errorf("the list of errors opened by itself")
	}
}
