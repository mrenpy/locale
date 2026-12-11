package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"locale/internal/db"
	"locale/internal/llm"
)

// modelAPI stands in for an OpenAI-compatible service translating batches of
// lines. It records what it is asked and answers as reply says; without
// reply it "translates" every line asked for by putting RU: before it.
type modelAPI struct {
	t     *testing.T
	srv   *httptest.Server
	reply func(call int, asked []askedLine) (status int, body string)

	mu      sync.Mutex
	systems []string
	users   []string
}

type askedLine struct {
	N    int    `json:"n"`
	Text string `json:"text"`
}

func newModelAPI(t *testing.T) *modelAPI {
	m := &modelAPI{t: t}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string }
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &req); err != nil || len(req.Messages) != 2 {
			t.Errorf("unexpected request to the model: %s", raw)
		}
		user := req.Messages[1].Content
		_, rows, _ := strings.Cut(user, "<translate>\n")
		rows, _, _ = strings.Cut(rows, "</translate>")
		var asked []askedLine
		for _, row := range strings.Split(strings.TrimSpace(rows), "\n") {
			var l askedLine
			if err := json.Unmarshal([]byte(row), &l); err != nil {
				t.Errorf("a row of the batch is not JSON: %q", row)
			}
			asked = append(asked, l)
		}
		m.mu.Lock()
		call := len(m.users)
		m.systems, m.users = append(m.systems, req.Messages[0].Content), append(m.users, user)
		reply := m.reply
		m.mu.Unlock()

		status, body := http.StatusOK, translated(asked...)
		if reply != nil {
			status, body = reply(call, asked)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *modelAPI) client() llm.Suggester { return llm.NewOpenAICompatible(m.srv.URL, "", "m") }

func (m *modelAPI) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.users)
}

func (m *modelAPI) user(i int) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i >= len(m.users) {
		m.t.Fatalf("the model was asked %d times, not %d", len(m.users), i+1)
	}
	return m.users[i]
}

// answer is a chat completion with the given text.
func answer(finish, content string) string {
	b, _ := json.Marshal(map[string]any{
		"model":   "m",
		"choices": []map[string]any{{"finish_reason": finish, "message": map[string]any{"content": content}}},
	})
	return string(b)
}

// translated is the answer of a model that did the lines asked of it.
func translated(lines ...askedLine) string {
	type line struct {
		N    int    `json:"n"`
		Text string `json:"text"`
	}
	out := make([]line, len(lines))
	for i, l := range lines {
		out[i] = line{l.N, "RU:" + l.Text}
	}
	b, _ := json.Marshal(map[string]any{"lines": out})
	return answer("stop", string(b))
}

// translateFile starts a run and waits for its end. It returns the run.
func (a *app) translateFile(file string) *fileJob {
	a.t.Helper()
	code, to, _ := a.fetch(a.client, "POST", "/Game/russian/translate", url.Values{"file": {file}})
	if code != http.StatusSeeOther || to != "/Game/russian?file="+url.QueryEscape(file) {
		a.t.Fatalf("start: HTTP %d to %q", code, to)
	}
	job := a.srv.fileJobFor(1, "russian")
	if job == nil {
		a.t.Fatalf("no run was started: %q", flashOf(a.get(to)))
	}
	select {
	case <-job.ended:
	case <-time.After(20 * time.Second):
		a.t.Fatal("the run did not end")
	}
	return job
}

// quick makes a run neither pause between requests nor wait long for a busy service.
func (a *app) quick(batch int) {
	a.srv.jobPause = 0
	a.srv.jobWaits = []time.Duration{time.Millisecond, time.Millisecond}
	a.srv.batchLines = batch
}

func (a *app) text(stringID int64) string {
	a.t.Helper()
	tr, err := a.db.TranslationFor(stringID, "russian")
	if err != nil {
		a.t.Fatal(err)
	}
	return tr.Text
}

func TestTranslateFile(t *testing.T) {
	model := newModelAPI(t)
	a := newApp(t, model.client())
	a.quick(1)
	a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": endingTL})
	a.db.SetProjectNotes(1, "Все на «ты».")
	a.db.SaveCharacters(1, []db.Character{{Code: "m", Name: "Мэри"}})
	a.db.SaveGlossary(1, "russian", []db.Term{{Term: "class", Translation: "занятия"}, {Term: "Mary"}})

	// each file with something to translate has its own form under "⋯"; a
	// file with nothing left says so instead
	page := a.get("/Game/russian?file=script.rpy")
	for _, want := range []string{
		`action="/Game/russian/translate"`,
		`<input type="hidden" name="file" value="script.rpy">`,
		`<input type="hidden" name="file" value="ending.rpy">`,
		"без перевода: 2", "без перевода: 1",
		"openai-compatible at 127.0.0.1",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("project page lacks %s", want)
		}
	}
	if strings.Contains(page, `id="job"`) || strings.Contains(page, "status=machine") {
		t.Errorf("a run, or its tab, is shown before there was one")
	}

	job := a.translateFile("script.rpy")
	if job.state != jobDone || job.total != 2 || job.written != 2 || job.skipped != 0 || job.left != 0 {
		t.Fatalf("run: %+v", job)
	}
	// the two lines without a translation got one; nothing else was touched
	for id, want := range map[int64]string{
		1: "Привет! Как прошли занятия?", 2: "RU:Hey... {i}Umm{/i}...", 3: "RU:Silence.",
		4: "Пока.", 5: "",
	} {
		if got := a.text(id); got != want {
			t.Errorf("string %d: %q, want %q", id, got, want)
		}
	}
	if tr, _ := a.db.TranslationFor(2, "russian"); !tr.Machine || tr.Status != "translated" {
		t.Errorf("the model's translation: %+v", tr)
	}

	// what the model was shown: the project's context, and the whole file every time
	if model.calls() != 2 {
		t.Fatalf("requests: %d", model.calls())
	}
	system := model.systems[0]
	for _, want := range []string{"Все на «ты».", "m — Мэри", "class — занятия", `"russian"`} {
		if !strings.Contains(system, want) {
			t.Errorf("system message lacks %q", want)
		}
	}
	if strings.Contains(system, "Mary —") || model.systems[1] != system {
		t.Errorf("system message: a term without a translation, or not the same for both requests")
	}
	first, second := model.user(0), model.user(1)
	file, task, _ := strings.Cut(first, "\n\nNow translate these lines:")
	for _, want := range []string{
		"The file is script.rpy. All of it:",
		`{"n":1,"who":"s","text":"Hi there! How was class?","tr":"Привет! Как прошли занятия?"}`,
		`{"n":2,"who":"Мэри (m)","text":"Hey... {i}Umm{/i}..."}`,
		`{"n":3,"text":"Silence."}`,
	} {
		if !strings.Contains(file, want) {
			t.Errorf("the file as shown lacks %s:\n%s", want, file)
		}
	}
	if strings.Contains(first, "Goodbye") {
		t.Errorf("another file's lines were shown")
	}
	if !strings.Contains(task, `"n":2`) || strings.Contains(task, `"n":3`) {
		t.Errorf("first batch:\n%s", task)
	}
	// the second request starts as the first did, then says what is done
	if !strings.HasPrefix(second, file+"\n\nYou have already translated these lines of it:\n<translated>\n"+`{"n":2,"tr":"RU:Hey... {i}Umm{/i}..."}`) {
		t.Errorf("second request does not continue the first:\n%s", second)
	}
	if _, task, _ := strings.Cut(second, "Now translate these lines:"); !strings.Contains(task, `"n":3`) || strings.Contains(task, `"n":2`) {
		t.Errorf("second batch:\n%s", task)
	}

	// the project page: the run, and a tab for what nobody has checked
	page = a.get("/Game/russian?file=script.rpy")
	for _, want := range []string{
		"Модель перевела <b>script.rpy</b>", "2 из 2",
		`href="/Game/russian?file=script.rpy&amp;status=machine"`,
		"От модели", "Скрыть",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("project page after the run lacks %q", want)
		}
	}
	if strings.Contains(page, "hx-trigger=\"every") {
		t.Errorf("the page of a finished run keeps asking about it")
	}
	list := a.get("/Game/russian?status=machine")
	if !strings.Contains(list, "RU:Silence.") || strings.Contains(list, "Как прошли занятия") || !strings.Contains(list, "ещё никто не проверил") {
		t.Errorf("the list of the model's translations")
	}
	editor := a.get("/Game/russian/2?status=machine")
	for _, want := range []string{"перевод модели", " · модель</dd>", `href="/Game/russian/3?status=machine"`} {
		if !strings.Contains(editor, want) {
			t.Errorf("editor of a model's translation lacks %q", want)
		}
	}

	// saved as it is, the translation becomes the person's; the history tells both
	editor = a.post("/Game/russian/2/save?status=machine", url.Values{"text": {"RU:Hey... {i}Umm{/i}..."}, "action": {"save"}})
	if tr, _ := a.db.TranslationFor(2, "russian"); tr.Machine || tr.Text != "RU:Hey... {i}Umm{/i}..." {
		t.Errorf("after a person saved it: %+v", tr)
	}
	if strings.Contains(editor, "перевод модели") {
		t.Errorf("the editor still calls it the model's")
	}
	a.post("/Game/russian/2/save", url.Values{"text": {"Эй… {i}Эмм{/i}…"}, "action": {"save"}})
	if editor = a.get("/Game/russian/2"); !strings.Contains(editor, "модель · запустил ann") {
		t.Errorf("the history does not say which version was the model's")
	}
	if n, _ := a.db.MachineCount(1, "russian", ""); n != 1 {
		t.Errorf("the model's translations left: %d", n)
	}

	// there is nothing more to do in this file; the note about the run can be cleared
	if msg := flashOf(a.post("/Game/russian/translate", url.Values{"file": {"script.rpy"}})); !strings.Contains(msg, "нет строк без перевода") {
		t.Errorf("a second run: %q", msg)
	}
	for file, want := range map[string]string{"": "Сначала выберите файл", "nope.rpy": "нет файла nope.rpy"} {
		if msg := flashOf(a.post("/Game/russian/translate", url.Values{"file": {file}})); !strings.Contains(msg, want) {
			t.Errorf("file %q: %q", file, msg)
		}
	}
	if model.calls() != 2 {
		t.Errorf("the model was asked again: %d requests", model.calls())
	}
	a.post("/Game/russian/translate/stop", nil)
	if page := a.get("/Game/russian"); strings.Contains(page, `id="job"`) {
		t.Errorf("the run is still shown after it was cleared")
	}

	// translators neither see the form nor can start or stop a run
	bob := a.translator()
	if _, _, page := a.fetch(bob, "GET", "/Game/russian", nil); strings.Contains(page, "/translate") {
		t.Errorf("a translator is shown the form")
	}
	for _, path := range []string{"/Game/russian/translate", "/Game/russian/translate/stop"} {
		if code, _, _ := a.fetch(bob, "POST", path, url.Values{"file": {"ending.rpy"}}); code != http.StatusForbidden {
			t.Errorf("a translator posting to %s: HTTP %d", path, code)
		}
	}
	if a.srv.fileJobFor(1, "russian") != nil || a.text(5) != "" {
		t.Errorf("a translator started a run")
	}
}

func TestTranslateFileWatchedAndStopped(t *testing.T) {
	model := newModelAPI(t)
	release := make(chan struct{})
	model.reply = func(call int, asked []askedLine) (int, string) {
		<-release // the model takes its time
		return http.StatusOK, translated(asked...)
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	a := newApp(t, model.client())
	a.quick(1)

	code, to, _ := a.fetch(a.client, "POST", "/Game/russian/translate", url.Values{"file": {"script.rpy"}})
	if code != http.StatusSeeOther {
		t.Fatalf("start: HTTP %d", code)
	}
	// while it runs, the page shows it and keeps asking how it is doing
	page := a.get(to)
	for _, want := range []string{
		"Модель переводит <b>script.rpy</b>", "0 из 2", "Остановить",
		`hx-get="/Game/russian/translate" hx-trigger="every 3s"`,
		"Сейчас модель переводит script.rpy",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page of a running run lacks %q", want)
		}
	}
	block := a.get("/Game/russian/translate")
	if !strings.HasPrefix(strings.TrimSpace(block), `<section id="job"`) || strings.Contains(block, "<html") {
		t.Errorf("the status is not the block alone:\n%s", block)
	}
	// a translator of the project sees it too, without the button
	bob := a.translator()
	if _, _, block := a.fetch(bob, "GET", "/Game/russian/translate", nil); !strings.Contains(block, "Модель переводит") || strings.Contains(block, "Остановить") {
		t.Errorf("status for a translator:\n%s", block)
	}
	// one run at a time
	if msg := flashOf(a.post("/Game/russian/translate", url.Values{"file": {"script.rpy"}})); !strings.Contains(msg, "уже переводит script.rpy") {
		t.Errorf("a second run while the first goes on: %q", msg)
	}

	// stopping drops the request in flight; nothing was written
	job := a.srv.fileJobFor(1, "russian")
	started := time.Now()
	code, to, _ = a.fetch(a.client, "POST", "/Game/russian/translate/stop", nil)
	if code != http.StatusSeeOther || time.Since(started) > 3*time.Second {
		t.Errorf("stop: HTTP %d after %v", code, time.Since(started))
	}
	if job.state != jobStopped || job.written != 0 || job.left != 2 {
		t.Errorf("stopped run: state=%s written=%d left=%d", job.state, job.written, job.left)
	}
	page = a.get(to)
	if !strings.Contains(page, "моделью остановлен") || strings.Contains(page, "hx-trigger=\"every") || a.text(2) != "" {
		t.Errorf("page after the stop")
	}
	// a page that was open all along is told to reload
	req, _ := http.NewRequest("GET", a.url+"/Game/russian/translate", nil)
	req.Header.Set("HX-Request", "true")
	resp, err := a.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("HX-Refresh") != "true" {
		t.Errorf("a finished run does not make the open page reload")
	}

	// started again, it goes on with what is left
	close(release)
	if job := a.translateFile("script.rpy"); job.state != jobDone || job.written != 2 {
		t.Errorf("second run: state=%s written=%d", job.state, job.written)
	}

	// a file deleted from under a run stops it
	release2 := make(chan struct{})
	defer close(release2)
	model.mu.Lock()
	model.reply = func(int, []askedLine) (int, string) { <-release2; return http.StatusOK, answer("stop", "{}") }
	model.mu.Unlock()
	a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": endingTL})
	a.post("/Game/russian/translate", url.Values{"file": {"ending.rpy"}})
	job = a.srv.fileJobFor(1, "russian")
	if job == nil || job.file != "ending.rpy" {
		t.Fatalf("no run over ending.rpy")
	}
	a.post("/Game/files/delete", url.Values{"file": {"ending.rpy"}})
	select {
	case <-job.ended:
	case <-time.After(5 * time.Second):
		t.Error("the run went on after its file was deleted")
	}
	if a.srv.fileJobFor(1, "russian") != nil {
		t.Errorf("the run over a deleted file is still shown")
	}
}

func TestTranslateFileTroubles(t *testing.T) {
	limit := func(int, []askedLine) (int, string) { return 429, `{"error":{"message":"slow down"}}` }

	for name, c := range map[string]struct {
		batch   int
		context int
		reply   func(call int, asked []askedLine) (int, string)
		state   string
		written int
		skipped int
		left    int
		note    string
		check   func(t *testing.T, model *modelAPI)
	}{
		// the service is busy twice, then answers: the run waits and goes on
		"busy for a while": {
			batch: 5,
			reply: func(call int, asked []askedLine) (int, string) {
				if call < 2 {
					return limit(call, asked)
				}
				return 200, translated(asked...)
			},
			state: jobDone, written: 2,
		},
		// busy for good: the run gives up, to be started again later
		"busy for good": {
			batch: 5, reply: limit,
			state: jobFailed, left: 2, note: "Превышен лимит запросов к API. Запустите перевод ещё раз позже",
		},
		// a wrong key is not worth a second try
		"bad key": {
			batch: 5,
			reply: func(int, []askedLine) (int, string) { return 401, `{"error":{"message":"bad key"}}` },
			state: jobFailed, left: 2, note: "API не принял ключ",
			check: func(t *testing.T, model *modelAPI) {
				if model.calls() != 1 {
					t.Errorf("requests: %d", model.calls())
				}
			},
		},
		// the model leaves a line out: it is asked for once more, then given up on
		"a line left out": {
			batch: 5,
			reply: func(call int, asked []askedLine) (int, string) {
				var did []askedLine
				for _, l := range asked {
					if l.N != 3 {
						did = append(did, l)
					}
				}
				if len(did) == 0 {
					return 200, answer("stop", `{"lines":[]}`)
				}
				return 200, translated(did...)
			},
			state: jobDone, written: 1, skipped: 1,
			check: func(t *testing.T, model *modelAPI) {
				if model.calls() != 2 || !strings.Contains(model.user(1), `<translate>`+"\n"+`{"n":3,`) {
					t.Errorf("the line left out was not asked for again: %d requests", model.calls())
				}
			},
		},
		// an answer that is not one: the batch is halved to find the line at fault
		"one line refused": {
			batch: 5,
			reply: func(call int, asked []askedLine) (int, string) {
				for _, l := range asked {
					if l.N == 2 {
						return 200, answer("stop", "I'd rather not translate that.")
					}
				}
				return 200, translated(asked...)
			},
			state: jobDone, written: 1, skipped: 1,
			check: func(t *testing.T, model *modelAPI) {
				if model.calls() != 3 { // both lines, line 2 alone, line 3 alone
					t.Errorf("requests: %d", model.calls())
				}
			},
		},
		// the answer is cut off after the first line: the model gets less to do at a time
		"cut off": {
			batch: 5,
			reply: func(call int, asked []askedLine) (int, string) {
				full := translated(asked[:1]...)
				var body struct {
					Choices []struct{ Message struct{ Content string } }
				}
				json.Unmarshal([]byte(full), &body)
				return 200, answer("length", strings.TrimSuffix(body.Choices[0].Message.Content, "]}")+`,{"n":99,"te`)
			},
			state: jobDone, written: 2,
		},
		// the model's window is smaller than assumed: it is shown less of the file
		"window too small": {
			batch: 5, context: 4000,
			reply: func(call int, asked []askedLine) (int, string) {
				if call == 0 {
					return 400, `{"error":{"message":"maximum context length is 2048 tokens"}}`
				}
				return 200, translated(asked...)
			},
			state: jobDone, written: 2,
		},
		"window far too small": {
			batch: 5, context: 4000,
			reply: func(int, []askedLine) (int, string) {
				return 400, `{"error":{"message":"maximum context length is 512 tokens"}}`
			},
			state: jobFailed, left: 2, note: "не помещается в окно модели",
		},
		// a file that does not fit is shown in part, with the run's own work in place
		"an excerpt": {
			batch: 1, context: 50,
			state: jobDone, written: 2,
			check: func(t *testing.T, model *modelAPI) {
				first, second := model.user(0), model.user(1)
				if !strings.Contains(first, "too long to show whole") || strings.Contains(first, "<translated>") {
					t.Errorf("first request is not an excerpt:\n%s", first)
				}
				if !strings.Contains(second, `{"n":2,"who":"m","text":"Hey... {i}Umm{/i}...","tr":"RU:Hey... {i}Umm{/i}..."}`) {
					t.Errorf("the excerpt lacks what the run has translated:\n%s", second)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			model := newModelAPI(t)
			model.reply = c.reply
			a := newApp(t, model.client())
			a.quick(c.batch)
			if c.context > 0 {
				a.srv.contextTokens = c.context
			}
			job := a.translateFile("script.rpy")
			if job.state != c.state || job.written != c.written || job.skipped != c.skipped || job.left != c.left {
				t.Errorf("state=%s written=%d skipped=%d left=%d note=%q", job.state, job.written, job.skipped, job.left, job.note)
			}
			if !strings.Contains(job.note, c.note) {
				t.Errorf("note: %q, want %q", job.note, c.note)
			}
			if c.check != nil {
				c.check(t, model)
			}
			// what the page says about it
			page := a.get("/Game/russian")
			want := map[string]string{jobDone: "Модель перевела", jobFailed: "моделью прерван"}[c.state]
			if !strings.Contains(page, want) || (c.note != "" && !strings.Contains(page, c.note)) {
				t.Errorf("page lacks %q or the note", want)
			}
			if n, _ := a.db.MachineCount(1, "russian", ""); n != c.written {
				t.Errorf("translations stored: %d", n)
			}
		})
	}
}

// A model that never gives a translation is not asked about every line of a file.
func TestTranslateFileGivesUpOnADumbModel(t *testing.T) {
	model := newModelAPI(t)
	model.reply = func(int, []askedLine) (int, string) { return 200, answer("stop", "Sure! Here is a poem instead.") }
	a := newApp(t, model.client())
	a.quick(30)
	var long strings.Builder
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&long, "# game/long.rpy:%d\ntranslate russian long_%d:\n\n    # \"Line %d.\"\n    \"\"\n\n", i+1, i, i)
	}
	a.upload(a.client, "/Game/import", map[string]string{"long.rpy": long.String()})

	job := a.translateFile("long.rpy")
	if job.state != jobFailed || !strings.Contains(job.note, "много раз подряд") || job.written != 0 {
		t.Errorf("state=%s written=%d note=%q", job.state, job.written, job.note)
	}
	if model.calls() != fileBarrenLimit {
		t.Errorf("requests: %d", model.calls())
	}
}

func TestFileRunRequests(t *testing.T) {
	// ten lines of the same cost; the fourth and the last are translated
	run := &fileRun{pos: map[int]int{}, ids: map[int]int64{}, current: map[int]string{}, tries: map[int]int{}}
	for i := 0; i < 10; i++ {
		l := llm.FileLine{N: 101 + i, Text: "0123456789012345678901234567890123456"} // 36/3 + 12 = 24
		if i == 3 || i == 9 {
			l.Translation = "x"
		} else {
			run.pending = append(run.pending, l.N)
		}
		run.pos[l.N] = i
		run.lines = append(run.lines, l)
	}
	cost := lineCost(run.lines[0].Text, "", "")
	if cost != 24 {
		t.Fatalf("cost of a line: %d", cost)
	}
	numbers := func(lines []llm.FileLine) string {
		var out []string
		for _, l := range lines {
			out = append(out, fmt.Sprint(l.N-100))
		}
		return strings.Join(out, ",")
	}

	// room for everything: the whole file, the batch from the head of the queue
	req := run.request(3, 10*cost+10)
	if req.Excerpt || numbers(req.Lines) != "1,2,3,4,5,6,7,8,9,10" || fmt.Sprint(req.Batch) != "[101 102 103]" || len(req.Done) != 0 {
		t.Errorf("whole file: excerpt=%v lines=%s batch=%v", req.Excerpt, numbers(req.Lines), req.Batch)
	}

	// what the run has done goes along while there is room, the latest always
	run.settle(req, []llm.Translated{{N: 101, Text: "a"}, {N: 102, Text: "b"}, {N: 103, Text: "c"}})
	req = run.request(2, 10*cost+10)
	run.settle(req, []llm.Translated{{N: 105, Text: "d"}, {N: 106, Text: "e"}})
	if fmt.Sprint(req.Batch) != "[105 106]" || fmt.Sprint(run.pending) != "[107 108 109]" {
		t.Errorf("queue: batch=%v pending=%v", req.Batch, run.pending)
	}
	if req = run.request(2, 10*cost+200); len(req.Done) != 2 || req.Excerpt {
		t.Errorf("with room: %d batches of earlier work", len(req.Done))
	}
	if req = run.request(2, 10*cost+10); len(req.Done) != 1 || req.Done[0][0].N != 105 {
		t.Errorf("without room: %+v", req.Done)
	}

	// no room for the file: the batch and what is around it, more of what comes before
	req = run.request(2, 6*cost)
	if !req.Excerpt || numbers(req.Lines) != "4,5,6,7,8,9" || fmt.Sprint(req.Batch) != "[107 108]" || len(req.Done) != 0 {
		t.Errorf("excerpt: lines=%s batch=%v done=%d", numbers(req.Lines), req.Batch, len(req.Done))
	}
	// the run's own translations are in place in it
	if req.Lines[1].Translation != "d" || req.Lines[0].Translation != "x" {
		t.Errorf("excerpt lacks translations: %+v", req.Lines[:2])
	}
	// room for less than the batch spans: the batch is cut to fit
	if req = run.request(3, 2*cost); fmt.Sprint(req.Batch) != "[107 108]" || numbers(req.Lines) != "7,8" {
		t.Errorf("tight: lines=%s batch=%v", numbers(req.Lines), req.Batch)
	}
	if req = run.request(3, 1); fmt.Sprint(req.Batch) != "[107]" || numbers(req.Lines) != "7" {
		t.Errorf("no room at all: lines=%s batch=%v", numbers(req.Lines), req.Batch)
	}

	// a line left out comes back to the head of the queue once, then is dropped
	req = run.request(2, 10*cost)
	if skipped := run.settle(req, []llm.Translated{{N: 108, Text: "f"}}); skipped != 0 || fmt.Sprint(run.pending) != "[107 109]" {
		t.Errorf("left out once: skipped=%d pending=%v", skipped, run.pending)
	}
	req = run.request(2, 10*cost)
	if skipped := run.settle(req, []llm.Translated{{N: 109, Text: "g"}}); skipped != 1 || len(run.pending) != 0 {
		t.Errorf("left out twice: skipped=%d pending=%v", skipped, run.pending)
	}
}

// When accumulated Done batches overflow the token budget, old batches are
// dropped in a chunk (at least a quarter of the Done room) so subsequent
// requests share a stable prefix cache instead of shifting every step.
func TestFileRunDropsDoneInChunksForPrefixCache(t *testing.T) {
	run := &fileRun{pos: map[int]int{}, ids: map[int]int64{}, current: map[int]string{}, tries: map[int]int{}}
	for i := 0; i < 20; i++ {
		l := llm.FileLine{N: i + 1, Text: "Line"}
		run.pos[l.N] = i
		run.lines = append(run.lines, l)
		run.pending = append(run.pending, l.N)
	}
	whole := 0
	for _, l := range run.lines {
		whole += lineCost(l.Text, l.Translation, l.Speaker)
	}
	// Each done batch has one short translation of cost lineCost("x","","") = 12.
	// Room = 120 holds 10 batches. On the 11th batch (132 > 120), dropping a
	// quarter of the window leaves <= 90 tokens (<= 7 batches), so the 12th and
	// 13th batches keep the exact same oldest batch prefix without eviction.
	batchCost1 := lineCost("x", "", "")
	budget := whole + 10*batchCost1
	for i := 1; i <= 10; i++ {
		req := run.request(1, budget)
		run.settle(req, []llm.Translated{{N: i, Text: "x"}})
	}
	// 11th batch triggers overflow
	req11 := run.request(1, budget)
	if len(req11.Done) != 10 {
		t.Fatalf("before overflow: got %d done batches, want 10", len(req11.Done))
	}
	run.settle(req11, []llm.Translated{{N: 11, Text: "x"}})

	req12 := run.request(1, budget)
	if len(req12.Done) > 8 {
		t.Fatalf("after overflow: got %d done batches (dropped too few for prefix cache)", len(req12.Done))
	}
	prefixStart := req12.Done[0][0].N
	run.settle(req12, []llm.Translated{{N: 12, Text: "x"}})

	req13 := run.request(1, budget)
	if len(req13.Done) != len(req12.Done)+1 || req13.Done[0][0].N != prefixStart {
		t.Errorf("next request shifted prefix immediately: start %d -> %d (len %d -> %d)",
			prefixStart, req13.Done[0][0].N, len(req12.Done), len(req13.Done))
	}
}

// Background file translation jobs leave slots reserved for interactive editor
// suggestions, and stringSuggest waits briefly for a free slot instead of
// failing immediately.
func TestSuggestHasPriorityOverBackgroundFileJobs(t *testing.T) {
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	defer close(release)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(raw), "Now translate these lines:") {
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			io.WriteString(w, answer("stop", `{"lines":[{"n":2,"text":"RU:ok"}]}`))
			return
		}
		io.WriteString(w, answer("stop", `{"variants":[{"text":"Эй… {i}Эмм{/i}…","note":""}]}`))
	}))
	defer srv.Close()

	a := newApp(t, llm.NewOpenAICompatible(srv.URL, "", "m"))
	a.quick(5)
	// add 3 more languages so we can run 4 concurrent file translation jobs
	for _, lang := range []string{"german", "french", "spanish"} {
		a.post("/Game/languages", url.Values{"code": {lang}})
	}
	for _, lang := range []string{"russian", "german", "french", "spanish"} {
		code, _, _ := a.fetch(a.client, "POST", "/Game/"+lang+"/translate", url.Values{"file": {"script.rpy"}})
		if code != http.StatusSeeOther {
			t.Fatalf("start %s: HTTP %d", lang, code)
		}
	}
	// wait until at least 2 background jobs are inside the model call
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("background jobs did not start")
		}
	}
	// give any excess jobs a moment to occupy slots if uncapped
	time.Sleep(50 * time.Millisecond)

	// interactive editor suggestion must succeed despite 4 running file jobs
	block := a.post("/Game/russian/2/suggest", nil)
	if !strings.Contains(block, "Эй… {i}Эмм{/i}…") {
		t.Errorf("interactive suggest was starved by background file jobs:\n%s", block)
	}

	// stop background jobs before testing the brief wait when all 4 slots are busy
	for _, lang := range []string{"russian", "german", "french", "spanish"} {
		a.post("/Game/"+lang+"/translate/stop", nil)
	}
	for i := 0; i < cap(a.srv.llmSlots); i++ {
		a.srv.llmSlots <- struct{}{}
	}
	go func() {
		time.Sleep(60 * time.Millisecond)
		<-a.srv.llmSlots
	}()
	block = a.post("/Game/russian/2/suggest", nil)
	for i := 0; i < cap(a.srv.llmSlots)-1; i++ {
		<-a.srv.llmSlots
	}
	if !strings.Contains(block, "Эй… {i}Эмм{/i}…") {
		t.Errorf("suggest did not wait briefly for a slot to free:\n%s", block)
	}
}
