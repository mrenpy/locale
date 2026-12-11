package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"locale/internal/db"
	"locale/internal/llm"
)

// Server.Close cancels active runJobs independently of fileJobs and waits for
// their background goroutines; starting a new Server pauses any llm_runs left
// in "running".
func TestRunJobsCloseAndOrphanedRecovery(t *testing.T) {
	a := newApp(t, nil)

	// Register a runJob alongside an unrelated fileJob on the same (project, lang)
	// key to verify the two maps are independent.
	runID, err := a.db.CreateRun(db.LLMRun{
		ProjectID: 1,
		Language:  "russian",
		Kind:      db.RunKindTranslate,
		Status:    db.RunStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	rctx, rcancel := context.WithCancel(context.Background())
	rjob := &runJob{
		run:    &db.LLMRun{ID: runID, ProjectID: 1, Language: "russian", Kind: db.RunKindTranslate},
		cancel: rcancel,
		stop:   make(chan struct{}),
		status: db.RunStatusRunning,
	}
	fctx, fcancel := context.WithCancel(context.Background())
	fjob := &fileJob{project: 1, lang: "russian", file: "script.rpy", cancel: fcancel, ended: make(chan struct{}), state: jobRunning}

	key := jobKey{1, "russian"}
	a.srv.jobsMu.Lock()
	a.srv.fileJobs[key] = fjob
	a.srv.runJobs[key] = rjob
	a.srv.jobsMu.Unlock()

	a.srv.background("test-run", func() {
		<-rctx.Done()
		close(rjob.stop)
	})
	a.srv.background("test-file", func() {
		<-fctx.Done()
		close(fjob.ended)
	})

	a.srv.Close()
	select {
	case <-rjob.stop:
	default:
		t.Errorf("Server.Close did not cancel and wait for runJob")
	}
	select {
	case <-fjob.ended:
	default:
		t.Errorf("Server.Close did not cancel and wait for fileJob")
	}

	// Simulate server restart: web.New must call MarkOrphanedRuns and move the
	// interrupted "running" row to "paused".
	srv2, err := New(a.db, a.srv.dataDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv2.Close()

	got, err := a.db.GetRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != db.RunStatusPaused {
		t.Errorf("interrupted run status after restart: %q, want %q", got.Status, db.RunStatusPaused)
	}
}

// The LLM run audit helpers format start, stop and finish lines to match the
// repository's audit log contract.
func TestAuditRunEvents(t *testing.T) {
	a := newApp(t, nil)
	logged := watchLog(t)

	req := httptest.NewRequest(http.MethodPost, "/Game/russian/runs", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	u, err := a.db.UserByName("ann")
	if err != nil {
		t.Fatal(err)
	}
	req = req.WithContext(context.WithValue(req.Context(), ctxUser, u))

	a.srv.auditRunStart(req, db.RunKindTranslate, db.RunScopeProject, "russian", 7)
	a.srv.auditRunStop(req, db.RunKindTranslate, 7, db.RunStatusStopped)
	a.srv.auditRunFinish("127.0.0.1", "ann", db.RunKindReviewA, 8, db.RunStatusDone, 42)

	got := auditLines(t, logged)
	want := []string{
		`audit: llm run start: ip=127.0.0.1 user="ann" kind=translate scope=project lang=russian run=7`,
		`audit: llm run stop: ip=127.0.0.1 user="ann" kind=translate run=7 status=stopped`,
		`audit: llm run finish: ip=127.0.0.1 user="ann" kind=review_a run=8 status=done strings=42`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("audit lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Context page renders and saves speech_style (clipped to maxCharacterSpeechStyle)
// and passes it into LLM prompts.
func TestContextSpeechStyle(t *testing.T) {
	var asked map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &asked)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"{\"variants\":[{\"text\":\"Эй…\",\"note\":\"\"}]}"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":10}}`)
	}))
	defer api.Close()

	a := newApp(t, llm.New("", "", option.WithBaseURL(api.URL), option.WithAPIKey("test-key"), option.WithMaxRetries(0)))
	lacks(t, "context page", a.get("/Game/context"), "Манера речи", `name="speech_style"`, `maxlength="200"`)

	a.post("/Game/context", url.Values{
		"about":        {"Все на «ты»."},
		"code":         {"m", "s"},
		"name":         {"Мэри", "Сильви"},
		"note":         {"главная героиня", "подруга детства"},
		"speech_style": {strings.Repeat("а", 250), "живо, на «ты»"},
	})
	chars, err := a.db.Characters(1)
	if err != nil {
		t.Fatal(err)
	}
	if utf8.RuneCountInString(chars["m"].SpeechStyle) != maxCharacterSpeechStyle {
		t.Errorf("m speech_style length: %d, want %d", utf8.RuneCountInString(chars["m"].SpeechStyle), maxCharacterSpeechStyle)
	}
	if chars["s"].SpeechStyle != "живо, на «ты»" {
		t.Errorf("s speech_style: %q", chars["s"].SpeechStyle)
	}
	lacks(t, "context page after save", a.get("/Game/context"), `name="speech_style" value="живо, на «ты»"`)

	a.post("/Game/russian/2/suggest", url.Values{"text": {""}})
	system := asked["system"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(system, "s — Сильви. подруга детства. speech_style: живо, на «ты»\n") {
		t.Errorf("system prompt missing speech_style:\n%s", system)
	}
}
