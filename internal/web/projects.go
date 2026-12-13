package web

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"locale/internal/db"
	"locale/internal/qa"
	"locale/internal/rpy"
)

// ---------- projects ----------

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	projects, err := s.db.ListProjects(u.ID, s.isAdmin(u))
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	ids := make([]int64, len(projects))
	for i, p := range projects {
		ids[i] = p.ID
	}
	langProgress, totals, _ := s.db.AllLanguageProgress(ids)
	type card struct {
		db.Project
		Strings int
		Langs   []db.LangProgress
	}
	cards := make([]card, 0, len(projects))
	for _, p := range projects {
		cards = append(cards, card{p, totals[p.ID], langProgress[p.ID]})
	}
	s.page(w, r, "projects", map[string]any{"Title": "Проекты", "Projects": cards, "Section": "projects"})
}

func (s *Server) newProjectForm(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Создавать проекты могут только админы.")
		return
	}
	s.page(w, r, "project_new", map[string]any{"Title": "Новый проект", "Section": "projects"})
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Создавать проекты могут только админы.")
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || utf8.RuneCountInString(name) > 100 {
		s.setFlash(w, "err", "Укажите название проекта (до 100 символов).")
		http.Redirect(w, r, "/new", http.StatusSeeOther)
		return
	}
	id, err := s.db.CreateProject(name)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	p, err := s.db.ProjectByID(id)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "project created", "project=%s name=%s", p.Slug, logged(p.Name))
	http.Redirect(w, r, "/"+p.Slug, http.StatusSeeOther)
}

// project loads the project named in the address and checks access. On
// failure it has already written the response.
func (s *Server) project(w http.ResponseWriter, r *http.Request, adminOnly bool) (*db.Project, bool) {
	u := s.currentUser(r)
	var p *db.Project
	var err error
	if isReadOnly(r) {
		p, err = s.db.ProjectBySlugRead(r.PathValue("project"))
	} else {
		p, err = s.db.ProjectBySlug(r.PathValue("project"))
	}
	if err == nil {
		var member bool
		if isReadOnly(r) {
			member, err = s.db.CanAccessProjectRead(u.ID, p.ID, s.isAdmin(u))
		} else {
			member, err = s.db.CanAccessProject(u.ID, p.ID, s.isAdmin(u))
		}
		if err == nil && !member {
			err = sql.ErrNoRows
		}
	}
	if err != nil {
		// one answer for a project that does not exist and for one this user
		// is not in: an address is a name now, and names can be guessed
		msg := "Такого проекта нет."
		if !s.isAdmin(u) {
			msg = "Такого проекта нет — или вы не его участник."
		}
		s.fail(w, r, http.StatusNotFound, msg)
		return nil, false
	}
	if adminOnly && !s.isAdmin(u) {
		s.fail(w, r, http.StatusForbidden, "Это может делать только админ.")
		return nil, false
	}
	return p, true
}

type link struct {
	Label string
	URL   string
	Cur   bool
	Count int
	Pct   int
	Value string
}

type pageLink struct {
	N   int
	URL string
	Cur bool
	Gap bool // an ellipsis instead of a link
}

// pageLinks builds "1 … 4 5 [6] 7 8 … 12".
func pageLinks(cur, pages int, mk func(int) string) []pageLink {
	var out []pageLink
	prev := 0
	for n := 1; n <= pages; n++ {
		if n != 1 && n != pages && (n < cur-2 || n > cur+2) {
			continue
		}
		if n-prev > 1 {
			out = append(out, pageLink{Gap: true})
		}
		out = append(out, pageLink{N: n, URL: mk(n), Cur: n == cur})
		prev = n
	}
	return out
}

func (s *Server) projectPage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	u := s.currentUser(r)
	lang, langs, ok := s.language(w, r, p)
	if !ok {
		return
	}
	f := filterFrom(lang, r.URL.Query(), langs)
	page := atoiDef(r.URL.Query().Get("page"), 1)

	var (
		rows      []db.StringRow
		dupGroups []db.DuplicateGroup
		total     int
		err       error
	)
	if f.Status == db.StatusDuplicates {
		dupGroups, total, err = s.db.ListDuplicateGroupsPage(p.ID, f, page, perPage)
	} else {
		rows, total, err = s.db.ListStrings(p.ID, f, page, perPage)
	}
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	pages := max((total+perPage-1)/perPage, 1)
	if page > pages { // e.g. a stale link after strings left the filter
		http.Redirect(w, r, projectURL(p.Slug, f, pages), http.StatusSeeOther)
		return
	}

	w.Header().Add("Vary", "HX-Target")
	listOnly := r.Header.Get("HX-Target") == "list"

	type fileItem struct {
		db.FileProgress
		URL      string
		Cur      bool
		Download fileDownload // anyone's: the file of game/tl/<lang>/ this one is translated in
		Menu     *fileMenu    // an admin's, shared by every file; filled in once the runs are known
	}
	menu := &fileMenu{}
	var (
		stats       db.Progress
		scope       db.Progress
		gameFiles   []fileItem
		engineFiles []fileItem
		engine      db.Progress // Ren'Py's built-in files, shown as one folded group
		engineOpen  bool
		tlFiles     []tlFile // what the Export menu offers to pick
		langTabs    []link
		startURL    string
		chars       map[string]db.Character
	)
	if listOnly {
		// live search only replaces #list: skip file list, all-language progress,
		// full-table speaker scan, members and sidebar queries
		scope, _ = s.db.ScopeProgress(p.ID, f.Lang, f.File)
		stats = scope
		if stats.Total == 0 && (f.File != "" || total > 0) {
			stats.Total = 1 // keep status tabs and "Ничего не найдено" visible
		}
		chars, _ = s.db.Characters(p.ID)
	} else {
		files, st, _ := s.db.FileStats(p.ID, f.Lang)
		stats = st
		langProgress, _, _ := s.db.LanguageProgress(p.ID)

		// the files of game/tl/<lang>/ the export writes: one for each file of
		// the game, and common.rpy for all of Ren'Py's own (see rpy.TLPath)
		tlFiles = tlFilesOf(files)
		tlDone := make(map[string]int, len(tlFiles))
		for _, tf := range tlFiles {
			tlDone[tf.Path] = tf.Done()
		}

		// counts on the status tabs follow the file filter
		scope = stats
		for _, fp := range files {
			if fp.File == "" {
				continue // strings without a location cannot be filtered by file
			}
			ff := f
			ff.File = fp.File
			tl := rpy.TLPath(fp.File, fp.Engine)
			download := fileDownload{exportFileURL(p.Slug, f.Lang, tl), path.Base(tl), fp.Engine, tlDone[tl] == 0}
			it := fileItem{fp, projectURL(p.Slug, ff, 1), fp.File == f.File, download, menu}
			if it.Cur {
				scope = fp.Progress
			}
			if fp.Engine {
				engineFiles = append(engineFiles, it)
				engine.Total += fp.Total
				engine.Translated += fp.Translated
				engine.Approved += fp.Approved
				engineOpen = engineOpen || it.Cur
			} else {
				gameFiles = append(gameFiles, it)
			}
		}

		langTabs = make([]link, 0, len(langProgress))
		for _, lp := range langProgress {
			lf := f
			lf.Lang = lp.Lang
			langTabs = append(langTabs, link{Label: lp.Lang, URL: projectURL(p.Slug, lf, 1), Cur: lp.Lang == f.Lang, Pct: lp.Ready()})
		}

		// "Start translating": the first untranslated string within the file filter
		uf := db.Filter{Lang: f.Lang, Status: "untranslated", File: f.File}
		if f.Lang != "" {
			if num, _ := s.db.FirstMatch(p.ID, uf); num != 0 {
				startURL = stringURL(p.Slug, num, uf)
			}
		}

		chars, _ = s.db.Characters(p.ID)
	}
	allFiles := f
	allFiles.File = ""

	statusTabs := []link{
		{Label: "Все", Value: "", Count: scope.Total},
		{Label: "Не переведено", Value: "untranslated", Count: scope.Remaining()},
		{Label: "Переведено", Value: "translated", Count: scope.Translated},
		{Label: "Одобрено", Value: "approved", Count: scope.Approved},
	}
	// what the checks found; these tabs, like the next, appear once there is something in them
	problems, remarks, _ := s.db.IssueCounts(p.ID, f.Lang, f.File)
	if problems > 0 || f.Status == db.StatusErrors {
		statusTabs = append(statusTabs, link{Label: "Ошибки", Value: db.StatusErrors, Count: problems})
	}
	if remarks > 0 || f.Status == db.StatusWarnings {
		statusTabs = append(statusTabs, link{Label: "Замечания", Value: db.StatusWarnings, Count: remarks})
	}
	// what a model translated and nobody has gone over yet
	if drafts, _ := s.db.MachineCount(p.ID, f.Lang, f.File); drafts > 0 || f.Status == db.StatusMachine {
		statusTabs = append(statusTabs, link{Label: "От модели", Value: db.StatusMachine, Count: drafts})
	}
	// what the two-phase model review flagged and nobody has resolved yet
	reviewCount, _ := s.db.LiveFindingsCountInFile(p.ID, f.Lang, f.File)
	if reviewCount > 0 || f.Status == db.StatusReview {
		statusTabs = append(statusTabs, link{Label: "Проверка", Value: db.StatusReview, Count: reviewCount})
	}
	// distinct source texts with more than one translation in this language
	if dups, _ := s.db.DuplicateGroupCount(p.ID, f.Lang, f.File); dups > 0 || f.Status == db.StatusDuplicates {
		statusTabs = append(statusTabs, link{Label: "Дубликаты", Value: db.StatusDuplicates, Count: dups})
	}
	// strings the game no longer has
	if gone, _ := s.db.ObsoleteCount(p.ID, f.File); gone > 0 || f.Status == db.StatusObsolete {
		statusTabs = append(statusTabs, link{Label: "Устаревшие", Value: db.StatusObsolete, Count: gone})
	}
	for i := range statusTabs {
		sf := f
		sf.Status = statusTabs[i].Value
		statusTabs[i].URL = projectURL(p.Slug, sf, 1)
		statusTabs[i].Cur = f.Status == statusTabs[i].Value
	}
	// A list that has been narrowed down — a tab of translations, or a search —
	// can be acted on a page at a time: every row with a translation gets a
	// box, and the ticked ones are approved or, by an admin, lose their
	// translation. On the lists of what waits for approval the boxes start
	// ticked, unless the game could not show the translation: there one reads
	// the page and unticks. Elsewhere one ticks what is meant.
	admin := s.isAdmin(u)
	waiting := f.Status == "translated" || f.Status == db.StatusMachine
	narrowed := waiting || f.Q != "" || f.Status == "approved" || f.Status == db.StatusErrors || f.Status == db.StatusWarnings
	picking, canApprove := false, false
	var findingsByString map[int64]db.Finding
	if len(rows) > 0 && (reviewCount > 0 || f.Status == db.StatusReview) {
		ids := make([]int64, len(rows))
		for i, sr := range rows {
			ids[i] = sr.ID
		}
		findingsByString, _ = s.db.FindingsForStrings(p.ID, f.Lang, ids)
	}
	type row struct {
		db.StringRow
		URL     string
		Who     who
		Issues  []qa.Issue  // what the checks say, for rows that have something
		Finding *db.Finding // active review finding on this string, if any
		Pick    string      // names the translation as shown here; see approveMany and clearMany
		PickOn  bool
	}
	list := make([]row, len(rows))
	for i, sr := range rows {
		list[i] = row{StringRow: sr, URL: stringURL(p.Slug, sr.Num, f), Who: describe(chars, sr.Speaker)}
		if fnd, ok := findingsByString[sr.ID]; ok {
			copyFnd := fnd
			list[i].Finding = &copyFnd
		}
		if sr.QA != qa.None {
			for _, issue := range qa.Check(sr.SourceText, sr.Text, sr.Kind == rpy.KindDialog) {
				// on an approved translation only what breaks the game is
				// still said: the rest was seen and meant
				if issue.IsError() || sr.Status != "approved" {
					list[i].Issues = append(list[i].Issues, issue)
				}
			}
		}
		// a box where there is something to do: approve what is not approved
		// yet, or, for an admin, remove any translation
		if approvable := sr.Status != "approved"; narrowed && sr.Text != "" && !sr.Obsolete && (approvable || admin) {
			list[i].Pick = strconv.Itoa(sr.Num) + "." + db.TextMark(sr.Text)
			list[i].PickOn = waiting && sr.QA != qa.Error
			picking = true
			canApprove = canApprove || approvable
		}
	}
	bulkURL := func(action string) string {
		v := filterValues(f) // to come back to the same list
		if page > 1 {
			v.Set("page", strconv.Itoa(page))
		}
		return withQuery(toolURL(p.Slug, f.Lang, action), v)
	}

	type dupRefView struct {
		Label string
		URL   string
	}
	type dupVariantView struct {
		Label     string
		Text      string
		Count     int
		Refs      []dupRefView
		ExtraRefs int
		DiffClass string
	}
	type dupGroupView struct {
		Anchor     string
		NextAnchor string
		SourceText string
		CanDiff    bool
		Variants   []dupVariantView
	}
	var dupList []dupGroupView
	if len(dupGroups) > 0 {
		variantLetters := []string{"А", "Б", "В", "Г", "Д"}
		const maxShownRefs = 4
		dupList = make([]dupGroupView, len(dupGroups))
		for i, g := range dupGroups {
			canDiff := len(g.Variants) >= 2 && g.Variants[0].Text != "" && g.Variants[1].Text != ""
			vs := make([]dupVariantView, len(g.Variants))
			for j, v := range g.Variants {
				label := fmt.Sprintf("Вариант %d", j+1)
				if j < len(variantLetters) {
					label = "Вариант " + variantLetters[j]
				}
				shown := len(v.Refs)
				extra := 0
				if shown > maxShownRefs {
					extra = shown - maxShownRefs
					shown = maxShownRefs
				}
				refs := make([]dupRefView, shown)
				for k := 0; k < shown; k++ {
					refs[k] = dupRefView{
						Label: v.Refs[k],
						URL:   stringURL(p.Slug, v.Nums[k], db.Filter{Lang: f.Lang}),
					}
				}
				diffClass := ""
				if canDiff {
					if j == 0 {
						diffClass = "diff-cur"
					} else if j == 1 {
						diffClass = "diff-sug"
					}
				}
				vs[j] = dupVariantView{
					Label:     label,
					Text:      v.Text,
					Count:     len(v.StringIDs),
					Refs:      refs,
					ExtraRefs: extra,
					DiffClass: diffClass,
				}
			}
			dupList[i] = dupGroupView{
				Anchor:     duplicateAnchor(g.SourceText),
				SourceText: g.SourceText,
				CanDiff:    canDiff,
				Variants:   vs,
			}
		}
		for i := range dupList {
			if i+1 < len(dupList) {
				dupList[i].NextAnchor = dupList[i+1].Anchor
			} else if i > 0 {
				dupList[i].NextAnchor = dupList[i-1].Anchor
			}
		}
	}
	shownCount := len(rows)
	if f.Status == db.StatusDuplicates {
		shownCount = len(dupGroups)
	}

	data := map[string]any{
		"Title":       p.Name,
		"Section":     "projects",
		"IsAdmin":     admin,
		"Project":     p,
		"F":           f,
		"Filtered":    f.Status != "" || f.Q != "" || f.File != "",
		"ClearURL":    projectURL(p.Slug, db.Filter{Lang: f.Lang}, 1),
		"ListURL":     projectURL(p.Slug, db.Filter{Lang: f.Lang}, 1), // where the search form sends its filters
		"Rows":        list,
		"DupGroups":   dupList,
		"MergeURL":    bulkURL("merge-duplicates"),
		"Total":       total,
		"First":       (page-1)*perPage + 1,
		"Last":        (page-1)*perPage + shownCount,
		"Page":        page,
		"Pages":       pages,
		"PageLinks":   pageLinks(page, pages, func(n int) string { return projectURL(p.Slug, f, n) }),
		"PrevPage":    projectURL(p.Slug, f, page-1),
		"NextPage":    projectURL(p.Slug, f, page+1),
		"Stats":       stats,
		"GameFiles":   gameFiles,
		"EngineFiles": engineFiles,
		"Engine":      engine,
		"EngineOpen":  engineOpen,
		"AllFiles":    projectURL(p.Slug, allFiles, 1),
		"StatusTabs":  statusTabs,
		"LangTabs":    langTabs,
		"StartURL":    startURL,
		"Export":      exportLinks(p.Slug, f.Lang, ""),
		"ForceExport": exportLinks(p.Slug, f.Lang, "1"), // past the stop that errors put up
		"Problems":    problems,
		"ExportFiles": tlFiles,
		"SettingsURL": settingsURL(p.Slug, f.Lang),
		// search and replace starts from what the list is searching for
		"ReplaceURL": withQuery(toolURL(p.Slug, f.Lang, "replace"), func() url.Values {
			v := url.Values{}
			if f.Q != "" {
				v.Set("find", f.Q)
			}
			if f.File != "" {
				v.Set("file", f.File)
			}
			return v
		}()),
		// a download of picked files that the errors stopped, to repeat past the stop
		"ExportAgain": func() *againLink {
			if f.Status != db.StatusErrors {
				return nil
			}
			return stoppedExport(p.Slug, f.Lang, r.URL.Query())
		}(),
		"Picking":    picking,
		"PickAllOn":  waiting,
		"CanApprove": canApprove,
		"ApproveURL": bulkURL("approve"),
		// removing the translations of the ticked rows is for admins
		"RemoveURL": func() string {
			if admin && picking {
				return bulkURL("clear")
			}
			return ""
		}(),
	}
	if listOnly {
		if f.Status == db.StatusErrors && problems > 0 {
			if attached, err := s.db.Attachments(p.ID); err == nil {
				data["Attached"] = len(attachmentsFor(attached, f.Lang))
			}
		}
		var buf bytes.Buffer
		if err := s.tmpls["project"].ExecuteTemplate(&buf, "list", data); err != nil {
			log.Printf("render list: %v", err)
			http.Error(w, "template error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(buf.Bytes())
		return
	}
	// active or recently finished single-file, project-wide and review model runs
	fileJob := s.jobView(p, f.Lang, admin)
	projectJob := s.projectJobView(p, f.Lang, admin)
	reviewJob := s.reviewJobView(p, f.Lang, admin)
	var latestRun, latestReviewA, latestReviewB *db.LLMRun
	reviewOpenCount := 0
	if f.Lang != "" {
		latestRun, _ = s.db.LatestRun(p.ID, f.Lang, db.RunKindTranslate)
		latestReviewA, _ = s.db.LatestRun(p.ID, f.Lang, db.RunKindReviewA)
		latestReviewB, _ = s.db.LatestRun(p.ID, f.Lang, db.RunKindReviewB)
		if latestReviewA != nil && latestReviewA.Status == db.RunStatusDone {
			reviewOpenCount, _ = s.db.CountOpenFindings(p.ID, f.Lang, latestReviewA.Scope, latestReviewA.ScopeRef)
		}
	}
	fileRunning := fileJob != nil && fileJob.Running
	projectRunning := projectJob != nil && projectJob.Running
	reviewRunning := reviewJob != nil && reviewJob.Running
	anyRunActive := projectRunning || reviewRunning || s.runJobActive(p.ID, f.Lang)
	reviewAPaused := !anyRunActive && latestReviewA != nil && latestReviewA.Status == db.RunStatusPaused
	reviewBPaused := !anyRunActive && latestReviewB != nil && latestReviewB.Status == db.RunStatusPaused
	reviewBReady := !anyRunActive && !reviewAPaused && !reviewBPaused && latestReviewA != nil && latestReviewA.Status == db.RunStatusDone && reviewOpenCount > 0
	gameRemaining := 0
	reviewFiles := make([]string, len(gameFiles))
	for i, gf := range gameFiles {
		gameRemaining += gf.Remaining()
		reviewFiles[i] = gf.File
	}
	data["Files"] = reviewFiles
	data["Job"] = fileJob
	data["ProjectJob"] = projectJob
	data["ReviewJob"] = reviewJob
	data["LatestRun"] = latestRun
	data["LatestReviewA"] = latestReviewA
	data["LatestReviewB"] = latestReviewB
	data["RunPaused"] = !anyRunActive && latestRun != nil && latestRun.Status == db.RunStatusPaused
	data["FileRunning"] = fileRunning
	data["ProjectRunning"] = projectRunning
	data["ReviewRunning"] = reviewRunning
	data["ReviewARunning"] = reviewRunning && reviewJob.Kind == db.RunKindReviewA
	data["ReviewBRunning"] = reviewRunning && reviewJob.Kind == db.RunKindReviewB
	data["ReviewAPaused"] = reviewAPaused
	data["ReviewBPaused"] = reviewBPaused
	data["ReviewBReady"] = reviewBReady
	data["ReviewOpenCount"] = reviewOpenCount
	data["ReviewAAvailable"] = stats.Total > 0
	data["ApprovedCount"] = stats.Approved
	data["AnyRunActive"] = anyRunActive
	data["GameRemaining"] = gameRemaining
	// files that go into the game with the translation: those the full
	// archive of this language would hold
	if attached, err := s.db.Attachments(p.ID); err == nil {
		data["Attached"] = len(attachmentsFor(attached, f.Lang))
	}
	if admin && s.llm != nil && f.Lang != "" {
		// giving a file or the whole project to the model
		base := toolURL(p.Slug, f.Lang, "translate")
		data["TranslateURL"] = base
		data["ProjectTranslateURL"] = base + "?scope=project"
		data["ProjectResumeURL"] = base + "?scope=project&resume=1"
		data["ProjectAbandonURL"] = toolURL(p.Slug, f.Lang, "translate/abandon") + "?scope=project"
		revBase := toolURL(p.Slug, f.Lang, "review")
		data["ReviewStartURL"] = revBase
		data["ReviewAResumeURL"] = revBase + "?resume=1"
		data["ReviewAAbandonURL"] = revBase + "/abandon"
		data["ReviewBStartURL"] = revBase + "/b"
		data["ReviewBResumeURL"] = revBase + "/b?resume=1"
		data["ReviewBAbandonURL"] = revBase + "/b/abandon"
		data["Model"] = s.llm.Describe()
		data["BatchLines"] = s.batchLines

		// a file is given to the model from its menu, one at a time
		menu.TranslateURL = base
		menu.Lang = f.Lang
		switch {
		case fileRunning:
			menu.Busy = "Сейчас модель переводит " + fileJob.File + ". Следующий файл можно будет отдать ей, когда она закончит."
		case projectRunning:
			menu.Busy = "Идёт перевод проекта целиком — дождитесь окончания или остановите его."
		case reviewRunning:
			menu.Busy = "Идёт проверка перевода моделью — дождитесь окончания или остановите её."
		case anyRunActive:
			menu.Busy = "Уже идёт другой прогон модели — дождитесь окончания или остановите его."
		}
	}
	if admin {
		// taking a file out of the project; the form says whether a copy of
		// the database is made first
		menu.DeleteURL = "/" + p.Slug + "/files/delete"
		menu.Backups = s.backupKeep > 0
	}
	s.page(w, r, "project", data)
}

// fileDownload is the first item under the "⋯" of a file in the project's
// list, there for everyone: the file of game/tl/<lang>/ that holds the
// file's translations. Ren'Py's built-in files share one, common.rpy, and
// download it whole: a part of it would take the place of all of it in the
// game. Empty: nothing in that file is translated yet.
type fileDownload struct {
	URL    string
	Name   string
	Engine bool
	Empty  bool
}

// tlFile is a file of game/tl/<lang>/ as the export writes it, with the
// progress of the strings in it.
type tlFile struct {
	Path   string
	Engine bool
	db.Progress
}

// tlFilesOf groups the files of a project by the file of game/tl/<lang>/
// their translations go into (see rpy.TLPath), in the order of the list:
// the game's files, then common.rpy for Ren'Py's own.
func tlFilesOf(files []db.FileProgress) []tlFile {
	var out []tlFile
	at := map[string]int{}
	for _, fp := range files {
		tl := rpy.TLPath(fp.File, fp.Engine)
		i, ok := at[tl]
		if !ok {
			i = len(out)
			at[tl] = i
			out = append(out, tlFile{Path: tl, Engine: fp.Engine})
		}
		out[i].Total += fp.Total
		out[i].Translated += fp.Translated
		out[i].Approved += fp.Approved
	}
	return out
}

// fileMenu is what the "⋯" of a file in the project's list offers an admin
// besides the download: giving the file to the model and taking it out of
// the project. An empty URL leaves its item out; Busy says why the model
// cannot take a file now.
type fileMenu struct {
	TranslateURL string
	DeleteURL    string
	Lang         string
	Busy         string
	Backups      bool
}

// ---------- project settings ----------
//
// The list of strings is where the day's work is, and its side holds only the
// files. What sets a project up — its context, imports, attachments, the
// team, languages and deleting — lives on a page of its own.

// settingsURL is the project's settings page; lang is the language the tools
// on it that work per language start from (known translations, the glossary,
// the place of a new attachment).
func settingsURL(slug, lang string) string {
	v := url.Values{}
	if lang != "" {
		v.Set("lang", lang)
	}
	return withQuery("/"+slug+"/settings", v)
}

// projectSettings shows the forms that set a project up. Every member sees
// the context and the import; the team, languages and deleting are for
// admins, and so is what posting the forms changes.
func (s *Server) projectSettings(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	admin := s.isAdmin(s.currentUser(r))
	langProgress, _, err := s.db.LanguageProgress(p.ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	// the language of ?lang=, as on the context page: one the project lacks
	// falls back to the first
	lang := r.URL.Query().Get("lang")
	var cur db.Progress
	known := false
	for _, lp := range langProgress {
		if lp.Lang == lang {
			cur, known = lp.Progress, true
		}
	}
	if !known {
		lang = ""
		if len(langProgress) > 0 {
			lang, cur = langProgress[0].Lang, langProgress[0].Progress
		}
	}
	langs := make([]link, len(langProgress))
	for i, lp := range langProgress {
		langs[i] = link{Label: lp.Lang, URL: projectURL(p.Slug, db.Filter{Lang: lp.Lang}, 1), Cur: lp.Lang == lang, Pct: lp.Ready(), Count: lp.Total}
	}
	speakers, _ := s.db.Speakers(p.ID)
	named := 0
	for _, sp := range speakers {
		if sp.Name != "" {
			named++
		}
	}
	data := map[string]any{
		"Title":      "Управление · " + p.Name,
		"Section":    "projects",
		"Project":    p,
		"Lang":       lang,
		"Langs":      langs,
		"Remaining":  cur.Remaining(), // for known translations, in lang
		"Speakers":   len(speakers),
		"Named":      named,
		"BackURL":    projectURL(p.Slug, db.Filter{Lang: lang}, 1),
		"ContextURL": contextURL(p.Slug, lang),
		"AttachURL":  attachURL(p.Slug, lang),
	}
	if attached, err := s.db.Attachments(p.ID); err == nil {
		data["Attachments"] = len(attached)
	}
	if admin {
		data["RulesSet"] = s.modelRules() != ""
		members, _ := s.db.ListMembers(p.ID)
		translators, _ := s.db.ListTranslators()
		memberIDs := map[int64]bool{}
		for _, m := range members {
			memberIDs[m.ID] = true
		}
		var nonMembers []db.User
		for _, t := range translators {
			if !memberIDs[t.ID] {
				nonMembers = append(nonMembers, t)
			}
		}
		data["Members"] = members
		data["NonMembers"] = nonMembers
		// what can be deleted, and whether a copy of the database is made first
		sources, _ := s.db.SourceFiles(p.ID)
		data["SourceFiles"] = sources
		// the game's own files come first, so the last tells if Ren'Py's are there
		data["EngineSources"] = len(sources) > 0 && sources[len(sources)-1].Engine
		data["Backups"] = s.backupKeep > 0
	}
	s.page(w, r, "settings", data)
}

// pickedRows reads what a page of the list sends about its ticked rows: each
// as "number.mark" (see db.Pick), so that what is acted on is what the page
// showed. It returns the project, the language, the rows and the address of
// the list to go back to. On failure it has written the response.
func (s *Server) pickedRows(w http.ResponseWriter, r *http.Request, adminOnly bool) (p *db.Project, lang string, picks []db.Pick, back string, ok bool) {
	if p, ok = s.project(w, r, adminOnly); !ok {
		return
	}
	lang, langs, ok := s.language(w, r, p)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Форма повреждена.")
		return p, lang, nil, "", false
	}
	q := r.URL.Query()
	back = projectURL(p.Slug, filterFrom(lang, q, langs), atoiDef(q.Get("page"), 1))

	for _, v := range r.PostForm["pick"] {
		num, mark, found := strings.Cut(v, ".")
		n, err := strconv.Atoi(num)
		if !found || err != nil || n < 1 || mark == "" {
			s.fail(w, r, http.StatusBadRequest, "Форма повреждена.")
			return p, lang, nil, back, false
		}
		picks = append(picks, db.Pick{Num: n, Mark: mark})
	}
	switch {
	case len(picks) == 0:
		s.setFlash(w, "err", "Не отмечено ни одной строки.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return p, lang, nil, back, false
	case len(picks) > 10*perPage:
		s.fail(w, r, http.StatusBadRequest, "Слишком много строк за один раз.")
		return p, lang, nil, back, false
	}
	return p, lang, picks, back, true
}

// approveMany approves the translations ticked on a page of the list. A
// translation that changed after the page was shown is left as it is.
func (s *Server) approveMany(w http.ResponseWriter, r *http.Request) {
	p, lang, picks, back, ok := s.pickedRows(w, r, false)
	if !ok {
		return
	}
	approved, changed, err := s.db.ApproveShown(p.ID, lang, picks, s.currentUser(r).ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	msg := "Одобрено: " + plural(approved, "перевод", "перевода", "переводов") + "."
	if changed > 0 {
		msg += fmt.Sprintf(" Не одобрено: %d — перевод изменился, пока страница была открыта. Посмотрите его ещё раз.", changed)
	}
	kind := "ok"
	if approved == 0 {
		kind = "err"
	}
	s.setFlash(w, kind, msg)
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// clearMany removes the translations ticked on a page of the list — what a
// search for a mistranslated word found, say. The strings become
// untranslated; the texts stay in their histories. For admins: it undoes
// other people's work a page at a time.
func (s *Server) clearMany(w http.ResponseWriter, r *http.Request) {
	p, lang, picks, back, ok := s.pickedRows(w, r, true)
	if !ok {
		return
	}
	if s.backupKeep > 0 {
		s.backupIfOlder(backupBeforeBulk)
	}
	cleared, changed, err := s.db.ClearShown(p.ID, lang, picks, s.currentUser(r).ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	msg := "Удалено: " + plural(cleared, "перевод", "перевода", "переводов") + "."
	if cleared > 0 {
		msg += " Прежний текст каждого остался в истории строки."
	}
	if changed > 0 {
		msg += fmt.Sprintf(" Не тронуто: %d — перевод изменился, пока страница была открыта.", changed)
	}
	kind := "ok"
	if cleared == 0 {
		kind = "err"
	}
	s.setFlash(w, kind, msg)
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// autoFillNote says what was filled in without a translator, or nothing.
func autoFillNote(res db.AutoFillResult) string {
	if res.Total() == 0 {
		return ""
	}
	var how []string
	if res.Memory > 0 {
		how = append(how, fmt.Sprintf("из готовых переводов: %d", res.Memory))
	}
	if res.Symbols > 0 {
		how = append(how, fmt.Sprintf("строк без слов: %d", res.Symbols))
	}
	return fmt.Sprintf("Подставлено без переводчика: %d (%s).", res.Total(), strings.Join(how, ", "))
}

// autoFill fills in, for one language of a project, the translations that are
// known without a translator. It is what an import does on its own, at hand
// for a project that was imported before its strings were translated
// elsewhere.
func (s *Server) autoFill(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	if s.backupKeep > 0 {
		s.backupIfOlder(backupBeforeBulk) // it may write thousands of translations
	}
	res, err := s.db.AutoFill(p.ID, lang, s.currentUser(r).ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if note := autoFillNote(res); note != "" {
		s.setFlash(w, "ok", note)
	} else {
		s.setFlash(w, "ok", "Подставлять нечего: для строк без перевода нет ни готовых переводов, ни строк без слов.")
	}
	http.Redirect(w, r, projectURL(p.Slug, db.Filter{Lang: lang}, 1), http.StatusSeeOther)
}

func (s *Server) addLanguage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	code := strings.TrimSpace(r.FormValue("code"))
	if !reLangCode.MatchString(code) {
		s.setFlash(w, "err", "Язык называется так же, как его папка в game/tl/: латинские буквы, цифры и _ (например, russian).")
		http.Redirect(w, r, settingsURL(p.Slug, "")+"#languages", http.StatusSeeOther)
		return
	}
	if db.ReservedLanguages[strings.ToLower(code)] {
		s.setFlash(w, "err", "Язык не может называться «"+code+"»: это слово занято адресом страницы проекта.")
		http.Redirect(w, r, settingsURL(p.Slug, "")+"#languages", http.StatusSeeOther)
		return
	}
	langs, _ := s.db.ListLanguages(p.ID)
	if err := s.db.EnsureLanguage(p.ID, code, code); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if !contains(langs, code) {
		s.audit(r, "language added", "project=%s lang=%s", p.Slug, code)
	}
	http.Redirect(w, r, projectURL(p.Slug, db.Filter{Lang: code}, 1), http.StatusSeeOther)
}

func (s *Server) addMember(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	if uid, _ := strconv.ParseInt(r.FormValue("user_id"), 10, 64); uid > 0 {
		target, err := s.db.UserByID(uid)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				s.fail(w, r, http.StatusInternalServerError, err.Error())
				return
			}
		} else {
			added, err := s.db.AddMember(p.ID, uid)
			if err != nil {
				s.fail(w, r, http.StatusInternalServerError, err.Error())
				return
			}
			if added {
				s.audit(r, "member added", "project=%s account=%s", p.Slug, loggedName(target.Username))
			}
		}
	}
	http.Redirect(w, r, settingsURL(p.Slug, "")+"#members", http.StatusSeeOther)
}

func (s *Server) removeMember(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	if uid, _ := strconv.ParseInt(r.FormValue("user_id"), 10, 64); uid > 0 {
		target, err := s.db.UserByID(uid)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				s.fail(w, r, http.StatusInternalServerError, err.Error())
				return
			}
		} else {
			removed, err := s.db.RemoveMember(p.ID, uid)
			if err != nil {
				s.fail(w, r, http.StatusInternalServerError, err.Error())
				return
			}
			if removed {
				s.audit(r, "member removed", "project=%s account=%s", p.Slug, loggedName(target.Username))
			}
		}
	}
	http.Redirect(w, r, settingsURL(p.Slug, "")+"#members", http.StatusSeeOther)
}

// ---------- deleting ----------
//
// A file can be taken out of a project, and a project removed whole. Both are
// for admins and for good, so each first makes sure there is a way back.

// copyBeforeDelete sees to it that a copy of the database from the last few
// minutes exists before something is deleted, and refuses to go on if one
// cannot be made: then it has answered already. With copies switched off
// (BACKUP_KEEP=0) there is nothing to make, and the forms say so.
func (s *Server) copyBeforeDelete(w http.ResponseWriter, r *http.Request, back string) bool {
	if s.backupKeep <= 0 {
		return true
	}
	if err := s.backupIfOlder(backupBeforeBulk); err != nil {
		s.setFlash(w, "err", "Ничего не удалено: не получилось сделать копию базы ("+err.Error()+").")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return false
	}
	return true
}

// copyNote is what a message about a deletion adds on where to look for what
// was deleted.
func (s *Server) copyNote() string {
	if s.backupKeep <= 0 {
		return ""
	}
	return " Каким всё было до этого, хранит копия базы на странице «Сервер»."
}

// deleteFile takes one source file out of a project: its strings, with their
// translations in every language.
func (s *Server) deleteFile(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	back := "/" + p.Slug
	file := r.FormValue("file")
	files, err := s.db.SourceFiles(p.ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	known := false
	for _, f := range files {
		known = known || f.File == file
	}
	if !known {
		msg := "Сначала выберите файл."
		if file != "" {
			msg = "В проекте нет файла " + file + " — возможно, его уже удалили."
		}
		s.setFlash(w, "err", msg)
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	if !s.copyBeforeDelete(w, r, back) {
		return
	}
	s.stopFileJobs(p.ID, file) // a model translating the file has nothing left to write to
	s.stopRunJobs(p.ID)
	n, err := s.db.DeleteFile(p.ID, file)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "file deleted", "project=%s file=%s strings=%d", p.Slug, logged(file), n)
	s.setFlash(w, "ok", fmt.Sprintf("Файл %s удалён из проекта: %s вместе с переводами.%s",
		file, plural(n, "строка", "строки", "строк"), s.copyNote()))
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// deleteProject removes a project with all that is in it. The form asks for
// the project's name, and it is checked here: a stray click, or a request
// made up elsewhere, deletes nothing.
func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	back := settingsURL(p.Slug, "") // where the form is
	if !s.confirmed(w, r, back) {
		return
	}
	if typed := strings.TrimSpace(r.FormValue("name")); !strings.EqualFold(typed, p.Name) {
		s.setFlash(w, "err", "Проект не удалён: для подтверждения нужно ввести его название — "+p.Name+".")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	if !s.copyBeforeDelete(w, r, back) {
		return
	}
	s.stopFileJobs(p.ID, "")
	s.stopRunJobs(p.ID)
	// the contents of its attachments are on disk, and go once nothing else has them
	s.blobMu.Lock()
	contents, _ := s.db.AttachmentHashes(p.ID)
	err := s.db.DeleteProject(p.ID)
	if err == nil {
		for _, hash := range contents {
			s.dropBlobLocked(hash)
		}
	}
	s.blobMu.Unlock()
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "project deleted", "project=%s name=%s", p.Slug, logged(p.Name))
	s.setFlash(w, "ok", "Проект «"+p.Name+"» удалён."+s.copyNote())
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
