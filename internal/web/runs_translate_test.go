package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"locale/internal/db"
	"locale/internal/llm"
)

func makeDialogRPY(file string, count int) string {
	var b strings.Builder
	prefix := strings.TrimSuffix(file, ".rpy")
	for i := 1; i <= count; i++ {
		fmt.Fprintf(&b, "# game/%s:%d\ntranslate russian %s_%d:\n\n    # m \"Line %s-%d\"\n    m \"\"\n\n",
			file, i*10, prefix, i, prefix, i)
	}
	return b.String()
}

func waitProjectRun(t *testing.T, job *runJob) {
	t.Helper()
	select {
	case <-job.stop:
	case <-time.After(10 * time.Second):
		t.Fatal("project translation run did not finish in time")
	}
}

// EvalPromptTokens reduces the line budget when systemPrompt is large while
// leaving small-project file-runs untouched.
func TestFileRunBudgetAccountsForSystemPrompt(t *testing.T) {
	run := &fileRun{
		base:    llm.FileRequest{Lang: "russian", File: "script.rpy", GameNotes: "Все на «ты»."},
		pos:     map[int]int{},
		ids:     map[int]int64{},
		current: map[int]string{},
		tries:   map[int]int{},
	}
	for i := 0; i < 6; i++ {
		l := llm.FileLine{N: i + 1, Text: "Short line of dialogue."}
		run.pos[l.N] = i
		run.lines = append(run.lines, l)
		run.pending = append(run.pending, l.N)
	}
	// With default 60k budget and small GameNotes, the whole file fits normally.
	if req := run.request(3, fileContextTokens); req.Excerpt || len(req.Lines) != 6 {
		t.Errorf("small system prompt should keep whole file: excerpt=%v lines=%d", req.Excerpt, len(req.Lines))
	}
	// With a huge system prompt exceeding budget minus file cost, fileRun
	// switches to Excerpt mode so it stays within the model's context window.
	run.base.Rules = strings.Repeat("Длинное правило перевода. ", 400)
	if req := run.request(3, 5000); !req.Excerpt {
		t.Errorf("huge system prompt should trigger Excerpt mode")
	}
}

// End-to-end project translation over 3 game files + 1 engine file:
// stop mid-file 2 -> cursor_file == file 2 and cursor_seq > 0 -> resume
// finishes file 2 and file 3 on the same llm_runs row without touching engine
// files or re-translating file 1.
func TestProjectTranslateStopAndResume(t *testing.T) {
	model := newModelAPI(t)
	a := newApp(t, model.client())
	a.quick(2) // batch size 2 so b_ch2.rpy (4 lines) splits into 2 batches

	// Replace default strings with 3 game files + 1 engine file.
	a.post("/Game/files/delete", url.Values{"file": {"script.rpy"}})
	engineRPY := "# renpy/common/00library.rpy:5\ntranslate russian strings:\n\n    old \"Engine String\"\n    new \"\"\n"
	a.upload(a.client, "/Game/import", map[string]string{
		"a_ch1.rpy":  makeDialogRPY("a_ch1.rpy", 2),
		"b_ch2.rpy":  makeDialogRPY("b_ch2.rpy", 4),
		"c_ch3.rpy":  makeDialogRPY("c_ch3.rpy", 2),
		"common.rpy": engineRPY,
	})

	// Verify projectFileList returns only the 3 game files in script order.
	files, err := a.srv.projectFileList(1)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(files, ","); got != "a_ch1.rpy,b_ch2.rpy,c_ch3.rpy" {
		t.Fatalf("projectFileList: %q", got)
	}

	// Pause inside the 3rd API call (batch 2 of b_ch2.rpy) so we can send stop
	// deterministically after a_ch1.rpy and batch 1 of b_ch2.rpy have committed.
	enteredBatch2 := make(chan struct{})
	releaseBatch2 := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseBatch2) }) }
	t.Cleanup(unblock)

	var mu sync.Mutex
	seenFiles := map[string]int{}
	callNum := 0
	model.reply = func(_ int, asked []askedLine) (int, string) {
		mu.Lock()
		callNum++
		n := callNum
		for _, l := range asked {
			if strings.Contains(l.Text, "a_ch1-") {
				seenFiles["a_ch1.rpy"]++
			} else if strings.Contains(l.Text, "b_ch2-") {
				seenFiles["b_ch2.rpy"]++
			} else if strings.Contains(l.Text, "c_ch3-") {
				seenFiles["c_ch3.rpy"]++
			}
		}
		mu.Unlock()
		if n == 3 {
			close(enteredBatch2)
			<-releaseBatch2
		}
		return http.StatusOK, translated(asked...)
	}

	logged := watchLog(t)

	// Start project-wide translation.
	code, to, _ := a.fetch(a.client, "POST", "/Game/russian/translate?scope=project", nil)
	if code != http.StatusSeeOther || to != "/Game/russian" {
		t.Fatalf("start project translate: HTTP %d to %q", code, to)
	}

	// Wait until batch 2 of b_ch2.rpy is in flight, then inspect active UI and stop.
	select {
	case <-enteredBatch2:
	case <-time.After(10 * time.Second):
		t.Fatal("did not reach batch 2 of b_ch2.rpy")
	}

	// While running: polling returns project_job fragment, and single-file button is disabled.
	if frag := a.get("/Game/russian/translate?scope=project"); !strings.Contains(frag, `id="project-job"`) || !strings.Contains(frag, "b_ch2.rpy") {
		t.Errorf("polling fragment while running:\n%s", frag)
	}
	if page := a.get("/Game/russian"); !strings.Contains(page, `disabled title="Идёт перевод проекта целиком`) {
		t.Errorf("single-file button should be disabled while project-run is active")
	}
	// Starting a single-file run while project-run is active is refused.
	if flash := flashOf(a.post("/Game/russian/translate", url.Values{"file": {"c_ch3.rpy"}})); !strings.Contains(flash, "уже идёт перевод проекта") {
		t.Errorf("single-file translate during project-run: %q", flash)
	}

	// Stop the active project run.
	a.post("/Game/russian/translate/stop?scope=project", nil)
	unblock()

	latest, err := a.db.LatestRun(1, "russian", db.RunKindTranslate)
	if err != nil || latest == nil {
		t.Fatalf("LatestRun after stop: %+v, %v", latest, err)
	}
	if latest.Status != db.RunStatusPaused || latest.CursorFile != "b_ch2.rpy" || latest.CursorSeq <= 0 {
		t.Fatalf("after stop mid-file 2: status=%q cursor=%s:%d stats=%s", latest.Status, latest.CursorFile, latest.CursorSeq, latest.Stats)
	}

	// Project page shows paused state with Resume and Abandon controls.
	pausedPage := a.get("/Game/russian")
	for _, want := range []string{"Прервано: файл <code>b_ch2.rpy</code>, строка", "Продолжить перевод проекта", "Отменить"} {
		if !strings.Contains(pausedPage, want) {
			t.Errorf("paused project page lacks %q", want)
		}
	}

	// Resume on the same llm_runs row; remaining calls return immediately.
	code, to, _ = a.fetch(a.client, "POST", "/Game/russian/translate?scope=project&resume=1", nil)
	if code != http.StatusSeeOther || to != "/Game/russian" {
		t.Fatalf("resume project translate: HTTP %d to %q", code, to)
	}
	job := a.srv.runJobFor(1, "russian")
	if job == nil {
		t.Fatal("resumed runJob not registered")
	}
	waitProjectRun(t, job)

	after, err := a.db.LatestRun(1, "russian", db.RunKindTranslate)
	if err != nil || after == nil {
		t.Fatalf("LatestRun after resume: %+v, %v", after, err)
	}
	if after.ID != latest.ID || after.Status != db.RunStatusDone || after.FinishedAt == "" {
		t.Errorf("resumed run: id=%d (want %d) status=%q finished=%q", after.ID, latest.ID, after.Status, after.FinishedAt)
	}

	// All 8 game lines are translated (machine=1), engine line untouched, and
	// a_ch1.rpy was only translated once (2 lines, not re-asked on resume).
	if n, _ := a.db.MachineCount(1, "russian", ""); n != 8 {
		t.Errorf("machine translations written: %d, want 8", n)
	}
	if eng, _ := a.db.FileStrings(1, "russian", "renpy/common/00library.rpy"); len(eng) != 1 || eng[0].Text != "" {
		t.Errorf("engine file should not be translated by project run: %+v", eng)
	}
	mu.Lock()
	ch1Seen := seenFiles["a_ch1.rpy"]
	mu.Unlock()
	if ch1Seen != 2 {
		t.Errorf("a_ch1.rpy lines asked %d times, want 2 (no re-translation on resume)", ch1Seen)
	}

	// Verify audit trail contains start, stop, resume=1, finish.
	audit := strings.Join(auditLines(t, logged), "\n")
	for _, want := range []string{
		fmt.Sprintf(`audit: llm run start: ip=127.0.0.1 user="ann" kind=translate scope=project lang=russian run=%d`, latest.ID),
		fmt.Sprintf(`audit: llm run stop: ip=127.0.0.1 user="ann" kind=translate run=%d status=paused`, latest.ID),
		fmt.Sprintf(`audit: llm run start: ip=127.0.0.1 user="ann" kind=translate scope=project lang=russian run=%d resume=1`, latest.ID),
		fmt.Sprintf(`audit: llm run finish: ip=127.0.0.1 user="ann" kind=translate run=%d status=done strings=8`, latest.ID),
	} {
		if !strings.Contains(audit, want) {
			t.Errorf("audit log missing %q:\n%s", want, audit)
		}
	}
}

// Preflight checks (qa=2 errors, no untranslated game lines), abandon -> stopped
// cannot be resumed, API failure -> failed, and deleteProject cleanly cancels
// an active project-run without hanging.
func TestProjectTranslatePreflightAbandonFailAndDelete(t *testing.T) {
	model := newModelAPI(t)
	a := newApp(t, model.client())
	a.quick(5)

	// 1. Non-admin cannot start project translation.
	if code, _, _ := a.fetch(a.translator(), "POST", "/Game/russian/translate?scope=project", nil); code != http.StatusForbidden {
		t.Errorf("translator start project translate: HTTP %d, want 403", code)
	}

	// 2. Preflight refuses when qa=2 error exists and creates no llm_runs row.
	if err := a.db.SetTranslation(2, "russian", "Одиночный % сломает игру", "translated", 1, db.SourceEdit); err != nil {
		t.Fatal(err)
	}
	code, to, _ := a.fetch(a.client, "POST", "/Game/russian/translate?scope=project", nil)
	if code != http.StatusSeeOther || !strings.Contains(to, "status=errors") {
		t.Fatalf("preflight qa=2 redirect: HTTP %d to %q", code, to)
	}
	if latest, _ := a.db.LatestRun(1, "russian", db.RunKindTranslate); latest != nil {
		t.Errorf("preflight failure should not create a run: %+v", latest)
	}
	// Fix the error and clear translation so line 2 is untranslated again.
	if err := a.db.SetTranslation(2, "russian", "", "untranslated", 1, db.SourceEdit); err != nil {
		t.Fatal(err)
	}

	// 3. Paused run abandoned -> stopped -> resume refused; MarkOrphanedRuns turns running -> paused.
	runID, err := a.db.CreateRun(db.LLMRun{
		ProjectID: 1, Language: "russian", Kind: db.RunKindTranslate,
		Scope: db.RunScopeProject, Status: db.RunStatusRunning, CursorFile: "script.rpy", CursorSeq: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := a.db.MarkOrphanedRuns(); err != nil || n != 1 {
		t.Fatalf("MarkOrphanedRuns: n=%d err=%v", n, err)
	}
	a.post("/Game/russian/translate/abandon?scope=project", nil)
	stopped, _ := a.db.GetRun(runID)
	if stopped.Status != db.RunStatusStopped || stopped.Note != "прервано пользователем" {
		t.Fatalf("after abandon: %+v", stopped)
	}
	// Stopped run must NOT be resumed.
	if flash := flashOf(a.post("/Game/russian/translate?scope=project&resume=1", nil)); !strings.Contains(flash, "Нет приостановленного") {
		t.Errorf("resuming stopped run: %q", flash)
	}
	if still, _ := a.db.GetRun(runID); still.Status != db.RunStatusStopped {
		t.Errorf("stopped run status mutated: %+v", still)
	}

	// 4. Non-transient API failure transitions the run to failed with note.
	model.mu.Lock()
	model.reply = func(int, []askedLine) (int, string) {
		return 401, `{"error":{"message":"invalid api key"}}`
	}
	model.mu.Unlock()
	a.post("/Game/russian/translate?scope=project", nil)
	job := a.srv.runJobFor(1, "russian")
	if job == nil {
		t.Fatal("failed runJob not found")
	}
	waitProjectRun(t, job)
	failed, _ := a.db.LatestRun(1, "russian", db.RunKindTranslate)
	if failed == nil || failed.ID == runID || failed.Status != db.RunStatusFailed || !strings.Contains(failed.Note, "API не принял ключ") {
		t.Errorf("failed run: %+v", failed)
	}

	// 5. deleteProject while a project-run is active cancels cleanly without hanging.
	started := make(chan struct{})
	releaseDel := make(chan struct{})
	var delOnce sync.Once
	unblockDel := func() { delOnce.Do(func() { close(releaseDel) }) }
	t.Cleanup(unblockDel)
	model.mu.Lock()
	model.reply = func(int, []askedLine) (int, string) {
		close(started)
		<-releaseDel
		return 200, answer("stop", `{"lines":[]}`)
	}
	model.mu.Unlock()
	a.post("/Game/russian/translate?scope=project", nil)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("project run did not enter model call")
	}
	doneDel := make(chan struct{})
	go func() {
		a.post("/Game/delete", url.Values{"name": {"Game"}})
		close(doneDel)
	}()
	select {
	case <-doneDel:
		unblockDel()
	case <-time.After(5 * time.Second):
		unblockDel()
		t.Fatal("deleteProject hung while project-run was active")
	}
	if _, err := a.db.ProjectBySlug("Game"); err == nil {
		t.Errorf("project was not deleted")
	}
}
