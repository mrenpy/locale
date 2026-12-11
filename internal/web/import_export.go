package web

import (
	"archive/zip"
	"bufio"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"locale/internal/db"
	"locale/internal/qa"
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

// ---------- export ----------

// What ?format= asks the export for (see exportLinks).
const (
	exportZip  = "zip"  // game/tl/<lang>/ as an archive; also what an address without a format gets
	exportFull = "full" // the same with the attachments, laid out from the folder that holds game/
	exportRPY  = "rpy"  // one file of game/tl/<lang>/, the one ?tl= names
)

// exportLang serves a language for download. A file of game/tl/<lang>/ is
// named by its place there (see rpy.TLPath): ?tl= narrows the archive to the
// files it names, and names the one file a .rpy download is. The full
// archive is always the whole language. Markup the game cannot read stops
// the download, unless ?force=1.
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
	q := r.URL.Query()
	back := projectURL(p.Slug, db.Filter{Lang: lang}, 1)
	format := q.Get("format")
	if format != exportFull && format != exportRPY {
		// an address without a format once gave every translation in one
		// file; the archive takes its place, as next to the files already in
		// game/tl that file gave Ren'Py two translations of each line
		format = exportZip
	}
	// the files asked for, nil for all of them; the form that picks them
	// says it is one (picked=1), so that ticking none does not mean all
	var picked map[string]bool
	if format != exportFull && (q.Has("tl") || q.Get("picked") == "1") {
		picked = map[string]bool{}
		for _, tl := range q["tl"] {
			picked[tl] = true
		}
	}
	switch {
	case format == exportRPY && len(picked) != 1:
		s.fail(w, r, http.StatusBadRequest, "Не указано, какой файл скачать.")
		return
	case picked != nil && len(picked) == 0:
		s.setFlash(w, "err", "Отметьте файлы, которые нужно скачать.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}

	rows, err := s.db.AllStringsForExport(p.ID, lang)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	byFile := map[string][]rpy.Entry{}
	broken := 0
	brokenIn := map[string]bool{} // the source files of the broken translations
	for _, row := range rows {
		file := rpy.TLPath(row.RefFile, row.RefRank == 1)
		if picked != nil && !picked[file] {
			continue
		}
		if row.Text != "" && row.QA == qa.Error {
			broken++
			brokenIn[row.RefFile] = true
		}
		byFile[file] = append(byFile[file], exportEntry(row, lang))
	}
	if picked != nil && len(byFile) == 0 {
		// taken out of the project, or renamed by a sync, since the page was shown
		s.setFlash(w, "err", "Этих файлов в проекте больше нет. Обновите страницу и выберите файлы снова.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}

	// Markup the game cannot read is better met here than in the game: show
	// the lines first. Their list has a button to download regardless; for
	// picked files the address of the list carries what was asked for, and
	// the button asks for the same (see stoppedExport).
	if broken > 0 && q.Get("force") != "1" {
		s.setFlash(w, "err", fmt.Sprintf("Экспорт остановлен: %s с ошибками разметки. В игре такие строки вызывают сбой или показываются испорченными.",
			plural(broken, "перевод", "перевода", "переводов")))
		f := db.Filter{Lang: lang, Status: db.StatusErrors}
		to := projectURL(p.Slug, f, 1)
		if picked != nil {
			if len(brokenIn) == 1 {
				for file := range brokenIn {
					f.File = file // all of them in one file: the list of that file
				}
			}
			v := filterValues(f)
			v.Set("export", format)
			for tl := range picked {
				v.Add("tl", tl)
			}
			sort.Strings(v["tl"])
			to = withQuery(projectURL(p.Slug, db.Filter{Lang: lang}, 1), v)
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
		return
	}

	name := rpy.ExportName(p.Name, lang)
	switch format {
	case exportFull:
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
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s_full.zip"`, name))
		if err := s.writeFullArchive(w, byFile, lang, files); err != nil {
			log.Printf("export %s (%s): %v", p.Slug, lang, err)
		}
	case exportRPY:
		for file, entries := range byFile { // the one file asked for
			// named as Ren'Py names it in game/tl/<lang>/, to go in its place
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(file)}))
			bw := bufio.NewWriterSize(w, 32<<10)
			err := writeTLFile(bw, entries, lang)
			if err == nil {
				err = bw.Flush()
			}
			if err != nil {
				log.Printf("export %s (%s): %v", p.Slug, lang, err)
			}
		}
	default:
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s_tl.zip"`, name))
		if err := writeTLArchive(w, byFile, lang); err != nil {
			log.Printf("export %s (%s): %v", p.Slug, lang, err)
		}
	}
}

// exportEntry is a string as the export writes it. A string without a
// translation goes out with its original text, as Ren'Py itself fills its
// templates. Leaving it out would do for a string the game has no block
// for, but not for one whose block in game/tl is an empty placeholder:
// half-translated, the game would show blank lines there. The import reads
// such a copy back as untranslated.
func exportEntry(row db.ExportRow, lang string) rpy.Entry {
	target := row.Text
	if target == "" {
		target = row.SourceText
	}
	return rpy.Entry{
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
}

// exportLinks are the ways to download a whole language: as an archive laid
// out like game/tl/, or — with the project's attachments — as an archive
// laid out like the folder of the game. Picked is where the form of picked
// files sends them; one file has its own link (see exportFileURL).
func exportLinks(slug, lang, force string) map[string]string {
	if lang == "" {
		return nil // nothing to export until the project has a language
	}
	base := toolURL(slug, lang, "export")
	v := url.Values{}
	if force != "" {
		v.Set("force", force)
	}
	v.Set("format", exportZip)
	zip := withQuery(base, v)
	v.Set("format", exportFull)
	return map[string]string{"Zip": zip, "Full": withQuery(base, v), "Picked": base}
}

// exportFileURL downloads one file of game/tl/<lang>/; tl is its place
// there (see rpy.TLPath).
func exportFileURL(slug, lang, tl string) string {
	return withQuery(toolURL(slug, lang, "export"), url.Values{"format": {exportRPY}, "tl": {tl}})
}

// againLink is a download that the errors of a language stopped, offered
// once more past the stop.
type againLink struct {
	URL, Label, Title string
}

// stoppedExport reads back from the address of the errors list the download
// of picked files that the errors stopped (see exportLang). It is nil when
// the list was opened otherwise: its button then downloads the whole
// language.
func stoppedExport(slug, lang string, q url.Values) *againLink {
	files, format := q["tl"], q.Get("export")
	if lang == "" || len(files) == 0 {
		return nil
	}
	again := withQuery(toolURL(slug, lang, "export"), url.Values{"format": {format}, "tl": files, "force": {"1"}})
	switch {
	case format == exportRPY && len(files) == 1:
		return &againLink{again, "Скачать " + path.Base(files[0]) + " как есть", "Скачать файл, не дожидаясь исправлений"}
	case format == exportZip:
		return &againLink{again, "Скачать выбранные как есть",
			fmt.Sprintf("Архив из %s, не дожидаясь исправлений", plural(len(files), "файла", "файлов", "файлов"))}
	}
	return nil
}

// writeTLArchive streams translations packed the way game/tl/ holds them: a
// folder named after the language with one .rpy per source file of the game,
// and common.rpy for the engine's own strings. Unpacked into game/tl/ over
// what is there, it replaces those files one for one and touches nothing else
// — which is why there is no single combined file to download: next to the
// old files it would give Ren'Py two translations of every line.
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
		f, err := zw.CreateHeader(&zip.FileHeader{Name: dir + name, Method: zip.Deflate, Modified: now})
		if err != nil {
			return err
		}
		if err := writeTLFile(f, byFile[name], lang); err != nil {
			return err
		}
	}
	return nil
}

// writeTLFile writes one file of game/tl/<lang>/: its dialogue first, then
// one strings block, as Ren'Py writes them.
func writeTLFile(w io.Writer, entries []rpy.Entry, lang string) error {
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].Kind == rpy.KindDialog && entries[j].Kind != rpy.KindDialog
	})
	return rpy.WriteExport(w, entries, lang)
}
