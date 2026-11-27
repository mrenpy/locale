package web

import (
	"archive/zip"
	"bytes"
	"io"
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

	// nothing is lost against the single-file export
	single, _ := rpy.Parse("one.rpy", []byte(a.get("/The_Question/russian/export")))
	if total != len(single) || total == 0 {
		t.Errorf("archive holds %d translations, the single file %d", total, len(single))
	}
	for _, e := range single {
		if seen[key(e)] == "" {
			t.Errorf("%q is in the single file but not in the archive", key(e))
		}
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
	// the single file says the same
	single, _ := rpy.Parse("one.rpy", []byte(a.get("/Half/russian/export")))
	if len(single) != 6 {
		t.Errorf("entries in the single file: %d", len(single))
	}
	for _, e := range single {
		if e.Target == "" {
			t.Errorf("single file: %s is exported empty", key(e))
		}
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
