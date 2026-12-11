package web

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"locale/internal/db"
	"locale/internal/llm"
	"locale/internal/qa"
	"locale/internal/rpy"
)

// Phase B review orchestrator: checks open findings from Phase A against their
// original source text, surrounding dialogue, character descriptions and
// matched glossary terms, recording either a "suggested" fix or a
// "false_positive" verdict without overwriting findings resolved meanwhile.

const (
	reviewBBatchLinesDef = 10
	reviewBBatchLinesMin = 5
	reviewBBatchLinesMax = 30
)

// startReviewB begins a Phase B source-comparison run over open findings left
// by a completed Phase A run.
func (s *Server) startReviewB(w http.ResponseWriter, r *http.Request) {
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
	if latestA == nil {
		refuse("Сначала завершите проверку перевода.")
		return
	}
	if latestA.Status == db.RunStatusPaused {
		refuse("Проверка перевода приостановлена — сначала продолжите или отмените её.")
		return
	}
	if latestA.Status != db.RunStatusDone {
		refuse("Сначала завершите проверку перевода.")
		return
	}

	latestB, err := s.db.LatestRun(p.ID, lang, db.RunKindReviewB)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if latestB != nil && latestB.Status == db.RunStatusPaused {
		refuse("Сверка с оригиналом приостановлена. Нажмите «Продолжить сверку» или отмените её.")
		return
	}

	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = r.FormValue("scope")
	}
	scopeRef := r.URL.Query().Get("scope_ref")
	if scopeRef == "" {
		scopeRef = r.FormValue("scope_ref")
	}
	if scope == "" {
		scope, scopeRef = latestA.Scope, latestA.ScopeRef
	}
	if scope == db.RunScopeProject {
		scopeRef = ""
	}
	if scope != db.RunScopeProject && scope != db.RunScopeFile {
		refuse("Неизвестная область сверки.")
		return
	}

	findings, err := s.db.ListOpenFindings(p.ID, lang, scope, scopeRef, 0)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if len(findings) == 0 {
		refuse("Нечего исправлять: открытых замечаний нет.")
		return
	}

	u := s.currentUser(r)
	initStats := reviewRunStats{StringsTotal: len(findings)}
	run := db.LLMRun{
		ProjectID: p.ID,
		Language:  lang,
		Kind:      db.RunKindReviewB,
		Scope:     scope,
		ScopeRef:  scopeRef,
		Status:    db.RunStatusRunning,
		CursorSeq: 0,
		CreatedBy: u.ID,
		Stats:     initStats.encode(),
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
		startedAt:    time.Now(),
		cancel:       cancel,
		stop:         make(chan struct{}),
		activeKind:   db.RunKindReviewB,
		activeRunID:  runID,
		status:       db.RunStatusRunning,
		stringsTotal: len(findings),
	}
	if !s.registerRunJob(p.ID, lang, job) {
		cancel()
		_ = s.db.SetRunStatus(runID, db.RunStatusStopped, "отменено: уже идёт другой прогон", "")
		refuse("Для этого языка уже идёт прогон модели.")
		return
	}
	s.auditRunStart(r, db.RunKindReviewB, scope, lang, runID)
	log.Printf("review-b %s (%s): run=%d started by %s, scope=%s (%s), %d open findings",
		p.Slug, lang, runID, u.Username, scope, scopeRef, len(findings))
	s.background("review-b "+p.Slug, func() { s.runReviewB(ctx, p, job) })
	redirectAfterRunPost(w, r, back)
}

// resumeReviewB continues the latest paused Phase B run from its stored
// cursor_seq (last processed finding id).
func (s *Server) resumeReviewB(w http.ResponseWriter, r *http.Request) {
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
	latest, err := s.db.LatestRun(p.ID, lang, db.RunKindReviewB)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if latest == nil || latest.Status != db.RunStatusPaused {
		refuse("Нет приостановленной сверки с оригиналом, которую можно продолжить.")
		return
	}
	stats := decodeReviewRunStats(latest.Stats)
	if err := s.db.SetRunStatus(latest.ID, db.RunStatusRunning, "", stats.encode()); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	latest.Status = db.RunStatusRunning
	u := s.currentUser(r)

	ctx, cancel := context.WithCancel(context.Background())
	job := &runJob{
		run:            latest,
		by:             u.Username,
		ip:             s.clientIP(r).String(),
		userID:         u.ID,
		startedAt:      time.Now(),
		cancel:         cancel,
		stop:           make(chan struct{}),
		activeKind:     db.RunKindReviewB,
		activeRunID:    latest.ID,
		status:         db.RunStatusRunning,
		cursorSeq:      latest.CursorSeq,
		stringsTotal:   stats.StringsTotal,
		stringsChecked: stats.StringsChecked,
		suggested:      stats.Suggested,
		falsePositive:  stats.FalsePositive,
		outdated:       stats.Outdated,
	}
	if !s.registerRunJob(p.ID, lang, job) {
		cancel()
		_ = s.db.SetRunStatus(latest.ID, db.RunStatusPaused, latest.Note, "")
		refuse("Для этого языка уже идёт прогон модели.")
		return
	}
	s.auditRunResume(r, db.RunKindReviewB, latest.Scope, lang, latest.ID)
	log.Printf("review-b %s (%s): run=%d resumed by %s after finding=%d", p.Slug, lang, latest.ID, u.Username, latest.CursorSeq)
	s.background("review-b "+p.Slug, func() { s.runReviewB(ctx, p, job) })
	redirectAfterRunPost(w, r, back)
}

func (s *Server) stopReviewB(w http.ResponseWriter, r *http.Request) {
	s.stopReviewKind(w, r, db.RunKindReviewB)
}

func (s *Server) abandonReviewB(w http.ResponseWriter, r *http.Request) {
	s.abandonReviewKind(w, r, db.RunKindReviewB, "Сверка с оригиналом отменена. Уже сформированные предложения сохранены.")
}

func (s *Server) askReviewB(ctx context.Context, req llm.ReviewBRequest) (*llm.ReviewBResult, error) {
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
	return s.llm.ReviewB(ctx, req)
}

func (s *Server) runReviewB(ctx context.Context, p *db.Project, job *runJob) {
	s.runReviewBBody(ctx, p, job, job.run.ID, job.run.Scope, job.run.ScopeRef, int64(job.cursorSeq))
}

// runReviewBBody runs Phase B for either a standalone Phase B job or a Phase B
// chained right after Phase A, closing job.stop when done.
func (s *Server) runReviewBBody(ctx context.Context, p *db.Project, job *runJob, runID int64, scope, scopeRef string, afterID int64) {
	finished := false
	lang := job.run.Language
	snapshotStats := func() reviewRunStats {
		job.mu.Lock()
		defer job.mu.Unlock()
		return reviewRunStats{
			StringsTotal:   job.stringsTotal,
			StringsChecked: job.stringsChecked,
			Suggested:      job.suggested,
			FalsePositive:  job.falsePositive,
			Outdated:       job.outdated,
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
			StringsTotal:   job.stringsTotal,
			StringsChecked: job.stringsChecked,
			Suggested:      job.suggested,
			FalsePositive:  job.falsePositive,
			Outdated:       job.outdated,
		}
		job.mu.Unlock()
		if err := s.db.SetRunStatus(runID, status, note, st.encode()); err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("review-b %s (%s): run=%d set status %s: %v", p.Slug, lang, runID, status, err)
		}
		s.auditRunFinish(job.ip, job.by, db.RunKindReviewB, runID, status, st.Suggested)
		log.Printf("review-b %s (%s): run=%d %s, checked=%d, suggested=%d, false_positive=%d, outdated=%d. %s",
			p.Slug, lang, runID, status, st.StringsChecked, st.Suggested, st.FalsePositive, st.Outdated, note)
		close(job.stop)
	}
	defer func() {
		if rec := recover(); rec != nil {
			if !finished {
				finish(db.RunStatusFailed, "Сверка прервана ошибкой сервера; подробности в журнале.")
			}
			panic(rec)
		}
	}()

	findings, err := s.db.ListOpenFindings(p.ID, lang, scope, scopeRef, afterID)
	if err != nil {
		log.Printf("review-b %s (%s): list open findings: %v", p.Slug, lang, err)
		finish(db.RunStatusFailed, "Не удалось прочитать открытые замечания из базы.")
		return
	}
	job.mu.Lock()
	if job.stringsChecked+len(findings) > job.stringsTotal {
		job.stringsTotal = job.stringsChecked + len(findings)
	}
	job.mu.Unlock()

	chars, llmChars := s.llmCharacters(p.ID)
	allGlossary, _ := s.db.Glossary(p.ID, lang)
	rules := s.modelRules()

	batchSize := s.reviewBBatchLines
	if batchSize <= 0 {
		batchSize = reviewBBatchLinesDef
	}

	type batchEntry struct {
		finding db.Finding
		str     *db.String
	}

	markedOutdated := map[int64]bool{}
	busy := 0
	for pos := 0; pos < len(findings); {
		if ctx.Err() != nil {
			finish(db.RunStatusPaused, "Остановлено.")
			return
		}
		end := min(pos+batchSize, len(findings))
		chunk := findings[pos:end]

		var (
			candidates  []llm.ReviewCandidate
			entries     []batchEntry
			glossary    []llm.GlossaryTerm
			seenTerms   = map[string]bool{}
			newOutdated = 0
		)
		for _, f := range chunk {
			str, err := s.db.StringByID(f.StringID)
			if err != nil || str.Obsolete {
				continue
			}
			tr, err := s.db.TranslationForRead(f.StringID, lang)
			if err != nil {
				log.Printf("review-b %s (%s): load translation %d: %v", p.Slug, lang, f.StringID, err)
				finish(db.RunStatusFailed, "Не удалось прочитать перевод строки из базы.")
				return
			}
			if db.TextMark(tr.Text) != f.TranslationMark {
				if !markedOutdated[f.ID] {
					if err := s.db.MarkOutdated(f.ID); err != nil {
						log.Printf("review-b %s (%s): mark outdated %d: %v", p.Slug, lang, f.ID, err)
					}
					markedOutdated[f.ID] = true
					newOutdated++
				}
				continue
			}
			before, after, _ := s.db.Context(str, lang, 2)
			if len(after) > 1 {
				after = after[:1]
			}
			for _, t := range db.MatchTerms(allGlossary, str.SourceText) {
				if t.Translation != "" && !seenTerms[t.Term] {
					seenTerms[t.Term] = true
					glossary = append(glossary, llm.GlossaryTerm{Term: t.Term, Translation: t.Translation, Note: t.Note})
				}
			}
			candidates = append(candidates, llm.ReviewCandidate{
				N:           len(candidates) + 1,
				Who:         speakerDisplay(chars, str.Speaker),
				UI:          uiKind(str.Kind),
				SourceText:  str.SourceText,
				CurrentText: tr.Text,
				Reason:      f.Reason,
				Before:      rowsToReviewLines(before, chars),
				After:       rowsToReviewLines(after, chars),
			})
			entries = append(entries, batchEntry{finding: f, str: str})
		}

		if newOutdated > 0 {
			job.mu.Lock()
			job.outdated += newOutdated
			job.mu.Unlock()
		}

		newSuggested, newFalsePos := 0, 0
		if len(candidates) > 0 {
			req := llm.ReviewBRequest{
				Lang:       lang,
				Rules:      rules,
				GameNotes:  p.Notes,
				Characters: llmChars,
				Glossary:   glossary,
				Batch:      candidates,
			}
			res, err := s.askReviewB(ctx, req)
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
				log.Printf("review-b %s (%s): %v", p.Slug, lang, err)
				switch kind {
				case llm.KindTooLong:
					if len(chunk) > 1 {
						batchSize = max(1, len(chunk)/2)
						continue
					}
					finish(db.RunStatusFailed, "Запрос не помещается в окно модели даже для одного замечания.")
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

			for _, item := range res.Results {
				if item.N < 1 || item.N > len(entries) {
					continue
				}
				entry := entries[item.N-1]
				switch item.Verdict {
				case "fix":
					sug := cleanText(item.Suggestion)
					if sug == "" || len(sug) > maxTranslation {
						log.Printf("review-b %s (%s): finding=%d empty or oversized suggestion, keeping open", p.Slug, lang, entry.finding.ID)
						continue
					}
					if qa.Verdict(entry.str.SourceText, sug, entry.str.Kind == rpy.KindDialog) == qa.Error {
						log.Printf("review-b %s (%s): finding=%d suggestion breaks Ren'Py markup, keeping open", p.Slug, lang, entry.finding.ID)
						continue
					}
					updated, err := s.db.UpdateFindingB(entry.finding.ID, sug, item.Rationale, item.Category, db.FindingSuggested, runID)
					if err != nil {
						log.Printf("review-b %s (%s): update finding=%d: %v", p.Slug, lang, entry.finding.ID, err)
						finish(db.RunStatusFailed, "Не удалось сохранить предложение в базу.")
						return
					}
					if updated {
						newSuggested++
					}
				case "false_positive":
					updated, err := s.db.UpdateFindingB(entry.finding.ID, "", item.Rationale, item.Category, db.FindingFalsePositive, runID)
					if err != nil {
						log.Printf("review-b %s (%s): update finding=%d: %v", p.Slug, lang, entry.finding.ID, err)
						finish(db.RunStatusFailed, "Не удалось обновить замечание в базе.")
						return
					}
					if updated {
						newFalsePos++
					}
				}
			}
		}

		lastID := int(chunk[len(chunk)-1].ID)
		job.mu.Lock()
		job.stringsChecked += len(chunk)
		job.suggested += newSuggested
		job.falsePositive += newFalsePos
		job.cursorSeq = lastID
		st := reviewRunStats{
			StringsTotal:   job.stringsTotal,
			StringsChecked: job.stringsChecked,
			Suggested:      job.suggested,
			FalsePositive:  job.falsePositive,
			Outdated:       job.outdated,
		}
		job.mu.Unlock()
		if err := s.db.UpdateRunCursor(runID, "", lastID, st.encode()); err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("review-b %s (%s): run=%d cursor %d: %v", p.Slug, lang, runID, lastID, err)
		}

		pos = end
		if pos < len(findings) && !sleep(ctx, s.jobPause) {
			finish(db.RunStatusPaused, "Остановлено.")
			return
		}
	}

	st := snapshotStats()
	note := fmt.Sprintf("Предложено %d исправлений, %d false_positive.", st.Suggested, st.FalsePositive)
	if st.Outdated > 0 {
		note = fmt.Sprintf("Предложено %d исправлений, %d false_positive, устарело: %d.", st.Suggested, st.FalsePositive, st.Outdated)
	}
	finish(db.RunStatusDone, note)
}
