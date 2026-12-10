package web

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"locale/internal/db"
	"locale/internal/rpy"
)

// Attachments.
//
// A translation is more than strings: a script that adds a language switch
// to the menu, the flags it shows, a picture redrawn with translated text, a
// font that has the letters. These are kept with the project, each at the
// place it has in the game, and the "full archive" of an export lays them out
// next to the files made of the strings — a folder to unpack over the game.
//
// A file is the project's, and goes into game/, or a language's, and goes
// into game/tl/<language>/ (see db.Attachment). What a file holds is kept on
// disk, in files/ of the data folder, under the hash of the content; the
// database has the rest. Copies of the database therefore do not hold the
// contents: files/ is to be copied along with them.
//
// Scripts are code that will run on the players' machines, so only admins
// add and remove files. Nothing uploaded is ever shown by the server as a
// page: it is handed back as a download, or packed into an archive.

const (
	attachMaxFile    = 64 << 20  // one file
	attachMaxRequest = 256 << 20 // one upload, all of its files together
	attachMaxProject = 1 << 30   // all the files of a project
	attachMaxPath    = 200       // characters of a path

	// Script (.rpy/.rpym) files are read into memory to parse or check for
	// translate blocks, so each one is capped below attachMaxFile. Translators
	// bring translations only (never attachments), so their import request has
	// a tighter total cap too.
	scriptMaxFile    = 16 << 20
	importMaxRequest = 32 << 20
)

// sizeLimit words a limit: 64 МБ, 1 ГБ.
func sizeLimit(n int64) string {
	if n >= 1<<30 && n%(1<<30) == 0 {
		return fmt.Sprintf("%d ГБ", n>>30)
	}
	return fmt.Sprintf("%d МБ", n>>20)
}

// attachURL is the page of a project's attachments; lang is the place the
// form on it offers first.
func attachURL(slug, lang string) string {
	v := url.Values{}
	if lang != "" {
		v.Set("lang", lang)
	}
	return withQuery("/"+slug+"/attachments", v)
}

// ---------- contents on disk ----------

// blobPath is where a content is kept: files/ab/ab12… in the data folder.
func (s *Server) blobPath(hash string) string {
	if len(hash) < 2 {
		hash = "__" + hash
	}
	return filepath.Join(s.dataDir, "files", hash[:2], hash)
}

// staleUploadAge is how long an unfinished upload-* temporary file stays in
// files/ before housekeeping removes it: longer than longTransfer, so an
// active upload is never touched.
const staleUploadAge = 2 * time.Hour

// stageBlob writes src to a temporary file under files/ and returns its path,
// SHA-256 hash and byte size. The heavy copy runs without blobMu; the caller
// removes tmpPath once placeBlobLocked has moved it into place (or failed).
func (s *Server) stageBlob(src io.Reader) (tmpPath, hash string, size int64, err error) {
	dir := filepath.Join(s.dataDir, "files")
	if err := db.MakeDir(dir); err != nil { // the contents are no one else's business
		return "", "", 0, err
	}
	tmp, err := os.CreateTemp(dir, "upload-*")
	if err != nil {
		return "", "", 0, err
	}
	sum := sha256.New()
	size, err = io.Copy(io.MultiWriter(tmp, sum), src)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp.Name())
		return "", "", 0, err
	}
	return tmp.Name(), hex.EncodeToString(sum.Sum(nil)), size, nil
}

// placeBlobLocked moves a staged temporary file into its content-addressed
// path if not already present. Caller must hold s.blobMu until the matching
// database row is written so a concurrent delete cannot remove the blob first.
func (s *Server) placeBlobLocked(tmpPath, hash string) error {
	final := s.blobPath(hash)
	if _, err := os.Stat(final); err == nil {
		return nil
	}
	if err := db.MakeDir(filepath.Dir(final)); err != nil {
		return err
	}
	return os.Rename(tmpPath, final)
}

// dropBlobLocked removes a content no file references any more. Caller must
// hold s.blobMu.
func (s *Server) dropBlobLocked(hash string) {
	if used, err := s.db.HashInUse(hash); err != nil || used {
		return
	}
	if err := os.Remove(s.blobPath(hash)); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("attachments: %v", err)
	}
}

// tidyUploads removes temporary upload-* files left in files/ by a crash once
// they are older than staleUploadAge.
func (s *Server) tidyUploads(now time.Time) {
	dir := filepath.Join(s.dataDir, "files")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "upload-") {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) <= staleUploadAge {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("housekeeping: %v", err)
		}
	}
}

func (s *Server) blobKept(hash string) bool {
	_, err := os.Stat(s.blobPath(hash))
	return err == nil
}

// ---------- where a file goes ----------

// attachPath makes the place of an uploaded file — inside game/, or inside
// game/tl/<lang>/ — out of the folder typed into the form and the file's
// name, which has folders of its own when a folder was picked whole. problem
// says in the user's words why the file cannot be put there.
func attachPath(lang, dir, name string) (place, problem string) {
	split := func(s string) []string {
		return strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == '\\' })
	}
	// the folder may be typed the way it is seen in the game
	folder := split(dir)
	if len(folder) > 0 && strings.EqualFold(folder[0], "game") {
		folder = folder[1:]
	}
	if lang != "" && len(folder) >= 2 && strings.EqualFold(folder[0], "tl") && strings.EqualFold(folder[1], lang) {
		folder = folder[2:]
	}
	parts := append(folder, split(name)...)
	if len(split(name)) == 0 {
		return "", "нет имени файла"
	}
	for i, p := range parts {
		p = strings.TrimSpace(p)
		switch {
		case p == "" || p == "." || p == "..":
			return "", "в пути не может быть «.» и «..»"
		case strings.ContainsAny(p, `<>:"|?*`) || strings.IndexFunc(p, func(r rune) bool { return r < 0x20 }) >= 0:
			return "", "в пути есть знаки, которых не бывает в именах файлов"
		case strings.HasSuffix(p, "."):
			return "", "имя не может кончаться точкой"
		}
		parts[i] = p
	}
	place = strings.Join(parts, "/")
	if utf8.RuneCountInString(place) > attachMaxPath {
		return "", fmt.Sprintf("путь длиннее %d знаков", attachMaxPath)
	}
	if lang == "" && strings.EqualFold(parts[0], "tl") {
		return "", "папка game/tl/ — для файлов языка: выберите язык в поле «Куда»"
	}
	return place, ""
}

// leftover says that a file picked up along with a folder is not worth
// keeping: what the system litters folders with, and scripts in the compiled
// form Ren'Py makes of the .rpy itself.
func leftover(name string) bool {
	base := strings.ToLower(path.Base(strings.ReplaceAll(name, `\`, "/")))
	switch base {
	case ".ds_store", "thumbs.db", "desktop.ini":
		return true
	}
	switch path.Ext(base) {
	case ".rpyc", ".rpymc", ".rpyb":
		return true
	}
	return strings.HasPrefix(base, "._")
}

// uploadName is the name a file came with. For a folder picked whole the
// browser sends each file's path inside it, which Go's FileHeader cuts down
// to the last part; the header still has all of it.
func uploadName(fh *multipart.FileHeader, withFolders bool) string {
	if withFolders {
		if _, params, err := mime.ParseMediaType(fh.Header.Get("Content-Disposition")); err == nil && params["filename"] != "" {
			return params["filename"]
		}
	}
	return fh.Filename
}

// folderNames returns, for the files of a folder picked whole, the path each
// has inside the folder, the folder's own name first. A browser may send the
// path as the file's name, and may send the name alone: for that case the
// page sends the paths in a field of its own (app.js), in the files' order.
func folderNames(form *multipart.Form, field string) []string {
	files := form.File[field]
	var sent []string
	if v := form.Value[field+"_paths"]; len(v) > 0 {
		_ = json.Unmarshal([]byte(v[0]), &sent)
	}
	names := make([]string, len(files))
	for i, fh := range files {
		names[i] = uploadName(fh, true)
		// taken only where it plainly speaks of this very file
		if len(sent) == len(files) && !strings.ContainsAny(names[i], `/\`) &&
			path.Base(strings.ReplaceAll(sent[i], `\`, "/")) == names[i] {
			names[i] = sent[i]
		}
	}
	return names
}

// generatedTL lists, in lower case, the files the server itself makes for a
// language out of the project's strings, as paths inside game/tl/<lang>/.
func (s *Server) generatedTL(projectID int64) map[string]bool {
	out := map[string]bool{}
	files, err := s.db.SourceFiles(projectID)
	if err != nil {
		log.Printf("attachments: %v", err)
	}
	for _, f := range files {
		out[strings.ToLower(rpy.TLPath(f.File, f.Engine))] = true
	}
	return out
}

// isScript says whether a file is a Ren'Py script by its name.
func isScript(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	return ext == ".rpy" || ext == ".rpym"
}

// ---------- the page ----------

type attachRow struct {
	ID       int64
	Path     string
	GamePath string
	Size     string
	By, At   string
	URL      string
	Lost     bool // the content is not on disk
	Shadowed bool // the server makes a file of this name out of the strings
}

type attachGroup struct {
	Lang   string
	Title  string
	Dir    string
	Files  []attachRow
	Export string // the full archive of the language
}

func (s *Server) attachPage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	langs, _ := s.db.ListLanguages(p.ID)
	all, err := s.db.Attachments(p.ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	generated := s.generatedTL(p.ID)
	groups := []attachGroup{{Title: "Файлы проекта", Dir: db.AttachmentDir("")}}
	at := map[string]int{"": 0}
	for _, l := range langs {
		at[l] = len(groups)
		groups = append(groups, attachGroup{
			Lang: l, Title: "Файлы языка " + l, Dir: db.AttachmentDir(l),
			Export: withQuery(toolURL(p.Slug, l, "export"), url.Values{"format": {"full"}}),
		})
	}
	var total int64
	for _, a := range all {
		i, known := at[a.Lang]
		if !known {
			continue
		}
		total += a.Size
		groups[i].Files = append(groups[i].Files, attachRow{
			ID: a.ID, Path: a.Path, GamePath: a.GamePath(), Size: fileSize(a.Size), By: a.AddedBy, At: a.AddedAt,
			URL:      fmt.Sprintf("/%s/attachments/%d", p.Slug, a.ID),
			Lost:     !s.blobKept(a.Hash),
			Shadowed: a.Lang != "" && generated[strings.ToLower(a.Path)],
		})
	}
	scope := r.URL.Query().Get("lang")
	if !contains(langs, scope) {
		scope = ""
	}
	s.page(w, r, "attachments", map[string]any{
		"Title":      "Вложения · " + p.Name,
		"Section":    "projects",
		"Project":    p,
		"Groups":     groups,
		"Langs":      langs,
		"Scope":      scope,
		"Count":      len(all),
		"Total":      fileSize(total),
		"MaxFile":    sizeLimit(attachMaxFile),
		"MaxProject": sizeLimit(attachMaxProject),
		"URL":        "/" + p.Slug + "/attachments",
		"DeleteURL":  "/" + p.Slug + "/attachments/delete",
		"BackURL":    projectURL(p.Slug, db.Filter{Lang: scope}, 1),
		// changes ask for the password again (twofactor.go): said before the
		// files are picked, not after they were sent
		"Confirmed":  s.isConfirmed(r),
		"ConfirmURL": confirmURL(r.URL.RequestURI(), false),
	})
}

// attachCount is what became of the files of an upload.
type attachCount struct{ added, replaced, same int }

func (c attachCount) any() bool { return c.added+c.replaced+c.same > 0 }

// readUpload reads an uploaded script file up to scriptMaxFile bytes; problem
// is for the user.
func readUpload(fh *multipart.FileHeader) (data []byte, problem string) {
	f, err := fh.Open()
	if err != nil {
		return nil, "не удалось прочитать"
	}
	defer f.Close()
	if data, err = io.ReadAll(io.LimitReader(f, scriptMaxFile+1)); err != nil {
		return nil, "не удалось прочитать"
	}
	if int64(len(data)) > scriptMaxFile {
		return nil, "больше " + sizeLimit(scriptMaxFile)
	}
	return data, ""
}

// storeAttachment keeps an uploaded file at a place of the project (lang "")
// or of a language, instead of what the place held. data is the content if it
// has been read already. generated lists the files the server makes of the
// strings, where an attachment has no business; used is how much the
// project's files take, kept up to date here. It returns "" and counts the
// file, with an audit line for a file added or replaced by the user of r, or
// says in the user's words why the file was not taken.
func (s *Server) storeAttachment(r *http.Request, p *db.Project, lang, place string, fh *multipart.FileHeader, data []byte,
	generated map[string]bool, used *int64, count *attachCount) (problem string) {
	incoming := fh.Size
	if data != nil {
		incoming = int64(len(data))
	}
	switch {
	case incoming > attachMaxFile:
		return "больше " + sizeLimit(attachMaxFile)
	case lang != "" && generated[strings.ToLower(place)]:
		return "файл с таким именем locale собирает сам из переводов строк"
	}
	var prevSize int64
	if existing, err := s.db.AttachmentByPath(p.ID, lang, place); err == nil {
		prevSize = existing.Size
	} else if !errors.Is(err, sql.ErrNoRows) {
		log.Printf("attachments: %v", err)
		return "не удалось сохранить на сервере"
	}
	if *used-prevSize+incoming > attachMaxProject {
		return "вложениям проекта отведено " + sizeLimit(attachMaxProject) + ", и места не осталось"
	}
	var src io.Reader
	if data != nil {
		src = bytes.NewReader(data)
	} else {
		f, err := fh.Open()
		if err != nil {
			return "не удалось прочитать"
		}
		defer f.Close()
		src = f
	}
	tmpPath, hash, size, err := s.stageBlob(src)
	if err != nil {
		log.Printf("attachments: %v", err)
		return "не удалось сохранить на сервере"
	}
	defer os.Remove(tmpPath)

	s.blobMu.Lock()
	// Recheck the project quota against the live database under blobMu so
	// concurrent uploads cannot slip past the cap and replacements are
	// charged only the net change in size.
	liveUsed, _, err := s.db.AttachmentsSize(p.ID)
	if err != nil {
		s.blobMu.Unlock()
		log.Printf("attachments: %v", err)
		return "не удалось сохранить на сервере"
	}
	var livePrev int64
	if existing, err := s.db.AttachmentByPath(p.ID, lang, place); err == nil {
		livePrev = existing.Size
	} else if !errors.Is(err, sql.ErrNoRows) {
		s.blobMu.Unlock()
		log.Printf("attachments: %v", err)
		return "не удалось сохранить на сервере"
	}
	if size > attachMaxFile {
		s.blobMu.Unlock()
		return "больше " + sizeLimit(attachMaxFile)
	}
	if liveUsed-livePrev+size > attachMaxProject {
		s.blobMu.Unlock()
		return "вложениям проекта отведено " + sizeLimit(attachMaxProject) + ", и места не осталось"
	}
	if err := s.placeBlobLocked(tmpPath, hash); err != nil {
		s.blobMu.Unlock()
		log.Printf("attachments: %v", err)
		return "не удалось сохранить на сервере"
	}
	old, err := s.db.PutAttachment(p.ID, lang, place, hash, size, s.currentUser(r).ID)
	if err != nil {
		s.dropBlobLocked(hash)
		s.blobMu.Unlock()
		return err.Error()
	}
	if old != "" && old != hash {
		s.dropBlobLocked(old)
	}
	s.blobMu.Unlock()
	*used = liveUsed - livePrev + size
	// it goes into the game, and a script there runs on every player's computer
	file := logged(db.AttachmentDir(lang) + place)
	switch {
	case old == "":
		count.added++
		s.audit(r, "attachment added", "project=%s file=%s size=%d", p.Slug, file, size)
	case old == hash:
		count.same++
	default:
		count.replaced++
		s.audit(r, "attachment replaced", "project=%s file=%s size=%d", p.Slug, file, size)
	}
	return ""
}

// tlPlace reads, from the path a file has inside a folder picked whole, the
// language it belongs to and its place in that language's folder. The folder
// picked is tl itself, with a folder per language in it, or one language's.
func tlPlace(name string) (lang, place string, ok bool) {
	parts := strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) > 0 && strings.EqualFold(parts[0], "tl") {
		parts = parts[1:]
	}
	if len(parts) < 2 {
		return "", "", false // a file next to the languages' folders, not in one
	}
	return parts[0], strings.Join(parts[1:], "/"), true
}

// reCodeBlock finds, in a translation file, the blocks that are not strings:
// a language's own Python and styles.
var reCodeBlock = regexp.MustCompile(`(?m)^translate\s+\S+\s+(python|style)\b`)

// attachUpload takes files into the project: all of them into one folder of
// the project or of a language, a folder picked whole with the folders it
// has inside. A file put where one already is replaces it.
func (s *Server) attachUpload(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	// the page's language comes in the address: the body is not read yet
	back := attachURL(p.Slug, r.URL.Query().Get("lang"))
	// what runs in the game: the password again, before the files are read
	if !s.confirmed(w, r, back) {
		return
	}
	allowLong(w, true)
	r.Body = http.MaxBytesReader(w, r.Body, attachMaxRequest)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		s.setFlash(w, "err", "Не удалось загрузить: файлы вместе больше "+sizeLimit(attachMaxRequest)+" или форма повреждена. Загрузите их частями.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	defer r.MultipartForm.RemoveAll()

	lang := r.FormValue("scope")
	langs, _ := s.db.ListLanguages(p.ID)
	if lang != "" && !contains(langs, lang) {
		s.setFlash(w, "err", "В проекте нет языка «"+lang+"».")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	back = attachURL(p.Slug, lang)
	picked, folder := r.MultipartForm.File["files"], r.MultipartForm.File["folder"]
	if len(picked)+len(folder) == 0 {
		s.setFlash(w, "err", "Сначала выберите файлы или папку.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	var generated map[string]bool
	if lang != "" {
		generated = s.generatedTL(p.ID)
	}
	used, _, err := s.db.AttachmentsSize(p.ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	skipped := 0
	var count attachCount
	var problems []string
	take := func(fh *multipart.FileHeader, name string, fromFolder bool) {
		if fromFolder && leftover(name) {
			skipped++
			return
		}
		place, problem := attachPath(lang, r.FormValue("dir"), name)
		var data []byte
		if problem == "" && isScript(place) {
			// a file of translated strings is not an attachment: the game would
			// then have every one of its lines translated twice, which stops it
			if data, problem = readUpload(fh); problem == "" {
				if entries, _ := rpy.Parse(name, data); utf8.Valid(data) && len(entries) > 0 {
					problem = "это файл перевода строк: такие загружаются через «Импорт» на странице проекта"
				}
			}
		}
		if problem == "" {
			problem = s.storeAttachment(r, p, lang, place, fh, data, generated, &used, &count)
		}
		if problem != "" {
			problems = append(problems, name+" — "+problem)
		}
	}
	for _, fh := range picked {
		take(fh, fh.Filename, false)
	}
	inFolder := folderNames(r.MultipartForm, "folder")
	for i, fh := range folder {
		take(fh, inFolder[i], true)
	}

	var parts []string
	if count.added > 0 {
		parts = append(parts, "Добавлено: "+plural(count.added, "файл", "файла", "файлов")+" — в "+db.AttachmentDir(lang)+".")
	}
	if count.replaced > 0 {
		parts = append(parts, fmt.Sprintf("Заменено: %d.", count.replaced))
	}
	if count.same > 0 {
		parts = append(parts, fmt.Sprintf("Уже были такими же: %d.", count.same))
	}
	if skipped > 0 {
		parts = append(parts, fmt.Sprintf("Пропущено служебных и скомпилированных (.rpyc): %d.", skipped))
	}
	kind := "ok"
	if len(problems) > 0 {
		kind = "err"
		if len(problems) > 8 {
			problems = append(problems[:8], fmt.Sprintf("и ещё %d", len(problems)-8))
		}
		parts = append(parts, "Не взято: "+strings.Join(problems, "; ")+".")
	}
	if len(parts) == 0 {
		parts = append(parts, "В папке не нашлось файлов, которые стоит хранить.")
	}
	s.setFlash(w, kind, strings.Join(parts, " "))
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// attachment loads the file of the project an id stands for. On failure it
// has answered.
func (s *Server) attachment(w http.ResponseWriter, r *http.Request, p *db.Project, id string) (*db.Attachment, bool) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err == nil {
		var a *db.Attachment
		if a, err = s.db.Attachment(p.ID, n); err == nil {
			return a, true
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, strconv.ErrSyntax) && !errors.Is(err, strconv.ErrRange) {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	s.fail(w, r, http.StatusNotFound, "В проекте нет такого вложения — возможно, его уже удалили.")
	return nil, false
}

// attachDownload hands a file back. Always as a file to save: what was
// uploaded is never shown as a page of this site.
func (s *Server) attachDownload(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	a, ok := s.attachment(w, r, p, r.PathValue("num"))
	if !ok {
		return
	}
	f, err := os.Open(s.blobPath(a.Hash))
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "Содержимое файла "+a.GamePath()+" на сервере не найдено. Загрузите его заново.")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(a.Path)}))
	allowLong(w, false)
	http.ServeContent(w, r, "", time.Time{}, f)
}

func (s *Server) attachDelete(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	if !s.confirmed(w, r, attachURL(p.Slug, "")) {
		return
	}
	a, ok := s.attachment(w, r, p, r.FormValue("id"))
	if !ok {
		return
	}
	s.blobMu.Lock()
	deleted, err := s.db.DeleteAttachment(p.ID, a.ID)
	if err == nil {
		s.dropBlobLocked(deleted.Hash)
	}
	s.blobMu.Unlock()
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "attachment deleted", "project=%s file=%s", p.Slug, logged(a.GamePath()))
	s.setFlash(w, "ok", "Файл "+a.GamePath()+" удалён из вложений.")
	http.Redirect(w, r, attachURL(p.Slug, a.Lang), http.StatusSeeOther)
}

// ---------- the full archive ----------

// packed says that a file is compressed already, by its name: squeezing it
// again costs time and wins nothing.
func packed(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".avif", ".gif", ".ogg", ".opus", ".mp3", ".flac", ".webm", ".mp4", ".mkv",
		".ogv", ".zip", ".rpa", ".woff", ".woff2", ".7z", ".gz":
		return true
	}
	return false
}

// attachmentsFor picks, of a project's files, those a language's game needs:
// the project's own and the language's.
func attachmentsFor(all []db.Attachment, lang string) []db.Attachment {
	var out []db.Attachment
	for _, a := range all {
		if a.Lang == "" || a.Lang == lang {
			out = append(out, a)
		}
	}
	return out
}

// writeFullArchive writes a language as it lies in the game: game/tl/<lang>/
// with the files made of the strings and the language's own files beside
// them, and the project's files in game/. Unpacked over the folder of the
// game, it puts every file in its place.
//
// A language's file named like one made of the strings is left out: the game
// must not get two of them, and the strings are what the team works on.
func (s *Server) writeFullArchive(w io.Writer, byFile map[string][]rpy.Entry, lang string, files []db.Attachment) error {
	zw := zip.NewWriter(w)
	now := time.Now()
	if err := writeTL(zw, db.AttachmentDir(lang), byFile, lang, now); err != nil {
		return err
	}
	made := make(map[string]bool, len(byFile))
	for name := range byFile {
		made[strings.ToLower(name)] = true
	}
	for _, a := range files {
		if a.Lang != "" && made[strings.ToLower(a.Path)] {
			continue
		}
		method := zip.Deflate
		if packed(a.Path) {
			method = zip.Store
		}
		f, err := zw.CreateHeader(&zip.FileHeader{Name: a.GamePath(), Method: method, Modified: now})
		if err != nil {
			return err
		}
		src, err := os.Open(s.blobPath(a.Hash))
		if err != nil {
			return err
		}
		_, err = io.Copy(f, src)
		src.Close()
		if err != nil {
			return err
		}
	}
	return zw.Close()
}
