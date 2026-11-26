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
	a.post("/projects/new", url.Values{"name": {"The Question"}})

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
	a.upload(a.client, "/projects/2/import", upload)

	resp, err := a.client.Get(a.url + "/projects/2/export?lang=russian&format=zip")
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
	single, _ := rpy.Parse("one.rpy", []byte(a.get("/projects/2/export?lang=russian")))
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
	a.post("/projects/new", url.Values{"name": {"Evil"}})
	a.upload(a.client, "/projects/2/import", map[string]string{"x.rpy": `# game/../../../outside.rpy:1
translate russian a_1:

    # "Hello."
    "Привет."

translate russian strings:

    # C:\Windows\x.rpy:3
    old "Back"
    new "Назад"
`})
	resp, err := a.client.Get(a.url + "/projects/2/export?lang=russian&format=zip")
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
