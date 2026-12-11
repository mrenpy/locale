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
	"sync"
	"testing"
	"time"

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
	if project := a.get("/Game/russian"); strings.Contains(project, "format=full") {
		t.Errorf("the project page offers the full archive before anything is attached")
	}
	if settings := a.get("/Game/settings?lang=russian"); !strings.Contains(settings, "Добавить вложения") {
		t.Errorf("the settings page before anything is attached")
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
		`href="/Game/russian/export?format=full"`, "перевод и 5 вложений",
	)
	lacks(t, "the settings page", a.get("/Game/settings?lang=russian"),
		`Вложения <span class="count">5</span>`, "Открыть вложения", `href="/Game/attachments?lang=russian"`,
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

// A browser that sends the files of a folder under their bare names is
// helped by the page, which sends the paths in a field of their own.
func TestFolderPathsSentApart(t *testing.T) {
	a := newApp(t, nil)
	send := func(files []string, paths string) {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		mw.WriteField("dir", "gui")
		for _, name := range files {
			part, _ := mw.CreateFormFile("folder", name)
			io.WriteString(part, "PNG-"+name)
		}
		mw.WriteField("folder_paths", paths)
		mw.Close()
		resp, err := a.client.Post(a.url+"/Game/attachments", mw.FormDataContentType(), &body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	places := func() string {
		var out []string
		for place := range a.attached() {
			out = append(out, place)
		}
		sort.Strings(out)
		return strings.Join(out, " ")
	}

	send([]string{"ru.png", "en.png"}, `["flags/ru.png","flags\\small\\en.png"]`)
	if got := places(); got != "game/gui/flags/ru.png game/gui/flags/small/en.png" {
		t.Errorf("paths sent apart: %s", got)
	}
	// a path that speaks of another file, or a list of another length, is not believed
	send([]string{"a.png", "b.png"}, `["flags/other.png","flags/b.png"]`)
	send([]string{"c.png"}, `["flags/c.png","flags/d.png"]`)
	if got := places(); got != "game/gui/a.png game/gui/c.png game/gui/flags/b.png game/gui/flags/ru.png game/gui/flags/small/en.png" {
		t.Errorf("paths that do not fit the files: %s", got)
	}
}

// importFolder posts the import form with a folder picked whole: each file
// comes with its path inside the folder, the folder's own name first.
func (a *app) importFolder(c *http.Client, folder map[string]string) string {
	a.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("autofill", "1")
	for name, content := range folder {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "folder", "filename": name}))
		h.Set("Content-Type", "application/octet-stream")
		part, _ := mw.CreatePart(h)
		io.WriteString(part, content)
	}
	mw.Close()
	resp, err := c.Post(a.url+"/Game/import", mw.FormDataContentType(), &body)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	return flashOf(string(page))
}

// The tl folder of a game, picked whole: what is a translation of strings
// becomes strings, the rest of a language's folder its attachments, and the
// game's own language, None, is left alone.
func TestImportWholeTLFolder(t *testing.T) {
	a := newApp(t, nil)
	german := strings.ReplaceAll(sampleTL, "translate russian", "translate german")
	msg := a.importFolder(a.client, map[string]string{
		"tl/russian/script.rpy":        sampleTL, // the strings the project has already
		"tl/russian/ending.rpy":        endingTL, // a file new to it
		"tl/russian/zz_hook.rpy":       patchRPY, // a script that translates no strings
		"tl/russian/gui/main_menu.png": "PNG-menu",
		"tl/russian/script.rpyc":       "compiled",
		"tl/russian/gui/Thumbs.db":     "x",
		"tl/None/common.rpym":          "translate None strings:\n\n    old \"a\"\n    new \"b\"\n",
		"tl/None/fonts/x.ttf":          "font",
		"tl/readme.txt":                "about the translation",
		"tl/german/script.rpy":         german, // another language of the game
		"tl/german/gui/main_menu.png":  "PNG-menu-de",
		"tl/french/gui/x.png":          "x", // a folder with no translation in it
		"tl/russian/wrong.rpy":         "translate german strings:\n\n    old \"Wrong\"\n    new \"Falsch\"\n",
		"tl/russian/mixed.rpy":         "translate russian strings:\n\n    old \"Mixed\"\n    new \"Смешано\"\n\ntranslate russian python:\n    gui.x = 1\n",
	})
	for _, want := range []string{
		"Импорт: 4 файла", "Вложения языков: добавлено 3.",
		"папка None (2 файла)", "служебные и скомпилированные (.rpyc): 2", "файлы вне папок языков: 1",
		"tl/french/gui/x.png — в проекте нет языка «french»",
		"tl/russian/wrong.rpy — лежит в папке языка «russian», а переводит на «german»",
		"В mixed.rpy рядом с переводом строк есть блоки python или style",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("the message lacks %q:\n%s", want, msg)
		}
	}
	if langs, _ := a.db.ListLanguages(1); strings.Join(langs, " ") != "german russian" && strings.Join(langs, " ") != "russian german" {
		t.Errorf("languages: %v", langs)
	}
	have := a.attached()
	var got []string
	for place := range have {
		got = append(got, place)
	}
	sort.Strings(got)
	if strings.Join(got, " ") != "game/tl/german/gui/main_menu.png game/tl/russian/gui/main_menu.png game/tl/russian/zz_hook.rpy" {
		t.Fatalf("attached: %v", got)
	}
	if f := have["game/tl/russian/zz_hook.rpy"]; f.Lang != "russian" || f.Path != "zz_hook.rpy" || !a.kept(patchRPY) {
		t.Errorf("the hook as kept: %+v", f)
	}
	// the strings of the new file are in, translated
	if list := a.get("/Game/russian?file=ending.rpy"); !strings.Contains(list, "Goodbye.") || !strings.Contains(list, "Пока.") {
		t.Errorf("the new file's strings are not in the project")
	}

	// and out it comes as it went in: the language's folder, strings and files, and no other language's
	files, _ := a.archive("/Game/russian/export?format=full")
	for _, name := range []string{"game/tl/russian/script.rpy", "game/tl/russian/ending.rpy", "game/tl/russian/zz_hook.rpy", "game/tl/russian/gui/main_menu.png"} {
		if _, ok := files[name]; !ok {
			t.Errorf("the full archive lacks %s: %s", name, names(files))
		}
	}
	if all := names(files); strings.Contains(all, "german") || strings.Contains(all, "None") || strings.Contains(all, "rpyc") {
		t.Errorf("the full archive holds: %s", all)
	}
	if files["game/tl/russian/zz_hook.rpy"] != patchRPY || files["game/tl/russian/gui/main_menu.png"] != "PNG-menu" {
		t.Errorf("a language's files came out of the archive changed")
	}

	// the same folder again adds nothing twice
	msg = a.importFolder(a.client, map[string]string{"tl/russian/zz_hook.rpy": patchRPY, "tl/russian/gui/main_menu.png": "PNG-menu-2"})
	if !strings.Contains(msg, "Вложения языков: добавлено 0, заменено 1, уже были такими же: 1.") || len(a.attached()) != 3 {
		t.Errorf("the folder again: %q, %d files", msg, len(a.attached()))
	}
	// the folder of one language will do as well
	a.importFolder(a.client, map[string]string{"russian/gui/extra.png": "x"})
	if _, ok := a.attached()["game/tl/russian/gui/extra.png"]; !ok {
		t.Errorf("a language's folder picked alone: %v", a.attached())
	}
	// the folder of the game will not
	msg = a.importFolder(a.client, map[string]string{"game/tl/russian/gui/more.png": "x", "game/images/bg.png": "x"})
	if !strings.Contains(msg, "Папка game целиком не принимается") || len(a.attached()) != 4 {
		t.Errorf("the game's folder: %q, %d files", msg, len(a.attached()))
	}

	// a translator's folder gives translations; the files are an admin's to add
	msg = a.importFolder(a.translator(), map[string]string{"tl/russian/ending.rpy": endingTL, "tl/russian/gui/bob.png": "x", "tl/russian/zz_bob.rpy": patchRPY})
	if !strings.Contains(msg, "Импорт переводов: 1 файл") || !strings.Contains(msg, "в папке 2: вложения добавляет только админ") || len(a.attached()) != 4 {
		t.Errorf("a translator's folder: %q, %d files", msg, len(a.attached()))
	}
}

// Re-importing a tl folder replaces existing language attachments at the same
// (project, language, path), updates the database and full archive, removes
// unreferenced old blobs from disk while preserving shared blobs, enforces
// project quota by net size delta, preserves security checks (translator and
// unconfirmed admin cannot add or replace), keeps the generated-translation
// filename guard, and logs audit events.
func TestReimportTLFolderReplacesAttachments(t *testing.T) {
	a := newApp(t, nil)
	german := strings.ReplaceAll(sampleTL, "translate russian", "translate german")
	logged := watchLog(t)

	importOrdered := func(c *http.Client, files [][2]string) string {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		mw.WriteField("autofill", "1")
		for _, f := range files {
			h := textproto.MIMEHeader{}
			h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "folder", "filename": f[0]}))
			h.Set("Content-Type", "application/octet-stream")
			part, _ := mw.CreatePart(h)
			io.WriteString(part, f[1])
		}
		mw.Close()
		resp, err := c.Post(a.url+"/Game/import", mw.FormDataContentType(), &body)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		page, _ := io.ReadAll(resp.Body)
		return flashOf(string(page))
	}

	// 1. Confirmed admin imports tl folder with translations and attachments,
	// including one blob shared across two languages.
	msg := importOrdered(a.client, [][2]string{
		{"tl/russian/script.rpy", sampleTL},
		{"tl/russian/gui/menu.png", "PNG-menu-v1"},
		{"tl/russian/fonts/font.ttf", "TTF-font-v1"},
		{"tl/russian/gui/shared.png", "PNG-shared"},
		{"tl/german/script.rpy", german},
		{"tl/german/gui/shared.png", "PNG-shared"},
	})
	if !strings.Contains(msg, "Вложения языков: добавлено 4.") {
		t.Fatalf("first import flash: %q", msg)
	}
	if !a.kept("PNG-menu-v1") || !a.kept("TTF-font-v1") || !a.kept("PNG-shared") {
		t.Fatalf("expected initial attachment blobs on disk")
	}
	lines := auditLines(t, logged)
	if !strings.Contains(strings.Join(lines, "\n"), "audit: attachment added:") {
		t.Errorf("missing attachment added audit line: %v", lines)
	}
	logged.Reset()

	// 2. Confirmed admin re-imports the same tl folder (without overwrite=1)
	// with modified menu.png and russian/shared.png, and unchanged font.ttf.
	msg = importOrdered(a.client, [][2]string{
		{"tl/russian/script.rpy", sampleTL},
		{"tl/russian/GUI/Menu.png", "PNG-menu-v2-updated"},
		{"tl/russian/fonts/font.ttf", "TTF-font-v1"},
		{"tl/russian/gui/shared.png", "PNG-ru-only"},
	})
	if !strings.Contains(msg, "Вложения языков: добавлено 0, заменено 2, уже были такими же: 1.") {
		t.Fatalf("re-import flash: %q", msg)
	}
	have := a.attached()
	if len(have) != 4 {
		t.Fatalf("expected 4 attachments after replacement, got %d: %v", len(have), have)
	}
	menu, ok := have["game/tl/russian/GUI/Menu.png"]
	if !ok {
		t.Fatalf("replaced menu attachment missing (or path casing not updated): %v", have)
	}
	wantSum := sha256.Sum256([]byte("PNG-menu-v2-updated"))
	if menu.Hash != hex.EncodeToString(wantSum[:]) || menu.Size != int64(len("PNG-menu-v2-updated")) {
		t.Errorf("menu DB row not updated: %+v", menu)
	}
	// Download endpoint and full archive must serve the updated content.
	if code, _, body := a.fetch(a.client, "GET", "/Game/attachments/"+strconv.FormatInt(menu.ID, 10), nil); code != http.StatusOK || body != "PNG-menu-v2-updated" {
		t.Errorf("download replaced attachment: HTTP %d, body=%q", code, body)
	}
	files, _ := a.archive("/Game/russian/export?format=full")
	if files["game/tl/russian/GUI/Menu.png"] != "PNG-menu-v2-updated" || files["game/tl/russian/gui/shared.png"] != "PNG-ru-only" {
		t.Errorf("full archive does not hold updated attachments: %v", files)
	}
	// Old unreferenced blob is removed; shared blob still referenced by german stays.
	if a.kept("PNG-menu-v1") {
		t.Errorf("old unreferenced blob PNG-menu-v1 still on disk")
	}
	if !a.kept("PNG-menu-v2-updated") || !a.kept("PNG-ru-only") {
		t.Errorf("new attachment blobs missing from disk")
	}
	if !a.kept("PNG-shared") {
		t.Errorf("shared blob PNG-shared was removed while german still references it")
	}
	// Audit log must record replacement for the two modified files only.
	auditText := strings.Join(auditLines(t, logged), "\n")
	if !strings.Contains(auditText, "audit: attachment replaced:") || !strings.Contains(auditText, "game/tl/russian/GUI/Menu.png") ||
		!strings.Contains(auditText, "game/tl/russian/gui/shared.png") {
		t.Errorf("missing attachment replaced audit lines:\n%s", auditText)
	}
	if strings.Contains(auditText, "font.ttf") {
		t.Errorf("unchanged font.ttf should not be audited as replaced:\n%s", auditText)
	}

	// 3. Generated-translation filename guard still rejects non-translation script.rpy
	// while replacing legitimate attachments in the same folder import.
	msg = importOrdered(a.client, [][2]string{
		{"tl/russian/script.rpy", patchRPY},
		{"tl/russian/fonts/font.ttf", "TTF-font-v2"},
	})
	if !strings.Contains(msg, "locale собирает сам из переводов строк") || !strings.Contains(msg, "заменено 1") {
		t.Errorf("generated filename guard + replacement flash: %q", msg)
	}
	if _, bad := a.attached()["game/tl/russian/script.rpy"]; bad {
		t.Errorf("generated script.rpy must not be stored as an attachment")
	}
	if a.kept("TTF-font-v1") || !a.kept("TTF-font-v2") {
		t.Errorf("font.ttf blob was not swapped cleanly")
	}

	// 4. Security invariants: translator and unconfirmed admin cannot replace or add attachments.
	bob := a.translator()
	msg = importOrdered(bob, [][2]string{
		{"tl/russian/script.rpy", sampleTL},
		{"tl/russian/GUI/Menu.png", "PNG-by-bob"},
		{"tl/russian/gui/bob.png", "PNG-bob-new"},
	})
	if !strings.Contains(msg, "вложения добавляет только админ") || a.kept("PNG-by-bob") || a.kept("PNG-bob-new") {
		t.Errorf("translator must not replace or add attachments: %q", msg)
	}
	if a.attached()["game/tl/russian/GUI/Menu.png"].Hash != menu.Hash {
		t.Errorf("translator modified existing attachment")
	}

	// Expire admin password confirmation: unconfirmed admin must not replace or add.
	if _, err := a.db.Exec(`UPDATE sessions SET confirmed_at = ?`, time.Now().Add(-confirmFor-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	msg = importOrdered(a.client, [][2]string{
		{"tl/russian/script.rpy", sampleTL},
		{"tl/russian/GUI/Menu.png", "PNG-unconfirmed"},
		{"tl/russian/gui/unconfirmed.png", "PNG-unconfirmed-new"},
	})
	if !strings.Contains(msg, "нужно подтвердить пароль") || a.kept("PNG-unconfirmed") || a.kept("PNG-unconfirmed-new") {
		t.Errorf("unconfirmed admin must not replace or add attachments: %q", msg)
	}
	if a.attached()["game/tl/russian/GUI/Menu.png"].Hash != menu.Hash {
		t.Errorf("unconfirmed admin modified existing attachment")
	}
	// Restore password confirmation for quota checks.
	if _, err := a.db.Exec(`UPDATE sessions SET confirmed_at = ?`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}

	// 5. Project quota accounting on replacement:
	// Set existing menu.png recorded size so the project sits 5 bytes below the 1 GB cap.
	usedNow, _, err := a.db.AttachmentsSize(1)
	if err != nil {
		t.Fatal(err)
	}
	otherSize := usedNow - menu.Size
	nearCapMenuSize := attachMaxProject - 5 - otherSize
	if _, err := a.db.Exec(`UPDATE attachments SET size = ? WHERE id = ?`, nearCapMenuSize, menu.ID); err != nil {
		t.Fatal(err)
	}
	// Replacing menu.png with a 31-byte file shrinks net project usage and must succeed
	// (even though used + 31 > attachMaxProject).
	msg = importOrdered(a.client, [][2]string{
		{"tl/russian/GUI/Menu.png", "PNG-menu-v3-replaces-near-quota"},
	})
	if !strings.Contains(msg, "Вложения языков: добавлено 0, заменено 1.") {
		t.Fatalf("replacement near 1 GB quota should succeed, got flash: %q", msg)
	}
	if a.kept("PNG-menu-v2-updated") || !a.kept("PNG-menu-v3-replaces-near-quota") {
		t.Errorf("blob swap near quota failed")
	}

	// Now fill the cap via german/shared.png so total used == attachMaxProject,
	// with menu.png holding 100 bytes. Replacing menu.png with 101 bytes must fail,
	// while shrinking menu.png to 10 bytes frees 90 bytes for a 50-byte new file
	// in the very same tl folder upload.
	germanShared := a.attached()["game/tl/german/gui/shared.png"]
	menu = a.attached()["game/tl/russian/GUI/Menu.png"]
	usedNow, _, _ = a.db.AttachmentsSize(1)
	rest := usedNow - germanShared.Size - menu.Size
	if _, err := a.db.Exec(`UPDATE attachments SET size = ? WHERE id = ?`, 100, menu.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`UPDATE attachments SET size = ? WHERE id = ?`, attachMaxProject-rest-100, germanShared.ID); err != nil {
		t.Fatal(err)
	}
	// Exceeding the net cap by 1 byte must be rejected and leave menu.png intact.
	tooBig := strings.Repeat("X", 101)
	msg = importOrdered(a.client, [][2]string{
		{"tl/russian/GUI/Menu.png", tooBig},
	})
	if !strings.Contains(msg, "места не осталось") || a.kept(tooBig) {
		t.Errorf("replacement exceeding net quota should be rejected: %q", msg)
	}
	// Shrinking menu.png from 100 to 10 bytes frees 90 bytes, so a 50-byte new file
	// in the same upload must succeed too.
	msg = importOrdered(a.client, [][2]string{
		{"tl/russian/GUI/Menu.png", "0123456789"},
		{"tl/russian/gui/freed.png", strings.Repeat("A", 50)},
	})
	if !strings.Contains(msg, "Вложения языков: добавлено 1, заменено 1.") || !a.kept("0123456789") || !a.kept(strings.Repeat("A", 50)) {
		t.Errorf("shrinking replacement + new file in same upload failed: %q", msg)
	}
	// Conversely, growing menu.png from 10 to 45 bytes leaves only 5 bytes free,
	// so a 20-byte file later in the same upload must be rejected (no *used drift).
	msg = importOrdered(a.client, [][2]string{
		{"tl/russian/GUI/Menu.png", strings.Repeat("B", 45)},
		{"tl/russian/gui/overflow.png", strings.Repeat("C", 20)},
	})
	if !strings.Contains(msg, "Вложения языков: добавлено 0, заменено 1.") || !strings.Contains(msg, "места не осталось") || a.kept(strings.Repeat("C", 20)) {
		t.Errorf("growing replacement + overflowing file in same upload: %q", msg)
	}
}

// Concurrent uploads and deletions of attachments sharing the same SHA-256
// content must never delete the blob on disk while a live DB row still points
// to it.
func TestConcurrentAttachUploadAndDeleteKeepsSharedBlob(t *testing.T) {
	a := newApp(t, nil)
	a.post("/new", url.Values{"name": {"Other"}})
	other, err := a.db.ProjectBySlug("Other")
	if err != nil {
		t.Fatal(err)
	}
	const payload = "shared-attachment-content-for-race-test"
	sum := sha256.Sum256([]byte(payload))
	hash := hex.EncodeToString(sum[:])

	// Seed project 1 with the blob first
	a.attach(a.client, "", "gui", map[string]string{"shared.png": payload}, nil)
	if !a.kept(payload) {
		t.Fatalf("seed blob not kept")
	}

	var wg sync.WaitGroup
	wg.Add(2)
	// Worker 1 repeatedly deletes and re-adds the attachment in Game
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if list, err := a.db.Attachments(1); err == nil {
				for _, f := range list {
					a.fetch(a.client, "POST", "/Game/attachments/delete", url.Values{"id": {strconv.FormatInt(f.ID, 10)}})
				}
			}
			a.attach(a.client, "", "gui", map[string]string{"shared.png": payload}, nil)
		}
	}()
	// Worker 2 repeatedly adds and deletes the same content in Other
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			mw.WriteField("dir", "gui")
			part, _ := mw.CreateFormFile("files", "shared.png")
			io.WriteString(part, payload)
			mw.Close()
			resp, err := a.client.Post(a.url+"/Other/attachments", mw.FormDataContentType(), &body)
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			if list, err := a.db.Attachments(other.ID); err == nil {
				for _, f := range list {
					a.fetch(a.client, "POST", "/Other/attachments/delete", url.Values{"id": {strconv.FormatInt(f.ID, 10)}})
				}
			}
		}
	}()
	wg.Wait()

	// After both workers finish, Game holds a live row for payload: the blob must exist on disk.
	used, err := a.db.HashInUse(hash)
	if err != nil {
		t.Fatal(err)
	}
	if !used {
		t.Fatalf("expected live attachment referencing hash")
	}
	if !a.kept(payload) {
		t.Errorf("shared blob disappeared from disk while still referenced in DB")
	}
}
