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
	"locale/internal/llm"
	"locale/internal/rpy"
)

// Phase A review orchestrator: blind-reads target-language translations in
// batches with 2:1 surrounding scene context (never sending source text or
// glossary) and records flagged lines as "open" review_findings. Optionally
// chains straight into Phase B when auto_fix is enabled and findings > 0.

const (
	reviewMinTranslatedPct = 30
	reviewABatchLinesDef   = 30
	reviewABatchLinesMin   = 10
	reviewABatchLinesMax   = 80
)

// SetReviewBatches configures the Phase A and Phase B batch sizes. Zero keeps
// the default; out-of-range values are clamped to the documented limits.
func (s *Server) SetReviewBatches(phaseA, phaseB int) {
	if phaseA > 0 {
		s.reviewABatchLines = min(max(phaseA, reviewABatchLinesMin), reviewABatchLinesMax)
	}
	if phaseB > 0 {
		s.reviewBBatchLines = min(max(phaseB, reviewBBatchLinesMin), reviewBBatchLinesMax)
	}
}

// reviewRunStats is the JSON payload stored in llm_runs.stats for review_a and
// review_b runs. Keeping auto_fix here preserves it across pause/resume without
// altering the llm_runs schema.
type reviewRunStats struct {
	FilesTotal     int  `json:"files_total,omitempty"`
	FilesDone      int  `json:"files_done,omitempty"`
	StringsTotal   int  `json:"strings_total,omitempty"`
	StringsChecked int  `json:"strings_checked,omitempty"`
	Findings       int  `json:"findings,omitempty"`
	Suggested      int  `json:"suggested,omitempty"`
	FalsePositive  int  `json:"false_positive,omitempty"`
	Outdated       int  `json:"outdated,omitempty"`
	AutoFix        bool `json:"auto_fix,omitempty"`
}

func (st reviewRunStats) encode() string {
	raw, err := json.Marshal(st)
	if err != nil {
		return ""
	}
	return string(raw)
}

func decodeReviewRunStats(raw string) reviewRunStats {
	var st reviewRunStats
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &st)
	}
	return st
}

// speakerDisplay formats a Ren'Py speaker as "Name (code)" when the team has
// named the character, or the raw speaker string otherwise.
func speakerDisplay(chars map[string]db.Character, speaker string) string {
	if speaker == "" {
		return ""
	}
	code := db.SpeakerCode(speaker)
	if c := chars[code]; c.Name != "" {
		return c.Name + " (" + speaker + ")"
	}
	return speaker
}

func uiKind(kind string) string {
	if kind == rpy.KindDialog {
		return "say"
	}
	return "string"
}

func reviewLineText(text string) string {
	if text == "" {
		return llm.ReviewUntranslated
	}
	return text
}

func rowsToReviewLines(rows []db.StringRow, chars map[string]db.Character) []llm.ReviewLine {
	if len(rows) == 0 {
		return nil
	}
	out := make([]llm.ReviewLine, len(rows))
	for i, r := range rows {
		out[i] = llm.ReviewLine{
			Who:  speakerDisplay(chars, r.Speaker),
			UI:   uiKind(r.Kind),
			Text: reviewLineText(r.Text),
		}
	}
	return out
}

// runReviewANeighbors collects the fixed 2:1 surrounding window (2 lines
// before, 1 line after within the same file) for a Phase A batch. Approved
// translations are always included as context regardless of include_approved;
// untranslated neighbors appear as "[не переведено]". SourceText is never read.
func runReviewANeighbors(rows []db.StringRow, indices []int, chars map[string]db.Character) (before []llm.ReviewLine, between map[int][]llm.ReviewLine, after []llm.ReviewLine) {
	if len(indices) == 0 {
		return nil, nil, nil
	}
	toLine := func(r db.StringRow) llm.ReviewLine {
		return llm.ReviewLine{
			Who:  speakerDisplay(chars, r.Speaker),
			UI:   uiKind(r.Kind),
			Text: reviewLineText(r.Text),
		}
	}
	first := indices[0]
	for j := max(0, first-2); j < first; j++ {
		before = append(before, toLine(rows[j]))
	}
	for k := 0; k < len(indices)-1; k++ {
		lo, hi := indices[k], indices[k+1]
		if hi-lo <= 1 {
			continue
		}
		// Include skipped lines within 1 after lo or 2 before hi so every batch
		// item sees its full 2:1 neighbor window in dialogue order.
		for j := lo + 1; j < hi; j++ {
			if j == lo+1 || j >= hi-2 {
				if between == nil {
					between = map[int][]llm.ReviewLine{}
				}
				between[k] = append(between[k], toLine(rows[j]))
			}
		}
	}
	last := indices[len(indices)-1]
	if last+1 < len(rows) {
		after = append(after, toLine(rows[last+1]))
	}
	return before, between, after
}

// buildReviewABatch builds a single Phase A request from rows at indices.
// Strictly target-language text only: no source text, no glossary, no machine flag.
func buildReviewABatch(lang, rules, gameNotes string, llmChars []llm.Character, chars map[string]db.Character, includeApproved bool, rows []db.StringRow, indices []int) llm.ReviewARequest {
	batch := make([]llm.ReviewLine, len(indices))
	for k, idx := range indices {
		r := rows[idx]
		batch[k] = llm.ReviewLine{
			N:    k + 1,
			Who:  speakerDisplay(chars, r.Speaker),
			UI:   uiKind(r.Kind),
			Text: r.Text,
		}
	}
	before, between, after := runReviewANeighbors(rows, indices, chars)
	return llm.ReviewARequest{
		Lang:            lang,
		Rules:           rules,
		GameNotes:       gameNotes,
		Characters:      llmChars,
		IncludeApproved: includeApproved,
		Before:          before,
		Batch:           batch,
		After:           after,
		Between:         between,
	}
}

// reviewJobView is an active or recently finished review run (Phase A or B)
// rendered on the project page and returned by htmx polling.
type reviewJobView struct {
	RunID          int64
	Kind           string // review_a | review_b
	By             string
	Status         string
	Running        bool
	FilesPos       int
	FilesDone      int
	FilesTotal     int
	CurrentFile    string
	StringsChecked int
	StringsTotal   int
	Findings       int
	Suggested      int
	FalsePositive  int
	Outdated       int
	Pct            float64
	Note           string
	LastError      string
	URL            string // polling endpoint
	StopURL        string // "" for non-admins
	ReviewURL      string // link to "Проверка" tab
}

func (s *Server) reviewJobView(p *db.Project, lang string, admin bool) *reviewJobView {
	job := s.runJobFor(p.ID, lang)
	if job == nil {
		return nil
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	kind := job.currentKindLocked()
	if kind != db.RunKindReviewA && kind != db.RunKindReviewB {
		return nil
	}
	if job.status == db.RunStatusPaused || job.status == db.RunStatusStopped {
		return nil
	}
	pos := job.filesDone + 1
	if job.filesTotal > 0 && pos > job.filesTotal {
		pos = job.filesTotal
	}
	pct := 0.0
	if job.stringsTotal > 0 {
		done := min(job.stringsChecked, job.stringsTotal)
		pct = float64(done) * 100 / float64(job.stringsTotal)
	} else if job.filesTotal > 0 {
		pct = float64(job.filesDone) * 100 / float64(job.filesTotal)
	}
	stopPath := "review/stop"
	pollPath := "review"
	if kind == db.RunKindReviewB {
		stopPath = "review/b/stop"
		pollPath = "review/b"
	}
	v := &reviewJobView{
		RunID:          job.currentRunIDLocked(),
		Kind:           kind,
		By:             job.by,
		Status:         job.status,
		Running:        job.status == db.RunStatusRunning,
		FilesPos:       pos,
		FilesDone:      job.filesDone,
		FilesTotal:     job.filesTotal,
		CurrentFile:    job.currentFile,
		StringsChecked: job.stringsChecked,
		StringsTotal:   job.stringsTotal,
		Findings:       job.findings,
		Suggested:      job.suggested,
		FalsePositive:  job.falsePositive,
		Outdated:       job.outdated,
		Pct:            pct,
		Note:           job.note,
		LastError:      job.lastError,
		URL:            toolURL(p.Slug, lang, pollPath),
		ReviewURL:      projectURL(p.Slug, db.Filter{Lang: lang, Status: db.StatusReview}, 1),
	}
	if admin {
		v.StopURL = toolURL(p.Slug, lang, stopPath)
	}
	return v
}

// projectReviewStatus serves the htmx polling fragment for an active Phase A
// or Phase B review run and triggers HX-Refresh once it finishes.
func (s *Server) projectReviewStatus(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	view := s.reviewJobView(p, lang, s.isAdmin(s.currentUser(r)))
	if view == nil || !view.Running {
		if r.Header.Get("HX-Request") != "" {
			w.Header().Set("HX-Refresh", "true")
			return
		}
		http.Redirect(w, r, projectURL(p.Slug, db.Filter{Lang: lang}, 1), http.StatusSeeOther)
		return
	}
	var buf bytes.Buffer
	if err := s.tmpls["project"].ExecuteTemplate(&buf, "review_job", view); err != nil {
		log.Printf("render review_job: %v", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

// startReviewA begins a new Phase A blind-read review run over the project or
// a single file.
func (s *Server) startReviewA(w http.ResponseWriter, r *http.Request) {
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
		refuse("Для этого языка уже идёт прогон модели. Дождитесь конца или остановите его.")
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
	latestA, err := s.db.LatestRun(p.ID, lang, db.RunKindReviewA)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if latestA != nil && latestA.Status == db.RunStatusPaused {
		refuse("Проверка перевода приостановлена. Нажмите «Продолжить проверку» или отмените её.")
		return
	}
	latestB, err := s.db.LatestRun(p.ID, lang, db.RunKindReviewB)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if latestB != nil && latestB.Status == db.RunStatusPaused {
		refuse("Сверка замечаний приостановлена. Продолжите или отмените её перед новой проверкой.")
		return
	}

	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = r.FormValue("scope")
	}
	if scope == "" {
		scope = db.RunScopeProject
	}
	scopeRef := r.URL.Query().Get("scope_ref")
	if scopeRef == "" {
		scopeRef = r.FormValue("scope_ref")
	}
	var files []string
	switch scope {
	case db.RunScopeProject:
		scopeRef = ""
		files, err = s.projectFileList(p.ID)
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
	case db.RunScopeFile:
		if scopeRef == "" {
			refuse("Сначала выберите файл для проверки.")
			return
		}
		files = []string{scopeRef}
	default:
		refuse("Неизвестная область проверки.")
		return
	}

	includeApproved := r.FormValue("include_approved") == "1" || r.URL.Query().Get("include_approved") == "1"
	autoFix := r.FormValue("auto_fix") == "1" || r.URL.Query().Get("auto_fix") == "1"

	totalLines, translatedLines, eligibleLines := 0, 0, 0
	for _, f := range files {
		rows, err := s.db.FileStrings(p.ID, lang, f)
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		for _, row := range rows {
			totalLines++
			if row.Text != "" {
				translatedLines++
				if row.Status == "translated" || (includeApproved && row.Status == "approved") {
					eligibleLines++
				}
			}
		}
	}
	if len(files) == 0 || totalLines == 0 {
		if scope == db.RunScopeFile {
			refuse("В проекте нет файла " + scopeRef + ".")
		} else {
			refuse("В проекте нет строк для проверки.")
		}
		return
	}
	if translatedLines*100/totalLines < reviewMinTranslatedPct {
		if scope == db.RunScopeFile {
			refuse("Файл почти не переведён — сначала переведите хотя бы треть.")
		} else {
			refuse("Проект почти не переведён — сначала переведите хотя бы треть.")
		}
		return
	}
	if eligibleLines == 0 {
		refuse("Нет строк для проверки: все переведённые строки уже одобрены. Отметьте «Проверять также одобренные строки», чтобы проверить и их.")
		return
	}

	// Preflight: supersede existing live findings in the same scope before creating the run.
	if _, err := s.db.SupersedeOpen(p.ID, lang, scope, scopeRef); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	u := s.currentUser(r)
	initStats := reviewRunStats{
		FilesTotal:   len(files),
		StringsTotal: eligibleLines,
		AutoFix:      autoFix,
	}
	run := db.LLMRun{
		ProjectID:       p.ID,
		Language:        lang,
		Kind:            db.RunKindReviewA,
		Scope:           scope,
		ScopeRef:        scopeRef,
		Status:          db.RunStatusRunning,
		CursorFile:      files[0],
		CursorSeq:       0,
		IncludeApproved: includeApproved,
		CreatedBy:       u.ID,
		Stats:           initStats.encode(),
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
		activeKind:   db.RunKindReviewA,
		activeRunID:  runID,
		autoFix:      autoFix,
		status:       db.RunStatusRunning,
		cursorFile:   files[0],
		cursorSeq:    0,
		filesTotal:   len(files),
		stringsTotal: eligibleLines,
		currentFile:  files[0],
	}
	if !s.registerRunJob(p.ID, lang, job) {
		cancel()
		_ = s.db.SetRunStatus(runID, db.RunStatusStopped, "отменено: уже идёт другой прогон", "")
		refuse("Для этого языка уже идёт прогон модели.")
		return
	}
	s.auditRunStart(r, db.RunKindReviewA, scope, lang, runID)
	log.Printf("review-a %s (%s): run=%d started by %s, scope=%s (%s), %d files, %d lines, include_approved=%v, auto_fix=%v",
		p.Slug, lang, runID, u.Username, scope, scopeRef, len(files), eligibleLines, includeApproved, autoFix)
	s.background("review-a "+p.Slug, func() { s.runReviewA(ctx, p, job) })
	redirectAfterRunPost(w, r, back)
}

// resumeReviewA continues the latest paused Phase A run from its stored
// cursor_file and cursor_seq on the same llm_runs record.
func (s *Server) resumeReviewA(w http.ResponseWriter, r *http.Request) {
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
	latest, err := s.db.LatestRun(p.ID, lang, db.RunKindReviewA)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if latest == nil || latest.Status != db.RunStatusPaused {
		refuse("Нет приостановленной проверки перевода, которую можно продолжить.")
		return
	}
	var files []string
	if latest.Scope == db.RunScopeFile && latest.ScopeRef != "" {
		files = []string{latest.ScopeRef}
	} else {
		files, err = s.projectFileList(p.ID)
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if len(files) == 0 {
		refuse("В проекте нет файлов для проверки.")
		return
	}
	startIdx := findFileCursor(files, latest.CursorFile)
	stats := decodeReviewRunStats(latest.Stats)
	stats.FilesTotal = len(files)
	stats.FilesDone = min(startIdx, len(files))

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
		activeKind:     db.RunKindReviewA,
		activeRunID:    latest.ID,
		autoFix:        stats.AutoFix,
		status:         db.RunStatusRunning,
		cursorFile:     curFile,
		cursorSeq:      latest.CursorSeq,
		filesTotal:     stats.FilesTotal,
		filesDone:      stats.FilesDone,
		stringsTotal:   stats.StringsTotal,
		stringsChecked: stats.StringsChecked,
		findings:       stats.Findings,
		currentFile:    curFile,
	}
	if !s.registerRunJob(p.ID, lang, job) {
		cancel()
		_ = s.db.SetRunStatus(latest.ID, db.RunStatusPaused, latest.Note, "")
		refuse("Для этого языка уже идёт прогон модели.")
		return
	}
	s.auditRunResume(r, db.RunKindReviewA, latest.Scope, lang, latest.ID)
	log.Printf("review-a %s (%s): run=%d resumed by %s at %s:%d", p.Slug, lang, latest.ID, u.Username, curFile, latest.CursorSeq)
	s.background("review-a "+p.Slug, func() { s.runReviewA(ctx, p, job) })
	redirectAfterRunPost(w, r, back)
}

// stopReviewA cancels an active Phase A run (moving it to paused) or clears a
// finished review banner.
func (s *Server) stopReviewA(w http.ResponseWriter, r *http.Request) {
	s.stopReviewKind(w, r, db.RunKindReviewA)
}

func (s *Server) stopReviewKind(w http.ResponseWriter, r *http.Request, wantKind string) {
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
		kind := job.currentKindLocked()
		running := job.status == db.RunStatusRunning
		runID := job.currentRunIDLocked()
		job.mu.Unlock()
		if kind == wantKind || (kind == db.RunKindReviewB && wantKind == db.RunKindReviewA) {
			if running {
				job.cancel()
				select {
				case <-job.stop:
				case <-time.After(5 * time.Second):
				}
				s.auditRunStop(r, kind, runID, db.RunStatusPaused)
			} else {
				s.jobsMu.Lock()
				if s.runJobs[jobKey{p.ID, lang}] == job {
					delete(s.runJobs, jobKey{p.ID, lang})
				}
				s.jobsMu.Unlock()
			}
		}
	}
	redirectAfterRunPost(w, r, back)
}

// abandonReviewA marks the latest paused Phase A run as stopped.
func (s *Server) abandonReviewA(w http.ResponseWriter, r *http.Request) {
	s.abandonReviewKind(w, r, db.RunKindReviewA, "Проверка перевода отменена. Уже найденные замечания сохранены.")
}

func (s *Server) abandonReviewKind(w http.ResponseWriter, r *http.Request, kind, okMsg string) {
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
		s.setFlash(w, "err", "Сначала остановите активный прогон модели.")
		redirectAfterRunPost(w, r, back)
		return
	}
	latest, err := s.db.LatestRun(p.ID, lang, kind)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if latest == nil || latest.Status != db.RunStatusPaused {
		s.setFlash(w, "err", "Нет приостановленной проверки.")
		redirectAfterRunPost(w, r, back)
		return
	}
	if err := s.db.SetRunStatus(latest.ID, db.RunStatusStopped, "прервано пользователем", ""); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.jobsMu.Lock()
	if cur := s.runJobs[jobKey{p.ID, lang}]; cur != nil {
		cur.mu.Lock()
		match := cur.currentRunIDLocked() == latest.ID
		cur.mu.Unlock()
		if match {
			delete(s.runJobs, jobKey{p.ID, lang})
		}
	}
	s.jobsMu.Unlock()
	s.auditRunStop(r, kind, latest.ID, db.RunStatusStopped)
	s.setFlash(w, "ok", okMsg)
	redirectAfterRunPost(w, r, back)
}

// askReviewA sends one Phase A request respecting the background and global
// LLM slot semaphores so interactive editor suggestions keep priority.
func (s *Server) askReviewA(ctx context.Context, req llm.ReviewARequest) (*llm.ReviewAResult, error) {
	select {
	case s.fileLLMSlots <- struct{}{}:
		defer func() { <-s.fileLLMSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case s.llmSlots <- struct{}{}:
		defer func() { <-s.llmSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	return s.llm.ReviewA(ctx, req)
}

func (s *Server) llmCharacters(projectID int64) (map[string]db.Character, []llm.Character) {
	chars, _ := s.db.Characters(projectID)
	out := make([]llm.Character, 0, len(chars))
	for _, c := range chars {
		out = append(out, llm.Character{Code: c.Code, Name: c.Name, Note: c.Note, SpeechStyle: c.SpeechStyle})
	}
	return chars, out
}

// runReviewA executes Phase A in the background and optionally chains straight
// into Phase B on the same job slot if autoFix is true and findings > 0.
func (s *Server) runReviewA(ctx context.Context, p *db.Project, job *runJob) {
	finished := false
	lang := job.run.Language
	runID := job.run.ID
	snapshotStats := func() reviewRunStats {
		job.mu.Lock()
		defer job.mu.Unlock()
		return reviewRunStats{
			FilesTotal:     job.filesTotal,
			FilesDone:      job.filesDone,
			StringsTotal:   job.stringsTotal,
			StringsChecked: job.stringsChecked,
			Findings:       job.findings,
			AutoFix:        job.autoFix,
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
		st := reviewRunStats{
			FilesTotal:     job.filesTotal,
			FilesDone:      job.filesDone,
			StringsTotal:   job.stringsTotal,
			StringsChecked: job.stringsChecked,
			Findings:       job.findings,
			AutoFix:        job.autoFix,
		}
		job.mu.Unlock()
		if err := s.db.SetRunStatus(runID, status, note, st.encode()); err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("review-a %s (%s): run=%d set status %s: %v", p.Slug, lang, runID, status, err)
		}
		s.auditRunFinish(job.ip, job.by, db.RunKindReviewA, runID, status, st.Findings)
		log.Printf("review-a %s (%s): run=%d %s, files=%d/%d, checked=%d, findings=%d. %s",
			p.Slug, lang, runID, status, st.FilesDone, st.FilesTotal, st.StringsChecked, st.Findings, note)
		close(job.stop)
	}
	defer func() {
		if rec := recover(); rec != nil {
			if !finished {
				finish(db.RunStatusFailed, "Проверка прервана ошибкой сервера; подробности в журнале.")
			}
			panic(rec)
		}
	}()

	chars, llmChars := s.llmCharacters(p.ID)
	rules := s.modelRules()
	batchSize := s.reviewABatchLines
	if batchSize <= 0 {
		batchSize = reviewABatchLinesDef
	}

	for i := job.startIdx; i < len(job.files); i++ {
		if ctx.Err() != nil {
			finish(db.RunStatusPaused, "Остановлено.")
			return
		}
		file := job.files[i]
		startSeq := 0
		job.mu.Lock()
		job.currentFile = file
		job.cursorFile = file
		if i == job.startIdx {
			startSeq = job.cursorSeq
		} else {
			job.cursorSeq = 0
		}
		job.mu.Unlock()

		rows, err := s.db.FileStrings(p.ID, lang, file)
		if err != nil {
			log.Printf("review-a %s (%s): load %s: %v", p.Slug, lang, file, err)
			finish(db.RunStatusFailed, "Не удалось прочитать файл "+file+" из базы.")
			return
		}

		// Eligible strings in script order (ref_line, id), skipping rows at or
		// before startSeq on resume.
		var eligible []int
		for idx, r := range rows {
			if r.Text == "" {
				continue
			}
			if r.Status != "translated" && !(job.run.IncludeApproved && r.Status == "approved") {
				continue
			}
			if idx+1 <= startSeq {
				continue
			}
			eligible = append(eligible, idx)
		}

		busy := 0
		for pos := 0; pos < len(eligible); {
			if ctx.Err() != nil {
				finish(db.RunStatusPaused, "Остановлено.")
				return
			}
			end := min(pos+batchSize, len(eligible))
			chunk := eligible[pos:end]
			req := buildReviewABatch(lang, rules, p.Notes, llmChars, chars, job.run.IncludeApproved, rows, chunk)

			res, err := s.askReviewA(ctx, req)
			if ctx.Err() != nil {
				finish(db.RunStatusPaused, "Остановлено.")
				return
			}
			if err != nil {
				var e *llm.Error
				errors.As(err, &e)
				kind := ""
				if e != nil {
					kind = e.Kind
				}
				log.Printf("review-a %s (%s): %s: %v", p.Slug, lang, file, err)
				switch kind {
				case llm.KindTooLong:
					if len(chunk) > 1 {
						batchSize = max(1, len(chunk)/2)
						continue
					}
					finish(db.RunStatusFailed, "Запрос не помещается в окно модели даже для одной строки.")
					return
				case llm.KindRateLimit, llm.KindUnavailable, llm.KindNetwork:
					if busy < len(s.jobWaits) {
						wait := s.jobWaits[busy]
						if e != nil && e.RetryAfter > wait {
							wait = min(e.RetryAfter, fileMaxRetryAfter)
						}
						busy++
						job.mu.Lock()
						job.lastError = fmt.Sprintf("%s Жду и пробую снова (попытка %d из %d).", fileProblem(err), busy, len(s.jobWaits))
						job.mu.Unlock()
						if !sleep(ctx, wait) {
							finish(db.RunStatusPaused, "Остановлено.")
							return
						}
						continue
					}
					finish(db.RunStatusFailed, fileProblem(err))
					return
				default:
					finish(db.RunStatusFailed, fileProblem(err))
					return
				}
			}
			if busy > 0 {
				busy = 0
				job.mu.Lock()
				job.lastError = ""
				job.mu.Unlock()
			}

			created := 0
			for _, f := range res.Findings {
				if f.N < 1 || f.N > len(chunk) {
					continue
				}
				row := rows[chunk[f.N-1]]
				if _, err := s.db.CreateFinding(db.Finding{
					ProjectID:       p.ID,
					StringID:        row.ID,
					Language:        lang,
					RunAID:          runID,
					Scope:           job.run.Scope,
					ScopeRef:        job.run.ScopeRef,
					Category:        f.Category,
					Reason:          f.Reason,
					State:           db.FindingOpen,
					TranslationMark: db.TextMark(row.Text),
					WasApproved:     row.Status == "approved",
				}); err != nil {
					log.Printf("review-a %s (%s): save finding for string %d: %v", p.Slug, lang, row.ID, err)
					finish(db.RunStatusFailed, "Не удалось сохранить замечание в базу.")
					return
				}
				created++
			}

			lastSeq := chunk[len(chunk)-1] + 1
			job.mu.Lock()
			job.stringsChecked += len(chunk)
			job.findings += created
			job.cursorSeq = lastSeq
			st := reviewRunStats{
				FilesTotal:     job.filesTotal,
				FilesDone:      job.filesDone,
				StringsTotal:   job.stringsTotal,
				StringsChecked: job.stringsChecked,
				Findings:       job.findings,
				AutoFix:        job.autoFix,
			}
			job.mu.Unlock()
			if err := s.db.UpdateRunCursor(runID, file, lastSeq, st.encode()); err != nil && !errors.Is(err, sql.ErrNoRows) {
				log.Printf("review-a %s (%s): run=%d cursor %s:%d: %v", p.Slug, lang, runID, file, lastSeq, err)
			}

			pos = end
			if pos < len(eligible) && !sleep(ctx, s.jobPause) {
				finish(db.RunStatusPaused, "Остановлено.")
				return
			}
		}

		// File completed: advance filesDone and move cursor to next file.
		job.mu.Lock()
		job.filesDone = i + 1
		nextFile, nextSeq := file, job.cursorSeq
		if i+1 < len(job.files) {
			nextFile, nextSeq = job.files[i+1], 0
			job.cursorFile = nextFile
			job.cursorSeq = 0
		}
		st := reviewRunStats{
			FilesTotal:     job.filesTotal,
			FilesDone:      job.filesDone,
			StringsTotal:   job.stringsTotal,
			StringsChecked: job.stringsChecked,
			Findings:       job.findings,
			AutoFix:        job.autoFix,
		}
		job.mu.Unlock()
		if err := s.db.UpdateRunCursor(runID, nextFile, nextSeq, st.encode()); err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("review-a %s (%s): run=%d cursor %s:%d: %v", p.Slug, lang, runID, nextFile, nextSeq, err)
		}
	}

	st := snapshotStats()
	if st.Findings == 0 {
		finish(db.RunStatusDone, "Замечаний не найдено.")
		return
	}
	noteA := fmt.Sprintf("Помечено %d из %d строк.", st.Findings, st.StringsChecked)
	if !job.autoFix || ctx.Err() != nil {
		finish(db.RunStatusDone, noteA)
		return
	}

	// Phase A finished with findings and auto_fix is on: close out review_a
	// and chain straight into Phase B on the same runJob slot.
	if err := s.db.SetRunStatus(runID, db.RunStatusDone, noteA, st.encode()); err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("review-a %s (%s): run=%d set done: %v", p.Slug, lang, runID, err)
	}
	s.auditRunFinish(job.ip, job.by, db.RunKindReviewA, runID, db.RunStatusDone, st.Findings)
	log.Printf("review-a %s (%s): run=%d done, findings=%d; chaining into review_b", p.Slug, lang, runID, st.Findings)

	initB := reviewRunStats{StringsTotal: st.Findings}
	runBID, err := s.db.CreateRun(db.LLMRun{
		ProjectID: p.ID,
		Language:  lang,
		Kind:      db.RunKindReviewB,
		Scope:     job.run.Scope,
		ScopeRef:  job.run.ScopeRef,
		Status:    db.RunStatusRunning,
		CreatedBy: job.userID,
		Stats:     initB.encode(),
	})
	if err != nil {
		log.Printf("review-b %s (%s): auto-start create run: %v", p.Slug, lang, err)
		finished = true
		job.mu.Lock()
		job.status = db.RunStatusDone
		job.note = noteA + " Сверку с оригиналом не удалось запустить автоматически."
		job.endedAt = time.Now()
		job.mu.Unlock()
		close(job.stop)
		return
	}
	job.mu.Lock()
	job.activeKind = db.RunKindReviewB
	job.activeRunID = runBID
	job.cursorFile = ""
	job.cursorSeq = 0
	job.stringsTotal = st.Findings
	job.stringsChecked = 0
	job.suggested = 0
	job.falsePositive = 0
	job.outdated = 0
	job.note = ""
	job.lastError = ""
	job.mu.Unlock()
	auditLine(job.ip, job.by, "llm run start", fmt.Sprintf("kind=%s scope=%s lang=%s run=%d", db.RunKindReviewB, job.run.Scope, lang, runBID))
	finished = true // runReviewBBody owns closing job.stop from here on
	s.runReviewBBody(ctx, p, job, runBID, job.run.Scope, job.run.ScopeRef, 0)
}
