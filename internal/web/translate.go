package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"locale/internal/db"
	"locale/internal/llm"
	"locale/internal/rpy"
)

// Translating a file with the model.
//
// An admin gives the model a file, and it translates the lines that have no
// translation yet. This is a run: a background task that goes through the
// file a batch of lines per request, writes each answer to the database as
// soon as it comes, and can be watched and stopped from the project page.
// Nothing waits for the end — what is translated is there at once, and a run
// that is stopped, fails or dies with the server leaves its work behind;
// starting it again goes on with what is left.
//
// Every request shows the model the project's context and the whole file
// (package llm, file.go), so a line is translated as part of its scene. What
// the model writes is stored as ordinary translations marked as its own
// (package db, machine.go) for people to check.

const (
	fileBatchLines    = 30              // lines asked of the model in one request
	fileContextTokens = 60000           // about how much of a file and of the run's work goes with a request
	fileMinContext    = 2000            // below this there is no room left to shrink into
	fileTimeout       = 5 * time.Minute // for one request
	fileLineAttempts  = 2               // times a line is asked for before it is given up on
	fileBarrenLimit   = 12              // answers without a single translation, in a row, before the run gives up
	filePause         = time.Second     // between two requests of a run
	fileJobKept       = 12 * time.Hour  // how long a finished run stays on the project page
	fileMaxRetryAfter = 5 * time.Minute // cap on Retry-After honored during a file run
)

// How long a run waits before asking again when the service is busy or out
// of reach; after the last wait it gives up.
var fileWaits = []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute}

// States of a run.
const (
	jobRunning = "running"
	jobDone    = "done"    // went through the whole file
	jobStopped = "stopped" // by an admin
	jobFailed  = "failed"  // gave up; note says why
)

type jobKey struct {
	project int64
	lang    string
}

// fileJob is one run of the model over a file. There is at most one per
// project and language at a time.
type fileJob struct {
	project int64
	lang    string
	file    string
	by      string // who started it
	userID  int64
	cancel  context.CancelFunc
	ended   chan struct{} // closed when the run is over

	mu      sync.Mutex
	state   string
	total   int    // lines without a translation when the run began
	written int    // translated by the model and stored
	skipped int    // given up on: the model would not, or could not, translate them
	left    int    // still to be asked for
	note    string // what the run is waiting for, or why it stopped
	endedAt time.Time

	// optional hooks used when runFileJob runs inside a project-wide run
	// (nil for single-file runs, leaving their behavior unchanged)
	onBatch func(written, skipped, lastSeq int)
	onNote  func(note string)
}

// SetFileTranslation changes how a file is given to the model: lines per
// request, and about how many tokens of the file and of the run's earlier
// work go with each. Zero keeps the default.
func (s *Server) SetFileTranslation(batchLines, contextTokens int) {
	if batchLines > 0 {
		s.batchLines = batchLines
	}
	if contextTokens > 0 {
		s.contextTokens = max(contextTokens, fileMinContext)
	}
}

// fileJobFor returns the run of a project and language, or nil. A run that
// ended long ago is forgotten here.
func (s *Server) fileJobFor(project int64, lang string) *fileJob {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	key := jobKey{project, lang}
	job := s.fileJobs[key]
	if job == nil {
		return nil
	}
	job.mu.Lock()
	stale := job.state != jobRunning && time.Since(job.endedAt) > fileJobKept
	job.mu.Unlock()
	if stale {
		delete(s.fileJobs, key)
		return nil
	}
	return job
}

// stopFileJobs stops the runs over a project — over one of its files, or
// with file == "" all of them — and forgets them: what they were translating
// is being deleted.
func (s *Server) stopFileJobs(project int64, file string) {
	s.jobsMu.Lock()
	var stopped []*fileJob
	for key, job := range s.fileJobs {
		if key.project == project && (file == "" || job.file == file) {
			stopped = append(stopped, job)
			delete(s.fileJobs, key)
		}
	}
	s.jobsMu.Unlock()
	for _, job := range stopped {
		job.cancel()
		select {
		case <-job.ended:
		case <-time.After(5 * time.Second):
		}
	}
}

// ---------- the run ----------

// fileRun is what a run keeps in hand while it works.
type fileRun struct {
	base    llm.FileRequest // language, notes, characters, glossary, file name
	lines   []llm.FileLine  // the file as it was when the run began
	pos     map[int]int     // line number -> index in lines
	ids     map[int]int64   // line number -> string id
	pending []int           // numbers of the lines still to translate, in script order
	done    [][]llm.Translated
	current map[int]string // what the run has translated, by line number
	tries   map[int]int
}

// lineCost is about what a line adds to a prompt, in tokens. Bytes rather
// than characters are counted: Cyrillic takes two bytes a letter and about
// twice the tokens of Latin text, too.
func lineCost(text, translation, speaker string) int {
	return (len(text)+len(translation)+len(speaker))/3 + 12
}

// newFileRun reads the file and finds what there is to translate in it.
func (s *Server) newFileRun(p *db.Project, lang, file string) (*fileRun, error) {
	rows, err := s.db.FileStrings(p.ID, lang, file)
	if err != nil {
		return nil, err
	}
	run := &fileRun{
		base:    llm.FileRequest{Lang: lang, Rules: s.modelRules(), GameNotes: p.Notes, File: file},
		pos:     map[int]int{},
		ids:     map[int]int64{},
		current: map[int]string{},
		tries:   map[int]int{},
	}
	for i, r := range rows {
		run.lines = append(run.lines, llm.FileLine{
			N: r.Num, Speaker: r.Speaker, Text: r.SourceText, Translation: r.Text, Interface: r.Kind != rpy.KindDialog,
		})
		run.pos[r.Num], run.ids[r.Num] = i, r.ID
		if r.Text == "" && strings.TrimSpace(r.SourceText) != "" {
			run.pending = append(run.pending, r.Num)
		}
	}
	chars, _ := s.db.Characters(p.ID)
	for _, c := range chars {
		run.base.Characters = append(run.base.Characters, llm.Character{Code: c.Code, Name: c.Name, Note: c.Note, SpeechStyle: c.SpeechStyle})
	}
	glossary, _ := s.db.Glossary(p.ID, lang)
	for _, t := range glossary {
		if t.Translation != "" {
			run.base.Glossary = append(run.base.Glossary, llm.Term{Term: t.Term, Translation: t.Translation, Note: t.Note})
		}
	}
	return run, nil
}

func batchCost(b []llm.Translated) int {
	cost := 0
	for _, t := range b {
		cost += lineCost(t.Text, "", "")
	}
	return cost
}

// request builds the next request: up to batch of the pending lines, and as
// much around them as budget — in tokens, roughly — allows.
//
// A file that fits is shown whole and as it was when the run began, followed
// by what the run has translated since. When the accumulated history overflows
// the remaining budget, old batches are dropped in a chunk (at least a quarter
// of the history room) instead of one at a time, so subsequent requests share
// a stable prefix cache. A file that does not fit is shown in part: the lines
// asked for and those around them, more of the earlier than of the later, with
// the run's translations already in place.
func (r *fileRun) request(batch, budget int) llm.FileRequest {
	req := r.base
	req.Batch = r.pending[:min(batch, len(r.pending))]

	// Reserve room for the variable project context in fileSystemPrompt (team
	// rules, game notes, characters, glossary) so large projects do not trigger
	// KindTooLong even on small files.
	if sysCost := llm.EvalPromptTokens(r.base); sysCost > 0 {
		if budget > sysCost {
			budget -= sysCost
		} else {
			budget = 1
		}
	}

	whole := 0
	for _, l := range r.lines {
		whole += lineCost(l.Text, l.Translation, l.Speaker)
	}
	if whole <= budget {
		req.Lines = r.lines
		if len(r.done) > 0 {
			room := budget - whole
			total := 0
			for _, b := range r.done {
				total += batchCost(b)
			}
			if total > room && len(r.done) > 1 {
				// drop enough oldest batches to free at least a quarter of room,
				// always keeping the latest batch so continuity is preserved
				target := room * 3 / 4
				drop := 0
				for drop < len(r.done)-1 && total > target {
					total -= batchCost(r.done[drop])
					drop++
				}
				if drop > 0 {
					r.done = append([][]llm.Translated(nil), r.done[drop:]...)
				}
			}
		}
		req.Done = r.done
		return req
	}

	// an excerpt: the lines of the batch with what lies between them, then
	// outwards, two lines back for every line forward
	line := func(i int) (llm.FileLine, int) {
		l := r.lines[i]
		if tr, ok := r.current[l.N]; ok {
			l.Translation = tr
		}
		return l, lineCost(l.Text, l.Translation, l.Speaker)
	}
	first := r.pos[req.Batch[0]]
	_, cost := line(first)
	last := first
	for k := 1; k < len(req.Batch); k++ {
		// the batch ends where the stretch it spans stops fitting
		stretch := 0
		for i := last + 1; i <= r.pos[req.Batch[k]]; i++ {
			_, c := line(i)
			stretch += c
		}
		if cost+stretch > budget {
			req.Batch = req.Batch[:k]
			break
		}
		cost += stretch
		last = r.pos[req.Batch[k]]
	}
	before, after := first-1, last+1
	for step := 0; before >= 0 || after < len(r.lines); step++ {
		back := step%3 != 2
		if (back && before < 0) || (!back && after >= len(r.lines)) {
			back = !back
		}
		i := after
		if back {
			i = before
		}
		_, c := line(i)
		if cost+c > budget {
			break
		}
		cost += c
		if back {
			before--
		} else {
			after++
		}
	}
	req.Excerpt = true
	for i := before + 1; i < after; i++ {
		l, _ := line(i)
		req.Lines = append(req.Lines, l)
	}
	return req
}

// settle takes the model's answer to a request into account: the lines it
// translated leave the queue, the ones it left out are asked for once more
// and then given up on. It returns how many were given up on.
func (r *fileRun) settle(req llm.FileRequest, got []llm.Translated) (skipped int) {
	have := map[int]bool{}
	for _, t := range got {
		have[t.N] = true
		r.current[t.N] = t.Text
	}
	if len(got) > 0 {
		r.done = append(r.done, got)
	}
	var again []int
	for _, n := range req.Batch {
		if have[n] {
			continue
		}
		if r.tries[n]++; r.tries[n] < fileLineAttempts {
			again = append(again, n)
		} else {
			skipped++
		}
	}
	r.pending = append(again, r.pending[len(req.Batch):]...)
	return skipped
}

// askModel sends one request, waiting for both a background file slot and a
// general model slot first so interactive editor suggestions keep priority.
func (s *Server) askModel(ctx context.Context, req llm.FileRequest) (*llm.FileResult, error) {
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
	return s.llm.TranslateLines(ctx, req)
}

// sleep waits for d, or less if the run is stopped; it reports whether the
// run goes on.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// runFileJob is the run itself. It ends when the file is done, when the run
// is stopped, or when the model cannot be asked any more.
func (s *Server) runFileJob(ctx context.Context, job *fileJob, run *fileRun) {
	finished := false
	finish := func(state, note string) {
		finished = true
		job.mu.Lock()
		job.state, job.note, job.endedAt, job.left = state, note, time.Now(), len(run.pending)
		written, skipped := job.written, job.skipped
		job.mu.Unlock()
		log.Printf("translate %s (%s): %s, %d written, %d skipped, %d left. %s", job.file, job.lang, state, written, skipped, len(run.pending), note)
		close(job.ended)
	}
	// a fault in the run ends the run, not the server, and the page says so
	defer func() {
		if p := recover(); p != nil {
			if !finished {
				finish(jobFailed, "Перевод прерван ошибкой сервера; подробности в журнале. То, что модель успела перевести, сохранено.")
			}
			panic(p) // for background() to log, with the stack
		}
	}()
	setNote := func(note string) {
		job.mu.Lock()
		job.note = note
		job.mu.Unlock()
		if job.onNote != nil {
			job.onNote(note)
		}
	}

	batch, budget := s.batchLines, s.contextTokens
	busy := 0   // failed attempts to reach the service, in a row
	barren := 0 // answers with nothing in them, in a row
	for len(run.pending) > 0 {
		if ctx.Err() != nil {
			finish(jobStopped, "")
			return
		}
		req := run.request(batch, budget)
		res, err := s.askModel(ctx, req)
		if ctx.Err() != nil {
			finish(jobStopped, "")
			return
		}
		if err != nil {
			var e *llm.Error
			errors.As(err, &e)
			kind := ""
			if e != nil {
				kind = e.Kind
			}
			log.Printf("translate %s (%s): %v", job.file, job.lang, err)
			switch kind {
			case llm.KindTooLong:
				// the model's window is smaller than assumed: show it less
				if budget/2 >= fileMinContext {
					budget /= 2
					continue
				}
				finish(jobFailed, "Запрос не помещается в окно модели даже с малой частью файла. Возможно, в LLM_MODEL указана модель с очень маленьким контекстом.")
				return
			case llm.KindRateLimit, llm.KindUnavailable, llm.KindNetwork:
				// no answer in the time allowed: the next try asks for less
				if strings.Contains(e.Detail, "timed out") && len(req.Batch) > 1 {
					batch = (len(req.Batch) + 1) / 2
				}
				if busy < len(s.jobWaits) {
					wait := s.jobWaits[busy]
					if e != nil && e.RetryAfter > wait {
						wait = min(e.RetryAfter, fileMaxRetryAfter)
					}
					busy++
					setNote(fmt.Sprintf("%s Жду и пробую снова (попытка %d из %d).", fileProblem(err), busy, len(s.jobWaits)))
					if !sleep(ctx, wait) {
						finish(jobStopped, "")
						return
					}
					continue
				}
				finish(jobFailed, fileProblem(err)+" Запустите перевод ещё раз позже — он продолжит с того же места.")
				return
			case llm.KindAnswer, llm.KindRefused:
				// a model that answers nothing time after time will not do
				// better on the next thousand lines
				if barren++; barren >= fileBarrenLimit {
					finish(jobFailed, "Модель много раз подряд не дала перевода: отказывается или отвечает не по форме. Проверьте, та ли модель указана в LLM_MODEL; ответы записаны в журнале сервера.")
					return
				}
				// too much at once, or one line the model will not do: ask
				// for half, down to a single line, and pass that one over
				if len(req.Batch) > 1 {
					batch = (len(req.Batch) + 1) / 2
					continue
				}
				dropped := req.Batch[0]
				run.pending = run.pending[1:]
				job.mu.Lock()
				job.skipped++
				job.left = len(run.pending)
				job.mu.Unlock()
				if job.onBatch != nil {
					job.onBatch(0, 1, run.pos[dropped]+1)
				}
				continue
			default:
				finish(jobFailed, fileProblem(err))
				return
			}
		}
		barren = 0
		if busy > 0 {
			busy = 0
			setNote("")
		}

		save := make([]db.MachineLine, len(res.Lines))
		for i, t := range res.Lines {
			save[i] = db.MachineLine{StringID: run.ids[t.N], Text: t.Text}
		}
		written, gone, err := s.db.SaveMachineTranslations(job.lang, save, job.userID)
		if err != nil {
			log.Printf("translate %s (%s): save: %v", job.file, job.lang, err)
			finish(jobFailed, "Не удалось записать переводы в базу. Подробности в журнале сервера.")
			return
		}
		skipped := run.settle(req, res.Lines)
		job.mu.Lock()
		job.written += written
		job.skipped += skipped
		job.left = len(run.pending)
		job.mu.Unlock()
		if job.onBatch != nil {
			lastSeq := 0
			for _, n := range req.Batch {
				if pos := run.pos[n] + 1; pos > lastSeq {
					lastSeq = pos
				}
			}
			job.onBatch(written, skipped, lastSeq)
		}
		if gone == len(save) {
			finish(jobFailed, "Строки этого файла удалены из проекта.")
			return
		}

		// ask for as much as the model has shown it can answer, and grow
		// back towards the usual batch when it answers in full
		switch {
		case len(res.Lines) < len(req.Batch):
			batch = max(1, len(res.Lines))
		case batch < s.batchLines:
			batch = min(batch*2, s.batchLines)
		}
		if len(run.pending) > 0 && !sleep(ctx, s.jobPause) {
			finish(jobStopped, "")
			return
		}
	}
	finish(jobDone, "")
}

// fileProblem says in the user's words why the model could not be asked.
func fileProblem(err error) string {
	var e *llm.Error
	if errors.As(err, &e) {
		switch e.Kind {
		case llm.KindRateLimit:
			return "Превышен лимит запросов к API."
		case llm.KindUnavailable:
			return "API перегружен или не отвечает."
		case llm.KindNetwork:
			return "Нет связи с API."
		}
	}
	return suggestProblem(err)
}

// ---------- pages ----------

// jobView is a run as the project page shows it.
type jobView struct {
	File    string
	By      string
	State   string
	Running bool
	Total   int
	Written int
	Skipped int
	Left    int
	Pct     float64 // of the lines the run began with, how many are settled
	Note    string
	URL     string // where the page asks how the run is doing
	StopURL string // "" for those who may not stop it
	Review  string // the list of what the model translated in this file
}

func (s *Server) jobView(p *db.Project, lang string, admin bool) *jobView {
	job := s.fileJobFor(p.ID, lang)
	if job == nil {
		return nil
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	v := &jobView{
		File: job.file, By: job.by, State: job.state, Running: job.state == jobRunning,
		Total: job.total, Written: job.written, Skipped: job.skipped, Left: job.left, Note: job.note,
		URL:    toolURL(p.Slug, lang, "translate"),
		Review: projectURL(p.Slug, db.Filter{Lang: lang, Status: db.StatusMachine, File: job.file}, 1),
	}
	if job.total > 0 {
		v.Pct = float64(job.total-job.left) * 100 / float64(job.total)
	}
	if admin {
		v.StopURL = v.URL + "/stop"
	}
	return v
}

// fileTranslateStart gives a file to the model.
func (s *Server) fileTranslateStart(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	file := r.FormValue("file")
	back := projectURL(p.Slug, db.Filter{Lang: lang, File: file}, 1)
	refuse := func(msg string) {
		s.setFlash(w, "err", msg)
		http.Redirect(w, r, back, http.StatusSeeOther)
	}
	if s.llm == nil {
		refuse("Модель на этом сервере не подключена — см. README, раздел «Подсказки модели».")
		return
	}
	if file == "" {
		refuse("Сначала выберите файл.")
		return
	}
	if job := s.fileJobFor(p.ID, lang); job != nil {
		job.mu.Lock()
		running, busyWith := job.state == jobRunning, job.file
		job.mu.Unlock()
		if running {
			refuse("Модель уже переводит " + busyWith + ". Дождитесь конца или остановите её.")
			return
		}
	}
	if s.runJobActive(p.ID, lang) {
		refuse("Для этого языка уже идёт перевод проекта целиком. Дождитесь конца или остановите его.")
		return
	}
	run, err := s.newFileRun(p, lang, file)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	switch {
	case len(run.lines) == 0:
		refuse("В проекте нет файла " + file + ".")
		return
	case len(run.pending) == 0:
		refuse("В файле " + file + " нет строк без перевода (" + lang + ").")
		return
	}
	if s.backupKeep > 0 {
		// hundreds of translations are about to be written: keep a way back
		s.backupIfOlder(backupBeforeBulk)
	}

	u := s.currentUser(r)
	ctx, cancel := context.WithCancel(context.Background())
	job := &fileJob{
		project: p.ID, lang: lang, file: file, by: u.Username, userID: u.ID,
		cancel: cancel, ended: make(chan struct{}),
		state: jobRunning, total: len(run.pending), left: len(run.pending),
	}
	s.jobsMu.Lock()
	if old := s.fileJobs[jobKey{p.ID, lang}]; old != nil {
		old.mu.Lock()
		running := old.state == jobRunning
		old.mu.Unlock()
		if running { // started by someone else a moment ago
			s.jobsMu.Unlock()
			cancel()
			refuse("Модель уже переводит " + old.file + ".")
			return
		}
	}
	if rj := s.runJobs[jobKey{p.ID, lang}]; rj != nil {
		rj.mu.Lock()
		running := rj.status == db.RunStatusRunning
		rj.mu.Unlock()
		if running {
			s.jobsMu.Unlock()
			cancel()
			refuse("Для этого языка уже идёт перевод проекта целиком.")
			return
		}
	}
	s.fileJobs[jobKey{p.ID, lang}] = job
	s.jobsMu.Unlock()
	log.Printf("translate %s (%s): started by %s, %d lines", file, lang, u.Username, job.total)
	s.background("translate "+file, func() { s.runFileJob(ctx, job, run) })
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// fileTranslateStatus answers the project page's question of how the run is
// doing, with the "job" block the page swaps in. When the run is over the
// page is told to reload instead: its list and counts are stale by then.
func (s *Server) fileTranslateStatus(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	view := s.jobView(p, lang, s.isAdmin(s.currentUser(r)))
	if view == nil || !view.Running {
		if r.Header.Get("HX-Request") != "" {
			w.Header().Set("HX-Refresh", "true")
			return
		}
		http.Redirect(w, r, projectURL(p.Slug, db.Filter{Lang: lang}, 1), http.StatusSeeOther)
		return
	}
	var buf bytes.Buffer
	if err := s.tmpls["project"].ExecuteTemplate(&buf, "job", view); err != nil {
		log.Printf("render job: %v", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

// fileTranslateStop stops a run, or clears away the note about one that is
// over. What the run has translated stays.
func (s *Server) fileTranslateStop(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	back := projectURL(p.Slug, db.Filter{Lang: lang}, 1)
	if job := s.fileJobFor(p.ID, lang); job != nil {
		job.mu.Lock()
		running := job.state == jobRunning
		job.mu.Unlock()
		if running {
			job.cancel()
			select { // the request in flight is dropped at once; the run ends right after
			case <-job.ended:
			case <-time.After(5 * time.Second):
			}
			back = projectURL(p.Slug, db.Filter{Lang: lang, File: job.file}, 1)
		} else {
			s.jobsMu.Lock()
			if s.fileJobs[jobKey{p.ID, lang}] == job {
				delete(s.fileJobs, jobKey{p.ID, lang})
			}
			s.jobsMu.Unlock()
		}
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
