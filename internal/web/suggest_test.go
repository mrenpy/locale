package web

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"golang.org/x/crypto/bcrypt"

	"locale/internal/db"
	"locale/internal/llm"
)

const sampleTL = `# game/script.rpy:10
translate russian start_a:

    # s "Hi there! How was class?"
    s "Привет! Как прошли занятия?"

# game/script.rpy:12
translate russian start_b:

    # m "Hey... {i}Umm{/i}..."
    m ""

# game/script.rpy:14
translate russian start_c:

    # "Silence."
    ""
`

// app is a running server with one admin logged in and one project imported.
type app struct {
	t       *testing.T
	url     string
	client  *http.Client
	db      *db.DB
	dataDir string
	srv     *Server
}

func newApp(t *testing.T, suggester llm.Suggester) *app {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	dataDir := t.TempDir()
	srv, err := New(database, dataDir, suggester)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	jar, _ := cookiejar.New(nil)
	a := &app{t: t, url: ts.URL, client: &http.Client{Jar: jar}, db: database, dataDir: dataDir, srv: srv}

	// the first admin is made on the server, as "locale adduser -admin" does
	hash, _ := bcrypt.GenerateFromPassword([]byte("test-pass"), bcrypt.MinCost)
	if _, err := database.CreateUser("ann", string(hash), "admin"); err != nil {
		t.Fatal(err)
	}
	a.post("/login", url.Values{"username": {"ann"}, "password": {"test-pass"}})
	a.post("/new", url.Values{"name": {"Game"}})
	a.upload(a.client, "/Game/import", map[string]string{"script.rpy": sampleTL})
	return a
}

// upload posts files as the import and sync forms do, and returns the status
// and the page the server answers with after its redirect.
func (a *app) upload(c *http.Client, path string, files map[string]string) (int, string) {
	a.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for name, content := range files {
		part, _ := mw.CreateFormFile("files", name)
		io.WriteString(part, content)
	}
	mw.Close()
	resp, err := c.Post(a.url+path, mw.FormDataContentType(), &body)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(page)
}

func (a *app) post(path string, form url.Values) string {
	a.t.Helper()
	resp, err := a.client.PostForm(a.url+path, form)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func (a *app) get(path string) string {
	a.t.Helper()
	resp, err := a.client.Get(a.url + path)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestSuggestInEditor(t *testing.T) {
	// a stand-in for the Claude API that records what it was asked
	var asked map[string]any
	calls := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &asked)
		answer, _ := json.Marshal(map[string]any{
			"id": "msg_test", "type": "message", "role": "assistant", "model": "claude-opus-5-5",
			"content": []map[string]any{{"type": "text",
				"text": `{"variants":[{"text":"Эй… {i}Эмм{/i}…","note":""},{"text":"Слушай… {i}Ну{/i}…","note":"разговорнее"}]}`}},
			"stop_reason": "end_turn", "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 100, "output_tokens": 20},
		})
		w.Header().Set("Content-Type", "application/json")
		w.Write(answer)
	}))
	defer api.Close()
	suggester := llm.New("", "", option.WithBaseURL(api.URL), option.WithAPIKey("test-key"), option.WithMaxRetries(0))

	a := newApp(t, suggester)
	a.post("/Game/context", url.Values{
		"about": {"Все на «ты»."},
		"code":  {"m", "s"}, "name": {"Мэри", "Сильви"}, "note": {"главная героиня", ""},
	})

	// string 2 is `m "Hey... {i}Umm{/i}..."`
	page := a.get("/Game/russian/2")
	if !strings.Contains(page, "Предложить перевод") || strings.Contains(page, `class="card sugg"`) {
		t.Fatalf("editor must offer to ask the model and show no variants yet")
	}

	block := a.post("/Game/russian/2/suggest", url.Values{"text": {"Эй…\r\n"}})
	for _, want := range []string{`id="mt"`, "Эй… {i}Эмм{/i}…", "разговорнее", "Спросить ещё раз", "claude-opus-5-5"} {
		if !strings.Contains(block, want) {
			t.Errorf("answer lacks %q:\n%s", want, block)
		}
	}
	if strings.Contains(block, "<html") {
		t.Errorf("the answer must be the block alone, not a page")
	}

	// the model saw the game notes, the characters, the neighbours and the unsaved draft
	system := asked["system"].([]any)[0].(map[string]any)["text"].(string)
	user := asked["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	for _, want := range []string{"Все на «ты».", "m — Мэри. главная героиня", "s — Сильви"} {
		if !strings.Contains(system, want) {
			t.Errorf("system prompt lacks %q", want)
		}
	}
	for _, want := range []string{
		"[Сильви (s)] Hi there! How was class?\n    translated as: Привет! Как прошли занятия?",
		"Speaker: Мэри (m).", "Hey... {i}Umm{/i}...",
		"<current_translation>\nЭй…\n\n</current_translation>", "[narration] Silence.",
	} {
		if !strings.Contains(user, want) {
			t.Errorf("user message lacks %q:\n%s", want, user)
		}
	}

	// the answer is kept: opening the string again shows it without a new request
	page = a.get("/Game/russian/2")
	if !strings.Contains(page, "Слушай… {i}Ну{/i}…") || calls != 1 {
		t.Errorf("stored answer not shown, or the model was asked again (calls=%d)", calls)
	}
	// and it is never written into the translation itself
	if tr, _ := a.db.TranslationFor(2, "russian"); tr.Text != "" {
		t.Errorf("a suggestion became a translation: %q", tr.Text)
	}
}

// The editor works the same with a provider that speaks the OpenAI protocol.
func TestSuggestWithAnotherProvider(t *testing.T) {
	var asked map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path: %s", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &asked)
		answer, _ := json.Marshal(map[string]any{
			"model": "other-model",
			"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]any{
				"role": "assistant", "content": "```json\n{\"variants\":[{\"text\":\"Эй… {i}Эмм{/i}…\",\"note\":\"\"}]}\n```"}}},
		})
		w.Header().Set("Content-Type", "application/json")
		w.Write(answer)
	}))
	defer api.Close()

	a := newApp(t, llm.NewOpenAICompatible(api.URL+"/v1", "test-key", "other-model"))
	a.post("/Game/context", url.Values{"about": {""}, "code": {"m"}, "name": {"Мэри"}, "note": {""}})

	block := a.post("/Game/russian/2/suggest", nil)
	for _, want := range []string{"Эй… {i}Эмм{/i}…", "other-model", "Спросить ещё раз"} {
		if !strings.Contains(block, want) {
			t.Errorf("answer lacks %q:\n%s", want, block)
		}
	}
	msgs := asked["messages"].([]any)
	if !strings.Contains(msgs[0].(map[string]any)["content"].(string), "m — Мэри") ||
		!strings.Contains(msgs[1].(map[string]any)["content"].(string), "Speaker: Мэри (m).") {
		t.Errorf("the game's context did not reach the model: %v", msgs)
	}
}

func TestSuggestOffAndFailing(t *testing.T) {
	// no credentials: admins get a hint, nobody gets a button
	a := newApp(t, nil)
	page := a.get("/Game/russian/2")
	if strings.Contains(page, "Предложить перевод") || !strings.Contains(page, "ANTHROPIC_API_KEY") {
		t.Errorf("without a client the editor must only explain how to turn suggestions on")
	}
	if block := a.post("/Game/russian/2/suggest", nil); !strings.Contains(block, "выключены") {
		t.Errorf("suggest without a client: %s", block)
	}

	// the API rejects the key: the block says so and nothing is stored
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(401)
		io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
	}))
	defer api.Close()
	b := newApp(t, llm.New("", "", option.WithBaseURL(api.URL), option.WithAPIKey("bad"), option.WithMaxRetries(0)))
	block := b.post("/Game/russian/2/suggest", nil)
	if !strings.Contains(block, "API не принял ключ") || strings.Contains(block, `class="card sugg"`) {
		t.Errorf("failed request: %s", block)
	}
	if saved, _ := b.db.MachineSuggestionsFor(2, "russian"); saved != nil {
		t.Errorf("a failed request stored something: %+v", saved)
	}
}
