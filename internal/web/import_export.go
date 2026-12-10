package web

import (
	"archive/zip"
	"bufio"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"locale/internal/db"
	"locale/internal/rpy"
)

func (s *Server) importFiles(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	back := "/" + p.Slug
	user := s.currentUser(r)
	admin := s.isAdmin(user)
	maxBody := int64(importMaxRequest)
	if admin {
		maxBody = attachMaxRequest
	}
	// a tl folder picked whole brings pictures and fonts along, hence the room for admins
	allowLong(w, true) // a folder of pictures over a slow connection
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		s.setFlash(w, "err", "Не удалось загрузить: файлы слишком большие (максимум "+sizeLimit(maxBody)+" за раз) или форма повреждена.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	defer r.MultipartForm.RemoveAll()
	files, folder := r.MultipartForm.File["files"], r.MultipartForm.File["folder"]
	if len(files)+len(folder) == 0 {
		s.setFlash(w, "err", "Сначала выберите .rpy файлы или папку tl.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	inFolder := folderNames(r.MultipartForm, "folder")
	for _, name := range inFolder {
		// the folder of the whole game has thousands of files that are not the
		// translation's, and nothing here could tell which of them are
		if first, _, _ := strings.Cut(strings.ReplaceAll(name, `\`, "/"), "/"); strings.EqualFold(first, "game") {
			s.setFlash(w, "err", "Папка game целиком не принимается: выберите папку tl внутри неё или папку одного языка в tl.")
			http.Redirect(w, r, back, http.StatusSeeOther)
			return
		}
	}
	overwrite := r.FormValue("overwrite") == "1"
	if overwrite && s.backupKeep > 0 {
		// replacing translations in bulk: keep a way back to the state before it
		s.backupIfOlder(backupBeforeBulk)
	}
	// An admin's import brings the strings themselves: new ones, and what an
	// original says, who says it and the statements around it — all of which
	// go into the game as code. Anyone else's brings translations of the
	// strings the project has, and nothing more.
	importer := s.db.ImportTranslations
	if admin {
		importer = s.db.ImportEntries
	}

	var total db.ImportResult
	var problems []string
	imported := 0
	langs := map[string]bool{}         // languages the imported files translate into
	had, _ := s.db.ListLanguages(p.ID) // an admin's import adds those it brings
	take := func(name string, entries []rpy.Entry) {
		if problem := badImportLanguage(name, entries); problem != "" {
			problems = append(problems, problem)
			return
		}
		res, err := importer(p.ID, entries, overwrite, user.ID)
		if err != nil {
			problems = append(problems, name+": "+err.Error())
			return
		}
		total.Add(res)
		imported++
		for _, e := range entries {
			langs[e.Lang] = true
		}
	}
	for _, fh := range files {
		entries, problem := readTL(fh)
		if problem != "" {
			problems = append(problems, problem)
			continue
		}
		take(fh.Filename, entries)
	}

	// A tl folder picked whole: every language in it but None, which is the
	// game's own. Files of translated strings are imported like those picked
	// one by one; the rest — a language's scripts, pictures, fonts — is what
	// attachments are (see attach.go), and goes there at the place it has.
	type extra struct {
		fh                *multipart.FileHeader
		name, lang, place string
		data              []byte
	}
	confirmed := admin && s.isConfirmed(r)
	var extras []extra
	var mixed []string
	none, junk, stray := 0, 0, 0
	notAllowed, unconfirmed := 0, 0
	for i, fh := range folder {
		name := inFolder[i]
		lang, place, ok := tlPlace(name)
		switch {
		case !ok:
			stray++
			continue
		case strings.EqualFold(lang, "None"):
			none++
			continue
		case leftover(name):
			junk++
			continue
		}
		if !reLangCode.MatchString(lang) {
			problems = append(problems, name+" — «"+lang+"» не похоже на папку языка")
			continue
		}
		var data []byte
		if isScript(place) {
			var problem string
			if data, problem = readUpload(fh); problem == "" && !utf8.Valid(data) {
				problem = "не UTF-8 (файлы Ren'Py должны быть в UTF-8)"
			}
			if problem != "" {
				problems = append(problems, name+" — "+problem)
				continue
			}
			if entries, _ := rpy.Parse(name, data); len(entries) > 0 {
				other := ""
				for _, e := range entries {
					if e.Lang != lang {
						other = e.Lang
					}
				}
				if other != "" {
					problems = append(problems, name+" — лежит в папке языка «"+lang+"», а переводит на «"+other+"»")
					continue
				}
				if reCodeBlock.Match(data) {
					mixed = append(mixed, place)
				}
				take(name, entries)
				continue
			}
		}
		switch {
		case !admin:
			notAllowed++ // scripts are code: attachments are an admin's to add
		case !confirmed:
			// attachments ask for the password again (twofactor.go), here as on
			// their own page; the translations are taken all the same
			unconfirmed++
		default:
			extras = append(extras, extra{fh, name, lang, place, data})
		}
	}
	var attached attachCount
	if len(extras) > 0 {
		known, err := s.db.ListLanguages(p.ID)
		if err != nil {
			log.Printf("import %s: list languages: %v", p.Slug, err)
			problems = append(problems, "не удалось проверить языки проекта для вложений")
		} else if used, _, err := s.db.AttachmentsSize(p.ID); err != nil {
			log.Printf("import %s: attachments size: %v", p.Slug, err)
			problems = append(problems, "не удалось проверить размер вложений проекта")
		} else {
			generated := s.generatedTL(p.ID)
			for _, x := range extras {
				var problem string
				place := x.place
				if !contains(known, x.lang) {
					problem = "в проекте нет языка «" + x.lang + "»: в его папке не нашлось файлов перевода"
				} else if place, problem = attachPath(x.lang, "", x.place); problem == "" {
					problem = s.storeAttachment(r, p, x.lang, place, x.fh, x.data, generated, &used, &attached)
				}
				if problem != "" {
					problems = append(problems, x.name+" — "+problem)
				}
			}
		}
	}

	// what needs no translator is filled in at once: lines without words, and
	// strings this server has translated before (see db.AutoFill) — in the
	// languages the project has
	if known, err := s.db.ListLanguages(p.ID); err == nil {
		for lang := range langs {
			if !contains(known, lang) {
				delete(langs, lang)
			}
		}
	}
	var filled db.AutoFillResult
	if r.FormValue("autofill") == "1" {
		for lang := range langs {
			res, err := s.db.AutoFill(p.ID, lang, s.currentUser(r).ID)
			if err != nil {
				log.Printf("autofill %s (%s): %v", p.Slug, lang, err)
				continue
			}
			filled.Add(res)
		}
	}

	if imported > 0 {
		// written for every import, whatever its counts: an admin's brings
		// what goes into the game as code — who says a line, the statements
		// around it (see importer) — and nothing counts those
		s.audit(r, "import", "project=%s files=%d strings=%d new=%d added=%d replaced=%d",
			p.Slug, imported, total.New+total.Existing, total.New, total.TrAdded, total.TrUpdated)
		added := make([]string, 0, len(langs))
		for lang := range langs {
			if !contains(had, lang) {
				added = append(added, lang)
			}
		}
		sort.Strings(added)
		for _, lang := range added {
			s.audit(r, "language added", "project=%s lang=%s from=import", p.Slug, lang)
		}
	}

	var parts []string
	if imported > 0 && s.isAdmin(user) {
		parts = append(parts, fmt.Sprintf("Импорт: %s, %s (новых: %d).",
			plural(imported, "файл", "файла", "файлов"),
			plural(total.New+total.Existing, "строка", "строки", "строк"), total.New))
	} else if imported > 0 {
		parts = append(parts, fmt.Sprintf("Импорт переводов: %s, %s проекта.",
			plural(imported, "файл", "файла", "файлов"),
			plural(total.Existing, "строка", "строки", "строк")))
	}
	if imported > 0 {
		tr := fmt.Sprintf("Переводы: добавлено %d", total.TrAdded)
		if total.TrUpdated > 0 {
			tr += fmt.Sprintf(", заменено %d", total.TrUpdated)
		}
		if total.TrKept > 0 {
			tr += fmt.Sprintf(", отличаются от файла и оставлены как были: %d", total.TrKept)
		}
		if total.Untranslated > 0 {
			tr += fmt.Sprintf(", пустых или совпадающих с оригиналом: %d", total.Untranslated)
		}
		parts = append(parts, tr+".")
		if note := autoFillNote(filled); note != "" {
			parts = append(parts, note)
		}
	}
	// what a translator's import leaves to an admin
	if total.Unknown > 0 {
		parts = append(parts, fmt.Sprintf("Строк, которых нет в проекте: %d — переводы к ним не взяты. Новые строки добавляет админ, импортом или сверкой.", total.Unknown))
	}
	if total.Differs > 0 {
		parts = append(parts, fmt.Sprintf("Реплик, у которых оригинал в файле не такой, как в проекте: %d — переводы к ним не взяты: они сделаны к другим словам (файлы от другой версии игры?).", total.Differs))
	}
	if total.Around > 0 {
		parts = append(parts, fmt.Sprintf("Реплик, у которых в файле другой говорящий или другое рядом с репликой (voice, with …): %d — взят только перевод, остальное в проекте не менялось: это меняет админ.", total.Around))
	}
	if len(total.NoLanguage) > 0 {
		names := strings.Join(total.NoLanguage, ", ")
		if total.MoreLanguage {
			names += " и другие"
		}
		parts = append(parts, "Языков нет в проекте: "+names+" — их переводы не взяты. Язык добавляет админ.")
	}
	if attached.any() {
		note := fmt.Sprintf("Вложения языков: добавлено %d", attached.added)
		if attached.replaced > 0 {
			note += fmt.Sprintf(", заменено %d", attached.replaced)
		}
		if attached.same > 0 {
			note += fmt.Sprintf(", уже были такими же: %d", attached.same)
		}
		parts = append(parts, note+".")
	}
	if notAllowed > 0 {
		parts = append(parts, fmt.Sprintf("Файлов, которые не перевод строк, в папке %d: вложения добавляет только админ, они не взяты.", notAllowed))
	}
	if unconfirmed > 0 {
		parts = append(parts, fmt.Sprintf("Файлов, которые не перевод строк, в папке %d: они стали бы вложениями, а для этого нужно подтвердить пароль — на странице вложений. Затем импортируйте папку снова.", unconfirmed))
	}
	if len(mixed) > 0 {
		parts = append(parts, "В "+strings.Join(mixed, ", ")+" рядом с переводом строк есть блоки python или style: при экспорте locale собирает такой файл из строк, и эти блоки в него не попадут. Вынесите их в отдельный файл и добавьте его во вложения.")
	}
	var left []string
	if none > 0 {
		left = append(left, fmt.Sprintf("папка None (%s)", plural(none, "файл", "файла", "файлов")))
	}
	if junk > 0 {
		left = append(left, fmt.Sprintf("служебные и скомпилированные (.rpyc): %d", junk))
	}
	if stray > 0 {
		left = append(left, fmt.Sprintf("файлы вне папок языков: %d", stray))
	}
	if len(left) > 0 {
		parts = append(parts, "Не тронуты: "+strings.Join(left, "; ")+".")
	}
	if len(problems) > 0 {
		if len(problems) > 12 {
			problems = append(problems[:12], fmt.Sprintf("и ещё %d", len(problems)-12))
		}
		parts = append(parts, "Пропущено: "+strings.Join(problems, "; ")+".")
	}
	kind := "ok"
	if imported == 0 && !attached.any() {
		kind = "err"
	}
	if len(parts) == 0 {
		parts = append(parts, "В папке не нашлось ни файлов перевода, ни вложений.")
	}
	s.setFlash(w, kind, strings.Join(parts, " "))
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// readTL reads an uploaded translation file. If it cannot be used, it says
// why in words fit to show the user.
func readTL(fh *multipart.FileHeader) (entries []rpy.Entry, problem string) {
	if !strings.HasSuffix(strings.ToLower(fh.Filename), ".rpy") {
		return nil, fh.Filename + " — не .rpy файл"
	}
	data, problem := readUpload(fh)
	if problem != "" {
		return nil, fh.Filename + " — " + problem
	}
	if !utf8.Valid(data) {
		return nil, fh.Filename + " — не UTF-8 (файлы Ren'Py должны быть в UTF-8)"
	}
	entries, _ = rpy.Parse(fh.Filename, data)
	if len(entries) == 0 {
		return nil, fh.Filename + " — нет блоков translate (нужны файлы из game/tl/<язык>/)"
	}
	return entries, ""
}

// badImportLanguage checks the language codes named in a translation file:
// None belongs to the game itself, codes must match Ren'Py's folder naming
// (reLangCode), and names taken by a page of the project (such as /Game/context)
// cannot be used as languages.
func badImportLanguage(filename string, entries []rpy.Entry) string {
	for _, e := range entries {
		switch {
		case strings.EqualFold(e.Lang, "None"):
			return filename + " — язык «" + e.Lang + "» принадлежит самой игре, а не переводу"
		case !reLangCode.MatchString(e.Lang):
			return filename + " — «" + e.Lang + "» не похоже на имя языка (латинские буквы, цифры и _, до 32 символов)"
		case db.ReservedLanguages[strings.ToLower(e.Lang)]:
			return filename + " — язык «" + e.Lang + "» назвать так нельзя: это слово занято адресом страницы проекта"
		}
	}
	return ""
}

// syncSources compares the project with a fresh set of the game's strings:
// what is no longer in the game is marked obsolete, what is new is added.
// See db.SyncSources. All files are judged together, and a file that cannot
// be read cancels the whole sync — half a set would bury living strings.
func (s *Server) syncSources(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	back := "/" + p.Slug
	allowLong(w, true)
	r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		s.setFlash(w, "err", "Не удалось загрузить: файлы слишком большие (максимум 64 МБ) или форма повреждена.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	defer r.MultipartForm.RemoveAll()

	var all []rpy.Entry
	var problems []string
	for _, fh := range r.MultipartForm.File["files"] {
		entries, problem := readTL(fh)
		if problem != "" {
			problems = append(problems, problem)
			continue
		}
		all = append(all, entries...)
	}
	switch {
	case len(problems) > 0:
		s.setFlash(w, "err", "Сверка не выполнена, ничего не изменено: "+strings.Join(problems, "; ")+".")
	case len(all) == 0:
		s.setFlash(w, "err", "Сначала выберите свежие .rpy файлы игры.")
	default:
		if s.backupKeep > 0 {
			s.backupIfOlder(backupBeforeBulk)
		}
		// "this is the whole game": files the set lacks are gone from the game
		complete := r.FormValue("complete") == "1"
		res, err := s.db.SyncSources(p.ID, all, complete)
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		if res.Refused {
			s.setFlash(w, "err", fmt.Sprintf("Сверка не выполнена, ничего не изменено: набор назван полным, но в нём нет большей части файлов проекта (%s: %s). Загрузите все файлы из game/tl/<свежий язык>/ или снимите отметку «Это вся игра».",
				plural(len(res.Retired), "файла", "файлов", "файлов"), someOf(res.Retired, 4)))
			break
		}
		// written for every sync, whatever its counts: it rewrites who says
		// a line and the statements around it, and nothing counts those
		s.audit(r, "sync", "project=%s strings=%d new=%d obsolete=%d revived=%d whole=%t",
			p.Slug, res.Current, res.New, res.Obsoleted, res.Revived, complete)
		msg := fmt.Sprintf("Сверка выполнена: в наборе %s. Новых: %d, устарело: %d, вернулось в работу: %d.",
			plural(res.Current, "строка", "строки", "строк"), res.New, res.Obsoleted, res.Revived)
		if n := len(res.Retired); n > 0 {
			msg += fmt.Sprintf(" Файлов в игре больше нет, их строки стали устаревшими: %s.", someOf(res.Retired, 6))
		}
		if n := len(res.Untouched); n > 0 {
			msg += fmt.Sprintf(" Не затронуты файлы, которых нет в наборе: %s.", someOf(res.Untouched, 4))
		}
		// the new version's new strings may be ones that are known already
		if res.New > 0 {
			var filled db.AutoFillResult
			langs, _ := s.db.ListLanguages(p.ID)
			for _, lang := range langs {
				if one, err := s.db.AutoFill(p.ID, lang, s.currentUser(r).ID); err == nil {
					filled.Add(one)
				}
			}
			if note := autoFillNote(filled); note != "" {
				msg += " " + note
			}
		}
		s.setFlash(w, "ok", msg)
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// someOf lists up to n names and says how many more there are.
func someOf(names []string, n int) string {
	if len(names) <= n {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s и ещё %d", strings.Join(names[:n], ", "), len(names)-n)
}

func (s *Server) exportLang(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	allowLong(w, false) // the full archive carries the attachments, up to a gigabyte
	// Markup the game cannot read is better met here than in the game: show
	// the lines first. The list has a button to export regardless.
	if r.URL.Query().Get("force") != "1" {
		problems, _, err := s.db.IssueCounts(p.ID, lang, "")
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		if problems > 0 {
			s.setFlash(w, "err", fmt.Sprintf("Экспорт остановлен: %s с ошибками разметки. В игре такие строки вызывают сбой или показываются испорченными.",
				plural(problems, "перевод", "перевода", "переводов")))
			http.Redirect(w, r, projectURL(p.Slug, db.Filter{Lang: lang, Status: db.StatusErrors}, 1), http.StatusSeeOther)
			return
		}
	}
	rows, err := s.db.AllStringsForExport(p.ID, lang)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	format := r.URL.Query().Get("format")
	packedArchive := format == "zip" || format == "full"
	var entries []rpy.Entry
	var byFile map[string][]rpy.Entry
	if packedArchive {
		byFile = map[string][]rpy.Entry{}
	} else {
		entries = make([]rpy.Entry, 0, len(rows))
	}
	for _, row := range rows {
		// A string without a translation goes out with its original text, as
		// Ren'Py itself fills its templates. Leaving it out would do for a
		// string the game has no block for, but not for one whose block in
		// game/tl is an empty placeholder: half-translated, the game would
		// show blank lines there. The import reads such a copy back as
		// untranslated.
		target := row.Text
		if target == "" {
			target = row.SourceText
		}
		e := rpy.Entry{
			Kind:      row.Kind,
			Lang:      lang,
			RenpyID:   row.RenpyID,
			Source:    row.SourceText,
			Target:    target,
			Speaker:   row.Speaker,
			SayFlags:  row.SayFlags,
			Pre:       row.Pre,
			SourceRef: row.SourceRef,
			Seq:       row.Seq,
		}
		if packedArchive {
			file := rpy.TLPath(row.RefFile, row.RefRank == 1)
			byFile[file] = append(byFile[file], e)
		} else {
			entries = append(entries, e)
		}
	}

	if format == "full" {
		// the translation with the files that go into the game along with it
		// (see attach.go), laid out from the folder that holds game/
		all, err := s.db.Attachments(p.ID)
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		files := attachmentsFor(all, lang)
		for _, a := range files {
			if !s.blobKept(a.Hash) {
				// better said now than found out from an archive that lacks a file
				s.setFlash(w, "err", "Архив не собран: содержимое вложения "+a.GamePath()+" на сервере не найдено. Загрузите этот файл заново.")
				http.Redirect(w, r, attachURL(p.Slug, lang), http.StatusSeeOther)
				return
			}
		}
		name := strings.TrimSuffix(rpy.FileName(p.Name, lang), ".rpy") + "_full.zip"
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
		if err := s.writeFullArchive(w, byFile, lang, files); err != nil {
			log.Printf("export %s (%s): %v", p.Slug, lang, err)
		}
		return
	}
	if format != "zip" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, rpy.FileName(p.Name, lang)))
		bw := bufio.NewWriterSize(w, 32<<10)
		if err := rpy.WriteExport(bw, entries, lang); err != nil {
			log.Printf("export %s (%s): %v", p.Slug, lang, err)
			return
		}
		if err := bw.Flush(); err != nil {
			log.Printf("export %s (%s): %v", p.Slug, lang, err)
		}
		return
	}

	name := strings.TrimSuffix(rpy.FileName(p.Name, lang), ".rpy") + "_tl.zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	if err := writeTLArchive(w, byFile, lang); err != nil {
		log.Printf("export %s (%s): %v", p.Slug, lang, err)
	}
}

// exportLinks are the ways to download a language: as an archive laid out
// like game/tl/, as one combined .rpy file, or — with the project's
// attachments — as an archive laid out like the folder of the game.
func exportLinks(slug, lang, force string) map[string]string {
	if lang == "" {
		return nil // nothing to export until the project has a language
	}
	base := toolURL(slug, lang, "export")
	v := url.Values{}
	if force != "" {
		v.Set("force", force)
	}
	file := withQuery(base, v)
	v.Set("format", "zip")
	zip := withQuery(base, v)
	v.Set("format", "full")
	return map[string]string{"Zip": zip, "File": file, "Full": withQuery(base, v)}
}

// writeTLArchive streams translations packed the way game/tl/ holds them: a
// folder named after the language with one .rpy per source file of the game,
// and common.rpy for the engine's own strings. Unpacked into game/tl/ over
// what is there, it replaces those files one for one and touches nothing else
// — which a single combined file cannot do: next to the old files it would
// give Ren'Py two translations of every line.
//
// Each file has its dialogue first, then one strings block, as Ren'Py
// writes them.
func writeTLArchive(w io.Writer, byFile map[string][]rpy.Entry, lang string) error {
	zw := zip.NewWriter(w)
	if err := writeTL(zw, lang+"/", byFile, lang, time.Now()); err != nil {
		return err
	}
	return zw.Close()
}

// writeTL writes the translation files of a language into an archive, each
// under dir.
func writeTL(zw *zip.Writer, dir string, byFile map[string][]rpy.Entry, lang string, now time.Time) error {
	names := make([]string, 0, len(byFile))
	for name := range byFile {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		entries := byFile[name]
		sort.SliceStable(entries, func(i, j int) bool {
			return entries[i].Kind == rpy.KindDialog && entries[j].Kind != rpy.KindDialog
		})
		f, err := zw.CreateHeader(&zip.FileHeader{Name: dir + name, Method: zip.Deflate, Modified: now})
		if err != nil {
			return err
		}
		if err := rpy.WriteExport(f, entries, lang); err != nil {
			return err
		}
	}
	return nil
}
