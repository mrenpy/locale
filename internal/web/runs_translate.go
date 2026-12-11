package web

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"locale/internal/db"
)

// Project-wide translation run (Stage 2a).
//
// Iterates over all game source files (ref_rank = 0) of a project in script
// order, delegating each file's adaptive batching, retries and DB writes to
// runFileJob while persisting checkpoints (cursor_file, cursor_seq, stats JSON)
// to llm_runs after every batch. Engine files (ref_rank = 1, e.g. renpy/common)
// are intentionally excluded: they can be translated individually through the
// existing single-file translation flow.

// projectRunStats is the JSON payload stored in llm_runs.stats for translate
// runs. Updated alongside cursor checkpoints on every committed batch.
type projectRunStats struct {
	FilesTotal     int `json:"files_total"`
	FilesDone      int `json:"files_done"`
	StringsTotal   int `json:"strings_total"`
	StringsDone    int `json:"strings_done"`
	StringsSkipped int `json:"strings_skipped"`
}

func (st projectRunStats) encode() string {
	raw, err := json.Marshal(st)
	if err != nil {
		return ""
	}
	return string(raw)
}

func decodeProjectRunStats(raw string) projectRunStats {
	var st projectRunStats
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &st)
	}
	return st
}

// projectFileList returns game source files (ref_rank = 0, obsolete = 0) in
// script order. Engine files (ref_rank = 1) are excluded unconditionally in
// Stage 2a because single-file translation already covers them.
func (s *Server) projectFileList(projectID int64) ([]string, error) {
	return s.db.ProjectGameFiles(projectID)
}

// projectGameRemaining returns how many untranslated strings remain across
// the given game files for lang.
func (s *Server) projectGameRemaining(projectID int64, lang string, files []string) (int, error) {
	if len(files) == 0 {
		return 0, nil
	}
	want := make(map[string]bool, len(files))
	for _, f := range files {
		want[f] = true
	}
	stats, _, err := s.db.FileStats(projectID, lang)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, fp := range stats {
		if !fp.Engine && want[fp.File] {
			total += fp.Remaining()
		}
	}
	return total, nil
}

// findFileCursor locates cursorFile in files (sorted in script order). If the
// file was deleted while paused, it returns the first file lexicographically
// after cursorFile so resume advances safely without repeating earlier files.
func findFileCursor(files []string, cursorFile string) int {
	if cursorFile == "" {
		return 0
	}
	for i, f := range files {
		if f >= cursorFile {
			return i
		}
	}
	return len(files)
}

// projectJobView is a project-wide translation run as rendered on the project
// page and returned by htmx polling.
type projectJobView struct {
	RunID          int64
	By             string
	Status         string
	Running        bool
	FilesPos       int
	FilesDone      int
	FilesTotal     int
	CurrentFile    string
	StringsDone    int
	StringsTotal   int
	StringsSkipped int
	Pct            float64
	Note           string
	LastError      string
	URL            string // polling endpoint
	StopURL        string // "" for non-admins
	Review         string // link to "От модели" tab
}

func (s *Server) projectJobView(p *db.Project, lang string, admin bool) *projectJobView {
	job := s.runJobFor(p.ID, lang)
	if job == nil || job.run == nil || job.run.Kind != db.RunKindTranslate {
		return nil
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	// Paused runs are shown from LatestRun in the sidebar with Resume/Abandon
	// controls rather than as an active banner.
	if job.status == db.RunStatusPaused || job.status == db.RunStatusStopped {
		return nil
	}
	pos := job.filesDone + 1
	if pos > job.filesTotal {
		pos = job.filesTotal
	}
	pct := 0.0
	if job.stringsTotal > 0 {
		settled := job.stringsDone + job.stringsSkipped
		if settled > job.stringsTotal {
			settled = job.stringsTotal
		}
		pct = float64(settled) * 100 / float64(job.stringsTotal)
	} else if job.filesTotal > 0 {
		pct = float64(job.filesDone) * 100 / float64(job.filesTotal)
	}
	v := &projectJobView{
		RunID:          job.run.ID,
		By:             job.by,
		Status:         job.status,
		Running:        job.status == db.RunStatusRunning,
		FilesPos:       pos,
		FilesDone:      job.filesDone,
		FilesTotal:     job.filesTotal,
		CurrentFile:    job.currentFile,
		StringsDone:    job.stringsDone,
		StringsTotal:   job.stringsTotal,
		StringsSkipped: job.stringsSkipped,
		Pct:            pct,
		Note:           job.note,
		LastError:      job.lastError,
		URL:            toolURL(p.Slug, lang, "translate") + "?scope=project",
		Review:         projectURL(p.Slug, db.Filter{Lang: lang, Status: db.StatusMachine}, 1),
	}
	if admin {
		v.StopURL = toolURL(p.Slug, lang, "translate/stop") + "?scope=project"
	}
	return v
}

func redirectAfterRunPost(w http.ResponseWriter, r *http.Request, to string) {
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", to)
		w.WriteHeader(http.StatusOK)
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// startProjectTranslate begins a new persistent project-wide translation run
// over all game files (ref_rank = 0) of the project for lang.
func (s *Server) startProjectTranslate(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	back := projectURL(p.Slug, db.Filter{Lang: lang}, 1)
	refuse := func(msg, to string) {
		s.setFlash(w, "err", msg)
		redirectAfterRunPost(w, r, to)
	}
	if s.llm == nil {
		refuse("Модель на этом сервере не подключена — см. README, раздел «Подсказки модели».", back)
		return
	}
	if s.runJobActive(p.ID, lang) {
		refuse("Для этого языка уже идёт прогон модели. Дождитесь конца или остановите его.", back)
		return
	}
	if fj := s.fileJobFor(p.ID, lang); fj != nil {
		fj.mu.Lock()
		running, busyWith := fj.state == jobRunning, fj.file
		fj.mu.Unlock()
		if running {
			refuse("Модель уже переводит файл "+busyWith+". Дождитесь конца или остановите его.", back)
			return
		}
	}
	// Preflight: refuse when existing markup errors (qa=2) would block export.
	problems, _, err := s.db.IssueCounts(p.ID, lang, "")
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if problems > 0 {
		refuse(fmt.Sprintf("Нельзя запустить перевод проекта: %s с ошибками разметки, которые остановят экспорт. Сначала исправьте их.",
			plural(problems, "перевод", "перевода", "переводов")),
			projectURL(p.Slug, db.Filter{Lang: lang, Status: db.StatusErrors}, 1))
		return
	}
	files, err := s.projectFileList(p.ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	remaining, err := s.projectGameRemaining(p.ID, lang, files)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if len(files) == 0 || remaining == 0 {
		refuse("В файлах игры нет строк без перевода ("+lang+").", back)
		return
	}
	if s.backupKeep > 0 {
		s.backupIfOlder(backupBeforeBulk)
	}

	u := s.currentUser(r)
	initStats := projectRunStats{FilesTotal: len(files), StringsTotal: remaining}
	run := db.LLMRun{
		ProjectID:  p.ID,
		Language:   lang,
		Kind:       db.RunKindTranslate,
		Scope:      db.RunScopeProject,
		ScopeRef:   "",
		Status:     db.RunStatusRunning,
		CursorFile: files[0],
		CursorSeq:  0,
		CreatedBy:  u.ID,
		Stats:      initStats.encode(),
	}
	runID, err := s.db.CreateRun(run)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	run.ID = runID

	ctx, cancel := context.WithCancel(context.Background())
	job := &runJob{
		run:          &run,
		by:           u.Username,
		ip:           s.clientIP(r).String(),
		userID:       u.ID,
		files:        files,
		startIdx:     0,
		startedAt:    time.Now(),
		cancel:       cancel,
		stop:         make(chan struct{}),
		status:       db.RunStatusRunning,
		cursorFile:   files[0],
		cursorSeq:    0,
		filesTotal:   len(files),
		stringsTotal: remaining,
		currentFile:  files[0],
	}
	if !s.registerRunJob(p.ID, lang, job) {
		cancel()
		_ = s.db.SetRunStatus(runID, db.RunStatusStopped, "отменено: уже идёт другой прогон", "")
		refuse("Для этого языка уже идёт прогон модели.", back)
		return
	}
	s.auditRunStart(r, db.RunKindTranslate, db.RunScopeProject, lang, runID)
	log.Printf("translate-project %s (%s): run=%d started by %s, %d files, %d lines", p.Slug, lang, runID, u.Username, len(files), remaining)
	s.background("translate-project "+p.Slug, func() { s.runProjectTranslation(ctx, p, job) })
	redirectAfterRunPost(w, r, back)
}

// resumeProjectTranslate continues the latest paused project-wide translation
// run from its stored cursor_file and cursor_seq on the same llm_runs row.
func (s *Server) resumeProjectTranslate(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	back := projectURL(p.Slug, db.Filter{Lang: lang}, 1)
	refuse := func(msg string) {
		s.setFlash(w, "err", msg)
		redirectAfterRunPost(w, r, back)
	}
	if s.llm == nil {
		refuse("Модель на этом сервере не подключена — см. README, раздел «Подсказки модели».")
		return
	}
	if s.runJobActive(p.ID, lang) {
		refuse("Для этого языка уже идёт прогон модели.")
		return
	}
	if fj := s.fileJobFor(p.ID, lang); fj != nil {
		fj.mu.Lock()
		running, busyWith := fj.state == jobRunning, fj.file
		fj.mu.Unlock()
		if running {
			refuse("Модель уже переводит файл " + busyWith + ". Дождитесь конца или остановите его.")
			return
		}
	}
	latest, err := s.db.LatestRun(p.ID, lang, db.RunKindTranslate)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if latest == nil || latest.Status != db.RunStatusPaused {
		refuse("Нет приостановленного перевода проекта, который можно продолжить.")
		return
	}
	files, err := s.projectFileList(p.ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if len(files) == 0 {
		refuse("В проекте нет файлов игры для перевода.")
		return
	}
	startIdx := findFileCursor(files, latest.CursorFile)
	stats := decodeProjectRunStats(latest.Stats)
	remaining, err := s.projectGameRemaining(p.ID, lang, files[min(startIdx, len(files)):])
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	stats.FilesTotal = len(files)
	stats.FilesDone = min(startIdx, len(files))
	if stats.StringsDone+remaining > stats.StringsTotal {
		stats.StringsTotal = stats.StringsDone + remaining
	}

	if err := s.db.SetRunStatus(latest.ID, db.RunStatusRunning, "", stats.encode()); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	latest.Status = db.RunStatusRunning
	u := s.currentUser(r)
	curFile := latest.CursorFile
	if startIdx < len(files) {
		curFile = files[startIdx]
	}

	ctx, cancel := context.WithCancel(context.Background())
	job := &runJob{
		run:            latest,
		by:             u.Username,
		ip:             s.clientIP(r).String(),
		userID:         u.ID,
		files:          files,
		startIdx:       startIdx,
		startedAt:      time.Now(),
		cancel:         cancel,
		stop:           make(chan struct{}),
		status:         db.RunStatusRunning,
		cursorFile:     curFile,
		cursorSeq:      latest.CursorSeq,
		filesTotal:     stats.FilesTotal,
		filesDone:      stats.FilesDone,
		stringsTotal:   stats.StringsTotal,
		stringsDone:    stats.StringsDone,
		stringsSkipped: stats.StringsSkipped,
		currentFile:    curFile,
	}
	if !s.registerRunJob(p.ID, lang, job) {
		cancel()
		_ = s.db.SetRunStatus(latest.ID, db.RunStatusPaused, latest.Note, "")
		refuse("Для этого языка уже идёт прогон модели.")
		return
	}
	s.auditRunResume(r, db.RunKindTranslate, db.RunScopeProject, lang, latest.ID)
	log.Printf("translate-project %s (%s): run=%d resumed by %s at %s:%d", p.Slug, lang, latest.ID, u.Username, curFile, latest.CursorSeq)
	s.background("translate-project "+p.Slug, func() { s.runProjectTranslation(ctx, p, job) })
	redirectAfterRunPost(w, r, back)
}

// registerRunJob atomically claims the runJobs slot for (projectID, lang) if
// neither a fileJob nor a runJob is currently running there.
func (s *Server) registerRunJob(projectID int64, lang string, job *runJob) bool {
	key := jobKey{projectID, lang}
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	if fj := s.fileJobs[key]; fj != nil {
		fj.mu.Lock()
		running := fj.state == jobRunning
		fj.mu.Unlock()
		if running {
			return false
		}
	}
	if rj := s.runJobs[key]; rj != nil {
		rj.mu.Lock()
		running := rj.status == db.RunStatusRunning
		rj.mu.Unlock()
		if running {
			return false
		}
	}
	s.runJobs[key] = job
	return true
}

// stopProjectTranslate cancels an active project-wide run (moving it to
// paused so it can be resumed or abandoned) or dismisses a finished banner.
func (s *Server) stopProjectTranslate(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	back := projectURL(p.Slug, db.Filter{Lang: lang}, 1)
	if job := s.runJobFor(p.ID, lang); job != nil {
		job.mu.Lock()
		running := job.status == db.RunStatusRunning
		runID := job.run.ID
		job.mu.Unlock()
		if running {
			job.cancel()
			select {
			case <-job.stop:
			case <-time.After(5 * time.Second):
			}
			s.auditRunStop(r, db.RunKindTranslate, runID, db.RunStatusPaused)
		} else {
			s.jobsMu.Lock()
			if s.runJobs[jobKey{p.ID, lang}] == job {
				delete(s.runJobs, jobKey{p.ID, lang})
			}
			s.jobsMu.Unlock()
		}
	}
	redirectAfterRunPost(w, r, back)
}

// abandonProjectTranslate marks the latest paused project-wide translation run
// as stopped so it will not be resumed and a fresh run can be started.
func (s *Server) abandonProjectTranslate(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	back := projectURL(p.Slug, db.Filter{Lang: lang}, 1)
	if s.runJobActive(p.ID, lang) {
		s.setFlash(w, "err", "Сначала остановите активный перевод проекта.")
		redirectAfterRunPost(w, r, back)
		return
	}
	latest, err := s.db.LatestRun(p.ID, lang, db.RunKindTranslate)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if latest == nil || latest.Status != db.RunStatusPaused {
		s.setFlash(w, "err", "Нет приостановленного перевода проекта.")
		redirectAfterRunPost(w, r, back)
		return
	}
	if err := s.db.SetRunStatus(latest.ID, db.RunStatusStopped, "прервано пользователем", ""); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.jobsMu.Lock()
	if cur := s.runJobs[jobKey{p.ID, lang}]; cur != nil && cur.run != nil && cur.run.ID == latest.ID {
		delete(s.runJobs, jobKey{p.ID, lang})
	}
	s.jobsMu.Unlock()
	s.auditRunStop(r, db.RunKindTranslate, latest.ID, db.RunStatusStopped)
	s.setFlash(w, "ok", "Перевод проекта отменён. Уже переведённые строки сохранены.")
	redirectAfterRunPost(w, r, back)
}

// projectTranslateStatus serves the htmx polling fragment for an active
// project-wide run and triggers a full page refresh once it ends.
func (s *Server) projectTranslateStatus(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	view := s.projectJobView(p, lang, s.isAdmin(s.currentUser(r)))
	if view == nil || !view.Running {
		if r.Header.Get("HX-Request") != "" {
			w.Header().Set("HX-Refresh", "true")
			return
		}
		http.Redirect(w, r, projectURL(p.Slug, db.Filter{Lang: lang}, 1), http.StatusSeeOther)
		return
	}
	var buf bytes.Buffer
	if err := s.tmpls["project"].ExecuteTemplate(&buf, "project_job", view); err != nil {
		log.Printf("render project_job: %v", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

// runProjectTranslation executes the outer per-file loop of a project-wide
// translation run, reusing runFileJob for adaptive batching, retries and DB
// writes while checkpointing cursor_file, cursor_seq and stats into llm_runs.
func (s *Server) runProjectTranslation(ctx context.Context, p *db.Project, job *runJob) {
	finished := false
	snapshotStats := func() projectRunStats {
		job.mu.Lock()
		defer job.mu.Unlock()
		return projectRunStats{
			FilesTotal:     job.filesTotal,
			FilesDone:      job.filesDone,
			StringsTotal:   job.stringsTotal,
			StringsDone:    job.stringsDone,
			StringsSkipped: job.stringsSkipped,
		}
	}
	finish := func(status, note string) {
		finished = true
		now := time.Now()
		job.mu.Lock()
		job.status = status
		job.note = note
		if status == db.RunStatusFailed {
			job.lastError = note
		} else {
			job.lastError = ""
		}
		job.endedAt = now
		st := projectRunStats{
			FilesTotal:     job.filesTotal,
			FilesDone:      job.filesDone,
			StringsTotal:   job.stringsTotal,
			StringsDone:    job.stringsDone,
			StringsSkipped: job.stringsSkipped,
		}
		job.mu.Unlock()
		if err := s.db.SetRunStatus(job.run.ID, status, note, st.encode()); err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("translate-project %s (%s): run=%d set status %s: %v", p.Slug, job.run.Language, job.run.ID, status, err)
		}
		s.auditRunFinish(job.ip, job.by, db.RunKindTranslate, job.run.ID, status, st.StringsDone)
		log.Printf("translate-project %s (%s): run=%d %s, files=%d/%d, written=%d, skipped=%d. %s",
			p.Slug, job.run.Language, job.run.ID, status, st.FilesDone, st.FilesTotal, st.StringsDone, st.StringsSkipped, note)
		close(job.stop)
	}
	defer func() {
		if rec := recover(); rec != nil {
			if !finished {
				finish(db.RunStatusFailed, "Перевод проекта прерван ошибкой сервера; подробности в журнале. Уже переведённые строки сохранены.")
			}
			panic(rec)
		}
	}()

	for i := job.startIdx; i < len(job.files); i++ {
		if ctx.Err() != nil {
			finish(db.RunStatusPaused, "Остановлено.")
			return
		}
		file := job.files[i]
		job.mu.Lock()
		job.currentFile = file
		job.cursorFile = file
		if i > job.startIdx {
			job.cursorSeq = 0
		}
		job.mu.Unlock()

		fRun, err := s.newFileRun(p, job.run.Language, file)
		if err != nil {
			log.Printf("translate-project %s (%s): load %s: %v", p.Slug, job.run.Language, file, err)
			finish(db.RunStatusFailed, "Не удалось прочитать файл "+file+" из базы.")
			return
		}
		if len(fRun.pending) > 0 {
			fj := &fileJob{
				project: p.ID,
				lang:    job.run.Language,
				file:    file,
				by:      job.by,
				userID:  job.userID,
				ended:   make(chan struct{}),
				state:   jobRunning,
				total:   len(fRun.pending),
				left:    len(fRun.pending),
				onBatch: func(written, skipped, lastSeq int) {
					job.mu.Lock()
					job.stringsDone += written
					job.stringsSkipped += skipped
					if lastSeq > 0 {
						job.cursorSeq = lastSeq
					}
					job.lastError = ""
					st := projectRunStats{
						FilesTotal:     job.filesTotal,
						FilesDone:      job.filesDone,
						StringsTotal:   job.stringsTotal,
						StringsDone:    job.stringsDone,
						StringsSkipped: job.stringsSkipped,
					}
					seq := job.cursorSeq
					job.mu.Unlock()
					if err := s.db.UpdateRunCursor(job.run.ID, file, seq, st.encode()); err != nil && !errors.Is(err, sql.ErrNoRows) {
						log.Printf("translate-project %s (%s): run=%d cursor %s:%d: %v", p.Slug, job.run.Language, job.run.ID, file, seq, err)
					}
				},
				onNote: func(note string) {
					job.mu.Lock()
					job.lastError = note
					job.mu.Unlock()
				},
			}
			s.runFileJob(ctx, fj, fRun)
			fj.mu.Lock()
			fState, fNote := fj.state, fj.note
			fj.mu.Unlock()
			if ctx.Err() != nil || fState == jobStopped {
				finish(db.RunStatusPaused, "Остановлено.")
				return
			}
			if fState == jobFailed {
				finish(db.RunStatusFailed, fNote)
				return
			}
		}

		// File finished cleanly: advance filesDone and move cursor to next file.
		job.mu.Lock()
		job.filesDone = i + 1
		nextFile, nextSeq := file, job.cursorSeq
		if i+1 < len(job.files) {
			nextFile, nextSeq = job.files[i+1], 0
			job.cursorFile = nextFile
			job.cursorSeq = 0
		}
		st := projectRunStats{
			FilesTotal:     job.filesTotal,
			FilesDone:      job.filesDone,
			StringsTotal:   job.stringsTotal,
			StringsDone:    job.stringsDone,
			StringsSkipped: job.stringsSkipped,
		}
		job.mu.Unlock()
		if err := s.db.UpdateRunCursor(job.run.ID, nextFile, nextSeq, st.encode()); err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("translate-project %s (%s): run=%d cursor %s:%d: %v", p.Slug, job.run.Language, job.run.ID, nextFile, nextSeq, err)
		}
	}

	st := snapshotStats()
	finish(db.RunStatusDone, fmt.Sprintf("Переведено: %s, %s.",
		plural(st.FilesDone, "файл", "файла", "файлов"),
		plural(st.StringsDone, "строка", "строки", "строк")))
}
