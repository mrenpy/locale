package web

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	"locale/internal/db"
)

// A script that is not a translation: what a language switch or a hook looks like.
const patchRPY = `init 999 python:
    config.language_callbacks["russian"] = []

translate russian python:
    gui.text_font = "fonts/cyr.ttf"
`

// attach posts the form of the attachments page: files picked one by one,
// and files of a folder picked whole, which come with their path inside it.
func (a *app) attach(c *http.Client, scope, dir string, files, folder map[string]string) (int, string) {
	a.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("scope", scope)
	mw.WriteField("dir", dir)
	for name, content := range files {
		part, _ := mw.CreateFormFile("files", name)
		io.WriteString(part, content)
	}
	for name, content := range folder {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "folder", "filename": name}))
		h.Set("Content-Type", "application/octet-stream")
		part, _ := mw.CreatePart(h)
		io.WriteString(part, content)
	}
	mw.Close()
	resp, err := c.Post(a.url+"/Game/attachments", mw.FormDataContentType(), &body)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(page)
}

// attached lists the project's attachments by their place in the game.
func (a *app) attached() map[string]db.Attachment {
	a.t.Helper()
	list, err := a.db.Attachments(1)
	if err != nil {
		a.t.Fatal(err)
	}
	out := map[string]db.Attachment{}
	for _, f := range list {
		out[f.GamePath()] = f
	}
	return out
}

// archive downloads an archive and returns what is in it, by name.
func (a *app) archive(path string) (map[string]string, http.Header) {
	a.t.Helper()
	resp, err := a.client.Get(a.url + path)
	if err != nil {
		a.t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		a.t.Fatalf("%s is not an archive: %v\n%s", path, err, flashOf(string(raw)))
	}
	out := map[string]string{}
	for _, f := range zr.File {
		if _, twice := out[f.Name]; twice {
			a.t.Errorf("%s is in the archive twice", f.Name)
		}
		rc, _ := f.Open()
		data, _ := io.ReadAll(rc)
		rc.Close()
		out[f.Name] = string(data)
	}
	return out, resp.Header
}

func names(files map[string]string) string {
	var out []string
	for name := range files {
		out = append(out, name)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func (a *app) kept(content string) bool {
	sum := sha256.Sum256([]byte(content))
	_, err := os.Stat(a.srv.blobPath(hex.EncodeToString(sum[:])))
	return err == nil
}

// The case attachments are for: a patch and the flags of a language switch
// for the game, a hook and a redrawn picture for the language — and one
// archive with all of it where the game wants it.
func TestAttachmentsGoIntoTheFullArchive(t *testing.T) {
	a := newApp(t, nil)

	page := a.get("/Game/attachments")
	lacks(t, "the empty page", page,
		"Файлы проекта", "Файлов проекта пока нет.", "Файлы языка russian", "У языка russian своих файлов нет.",
		`<form method="post" action="/Game/attachments" enctype="multipart/form-data"`,
		`<option value="russian">Язык russian — в game/tl/russian/</option>`, `name="folder" webkitdirectory`,
	)
	if project := a.get("/Game/russian"); strings.Contains(project, "format=full") || !strings.Contains(project, "Добавить вложения") {
		t.Errorf("the project page before anything is attached")
	}

	// for the game: a patch into game/, and a folder of flags into game/gui/
	_, page = a.attach(a.client, "", "", map[string]string{"zz_language.rpy": patchRPY}, nil)
	if msg := flashOf(page); !strings.Contains(msg, "Добавлено: 1 файл — в game/.") {
		t.Errorf("message: %q", msg)
	}
	_, page = a.attach(a.client, "", "game/gui", nil, map[string]string{
		"flags/ru.png": "PNG-ru", "flags/en.png": "PNG-en", "flags/Thumbs.db": "x", "flags/zz_old.rpyc": "x",
	})
	if msg := flashOf(page); !strings.Contains(msg, "Добавлено: 2 файла") || !strings.Contains(msg, "Пропущено служебных и скомпилированных (.rpyc): 2.") {
		t.Errorf("message: %q", msg)
	}
	// for the language: a hook, and a picture — the folder typed the way Windows shows it
	a.attach(a.client, "russian", "", map[string]string{"zz_translate_values.rpy": patchRPY + "# hook\n"}, nil)
	_, page = a.attach(a.client, "russian", `game\tl\russian\gui`, map[string]string{"main_menu.png": "PNG-menu"}, nil)
	if msg := flashOf(page); !strings.Contains(msg, "Добавлено: 1 файл — в game/tl/russian/.") {
		t.Errorf("message: %q", msg)
	}

	have := a.attached()
	want := "game/gui/flags/en.png game/gui/flags/ru.png game/tl/russian/gui/main_menu.png game/tl/russian/zz_translate_values.rpy game/zz_language.rpy"
	var got []string
	for place := range have {
		got = append(got, place)
	}
	sort.Strings(got)
	if strings.Join(got, " ") != want {
		t.Fatalf("attached: %v", got)
	}
	if f := have["game/gui/flags/ru.png"]; f.Lang != "" || f.Path != "gui/flags/ru.png" || f.Size != 6 || f.AddedBy != "ann" || !a.kept("PNG-ru") {
		t.Errorf("a flag as kept: %+v", f)
	}

	// the page, opened for the language, lists them; the project offers the archive
	lacks(t, "the page", a.get("/Game/attachments?lang=russian"),
		`title="Скачать game/gui/flags/ru.png">gui/flags/ru.png</a>`,
		`title="Скачать game/tl/russian/gui/main_menu.png">gui/main_menu.png</a>`,
		`<option value="russian" selected>`, `href="/Game/russian/export?format=full"`, "Полный архив · russian",
		"Всего: 5 файлов", `data-confirm="Удалить game/zz_language.rpy из вложений?"`,
	)
	lacks(t, "the project page", a.get("/Game/russian"),
		`href="/Game/russian/export?format=full"`, "перевод и 5 вложений", `Вложения <span class="count">5</span>`, "Открыть вложения",
	)

	// the archive: the folder of the game, every file in its place
	files, head := a.archive("/Game/russian/export?format=full")
	if got := names(files); got != want+" game/tl/russian/script.rpy" && got != strings.Replace(want, "game/tl/russian/zz", "game/tl/russian/script.rpy game/tl/russian/zz", 1) {
		t.Errorf("the full archive holds: %s", got)
	}
	if ct := head.Get("Content-Type"); ct != "application/zip" || !strings.Contains(head.Get("Content-Disposition"), "Game_russian_full.zip") {
		t.Errorf("headers: %q %q", ct, head.Get("Content-Disposition"))
	}
	if files["game/gui/flags/ru.png"] != "PNG-ru" || files["game/zz_language.rpy"] != patchRPY || files["game/tl/russian/gui/main_menu.png"] != "PNG-menu" ||
		!strings.HasSuffix(files["game/tl/russian/zz_translate_values.rpy"], "# hook\n") {
		t.Errorf("attachments came out of the archive changed")
	}
	if !strings.Contains(files["game/tl/russian/script.rpy"], "translate russian start_a:") {
		t.Errorf("the translation is not in the archive:\n%s", files["game/tl/russian/script.rpy"])
	}
	// the archive of the language alone is what it was
	if files, _ := a.archive("/Game/russian/export?format=zip"); names(files) != "russian/script.rpy" {
		t.Errorf("the plain archive holds: %s", names(files))
	}

	// another language gets the game's files, not Russian's
	a.post("/Game/languages", url.Values{"code": {"german"}})
	if files, _ := a.archive("/Game/german/export?format=full"); names(files) != "game/gui/flags/en.png game/gui/flags/ru.png game/tl/german/script.rpy game/zz_language.rpy" {
		t.Errorf("the full archive of another language holds: %s", names(files))
	}
}

func TestAttachmentRules(t *testing.T) {
	a := newApp(t, nil)
	count := func() int { return len(a.attached()) }

	// a file put where one is replaces it — whatever the case of the letters —
	// and what the place held is not kept
	a.attach(a.client, "", "gui", map[string]string{"Flag.png": "one"}, nil)
	_, page := a.attach(a.client, "", "GUI", map[string]string{"flag.PNG": "two"}, nil)
	if msg := flashOf(page); !strings.Contains(msg, "Заменено: 1.") || count() != 1 || a.kept("one") || !a.kept("two") {
		t.Errorf("replacing: %q, %d files", msg, count())
	}
	flag, ok := a.attached()["game/GUI/flag.PNG"]
	if !ok {
		t.Fatalf("the replaced file: %v", a.attached())
	}
	// the same content again changes nothing but the spelling of the place
	if msg := flashOf(second(a.attach(a.client, "", "gui", map[string]string{"flag.png": "two"}, nil))); !strings.Contains(msg, "Уже были такими же: 1.") {
		t.Errorf("the same file again: %q", msg)
	}
	if again, ok := a.attached()["game/gui/flag.png"]; !ok || again.ID != flag.ID || count() != 1 {
		t.Fatalf("the file after it was sent again: %v", a.attached())
	}

	// what is not taken, and why
	for _, c := range []struct {
		scope, dir   string
		file, folder map[string]string
		why          string
	}{
		{"russian", "", map[string]string{"extra.rpy": endingTL}, nil, "это файл перевода строк"},
		{"", "", map[string]string{"extra.rpy": endingTL}, nil, "это файл перевода строк"},
		{"russian", "", map[string]string{"Script.rpy": patchRPY}, nil, "locale собирает сам"},
		{"", "tl/russian", map[string]string{"x.png": "x"}, nil, "выберите язык"},
		{"", "", nil, map[string]string{"../evil.rpy": patchRPY}, "«.» и «..»"},
		{"", "", nil, map[string]string{"a/b:c.png": "x"}, "знаки, которых не бывает"},
		{"french", "", map[string]string{"x.png": "x"}, nil, "В проекте нет языка «french»"},
		{"", "", nil, nil, "Сначала выберите файлы или папку"},
	} {
		if msg := flashOf(second(a.attach(a.client, c.scope, c.dir, c.file, c.folder))); !strings.Contains(msg, c.why) || count() != 1 {
			t.Errorf("scope %q, folder %q, %v%v: %q (%d files)", c.scope, c.dir, c.file, c.folder, msg, count())
		}
	}

	// it is handed back as a file to save, never as a page
	id := strconv.FormatInt(flag.ID, 10)
	resp, err := a.client.Get(a.url + "/Game/attachments/" + id)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "two" || resp.Header.Get("Content-Type") != "application/octet-stream" || resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		resp.Header.Get("Content-Disposition") != "attachment; filename=flag.png" {
		t.Errorf("download: %q, %v", body, resp.Header)
	}

	// a translator sees the files and may take them, but neither adds nor removes
	bob := a.translator()
	_, _, page = a.fetch(bob, "GET", "/Game/attachments", nil)
	if !strings.Contains(page, "/Game/attachments/"+id) || strings.Contains(page, "enctype=") || strings.Contains(page, "Удалить") {
		t.Errorf("the page as a translator sees it")
	}
	if code, _, body := a.fetch(bob, "GET", "/Game/attachments/"+id, nil); code != http.StatusOK || body != "two" {
		t.Errorf("a translator's download: HTTP %d", code)
	}
	if code, _ := a.attach(bob, "", "", map[string]string{"x.png": "x"}, nil); code != http.StatusForbidden || count() != 1 {
		t.Errorf("a translator adding a file: HTTP %d", code)
	}
	if code, _, _ := a.fetch(bob, "POST", "/Game/attachments/delete", url.Values{"id": {id}}); code != http.StatusForbidden || count() != 1 {
		t.Errorf("a translator removing a file: HTTP %d", code)
	}
	// and a file is its project's: through another there is none
	a.post("/new", url.Values{"name": {"Secret"}})
	for _, path := range []string{"/Secret/attachments/" + id, "/Game/attachments/999", "/Game/attachments/x"} {
		if code, _, _ := a.fetch(a.client, "GET", path, nil); code != http.StatusNotFound {
			t.Errorf("%s: HTTP %d", path, code)
		}
	}
	if code, _, _ := a.fetch(a.client, "POST", "/Secret/attachments/delete", url.Values{"id": {id}}); code != http.StatusNotFound || count() != 1 {
		t.Errorf("removing a file through another project: HTTP %d", code)
	}

	// a language's file that the strings came to make themselves stays out of the archive
	a.attach(a.client, "russian", "", map[string]string{"ending.rpy": patchRPY}, nil)
	a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": endingTL})
	lacks(t, "the page", a.get("/Game/attachments"), "не попадёт в архив")
	files, _ := a.archive("/Game/russian/export?format=full")
	if got := names(files); got != "game/gui/flag.png game/tl/russian/ending.rpy game/tl/russian/script.rpy" ||
		!strings.Contains(files["game/tl/russian/ending.rpy"], "translate russian end_a:") {
		t.Errorf("the archive holds: %s", got)
	}

	// a content that is gone from the disk is said to be, and the archive is not made without it
	os.Remove(a.srv.blobPath(flag.Hash))
	lacks(t, "the page", a.get("/Game/attachments"), "потерян")
	code, to, _ := a.fetch(a.client, "GET", "/Game/russian/export?format=full", nil)
	if code != http.StatusSeeOther || to != "/Game/attachments?lang=russian" {
		t.Fatalf("an archive with a lost file: HTTP %d to %q", code, to)
	}
	if msg := flashOf(a.get(to)); !strings.Contains(msg, "Архив не собран") || !strings.Contains(msg, "game/gui/flag.png") {
		t.Errorf("message: %q", msg)
	}
	if code, _, _ := a.fetch(a.client, "GET", "/Game/attachments/"+id, nil); code != http.StatusNotFound {
		t.Errorf("downloading a lost file: HTTP %d", code)
	}

	// removing: the file and what it held
	a.attach(a.client, "", "gui", map[string]string{"flag.png": "three"}, nil)
	code, to, _ = a.fetch(a.client, "POST", "/Game/attachments/delete", url.Values{"id": {id}})
	if code != http.StatusSeeOther || to != "/Game/attachments" {
		t.Fatalf("remove: HTTP %d to %q", code, to)
	}
	if msg := flashOf(a.get(to)); !strings.Contains(msg, "Файл game/gui/flag.png удалён из вложений.") || count() != 1 || a.kept("three") {
		t.Errorf("after removing: %q, %d files", msg, count())
	}
	// and a project that is deleted takes the contents of its files along
	if !a.kept(patchRPY) {
		t.Fatalf("the language's file is not kept")
	}
	a.post("/Game/delete", url.Values{"name": {"Game"}})
	if a.kept(patchRPY) {
		t.Errorf("the contents outlived their project")
	}
}

func second(_ int, page string) string { return page }
