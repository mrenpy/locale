package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// fakeAPI stands in for api.anthropic.com: it records the request and
// answers with the given status and body.
type fakeAPI struct {
	status int
	body   string

	path   string
	header http.Header
	req    map[string]any
}

func (f *fakeAPI) client(t *testing.T, model string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.path, f.header = r.URL.Path, r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &f.req); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(f.body, "event:") { // a streamed answer, see events
			w.Header().Set("Content-Type", "text/event-stream")
		}
		w.WriteHeader(f.status)
		io.WriteString(w, f.body)
	}))
	t.Cleanup(srv.Close)
	return New(model, "", option.WithBaseURL(srv.URL), option.WithAPIKey("test-key"), option.WithMaxRetries(0))
}

// events is message as the API streams it: the text comes in two pieces.
func events(stopReason, text string) string {
	half := len(text) / 2
	for half > 0 && half < len(text) && text[half]&0xC0 == 0x80 { // not inside a character
		half++
	}
	var b strings.Builder
	event := func(name string, data map[string]any) {
		data["type"] = name
		raw, _ := json.Marshal(data)
		b.WriteString("event: " + name + "\ndata: " + string(raw) + "\n\n")
	}
	event("message_start", map[string]any{"message": map[string]any{
		"id": "msg_test", "type": "message", "role": "assistant", "model": "claude-opus-5-5",
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 100, "output_tokens": 0},
	}})
	event("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
	for _, piece := range []string{text[:half], text[half:]} {
		event("content_block_delta", map[string]any{"index": 0, "delta": map[string]any{"type": "text_delta", "text": piece}})
	}
	event("content_block_stop", map[string]any{"index": 0})
	event("message_delta", map[string]any{
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": 20},
	})
	event("message_stop", map[string]any{})
	return b.String()
}

func message(stopReason, text string) string {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_test", "type": "message", "role": "assistant", "model": "claude-opus-5-5",
		"content":     []map[string]any{{"type": "text", "text": text}},
		"stop_reason": stopReason, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 100, "output_tokens": 20},
	})
	return string(b)
}

var sampleRequest = Request{
	Lang:      "russian",
	GameNotes: "Все на «ты».",
	Characters: []Character{
		{Code: "s", Name: "Сильви", Note: "подруга детства"},
		{Code: "m", Name: "Мэри"},
		{Code: "x"}, // nothing known: left out
	},
	Before: []Line{{Speaker: "s happy", Text: "Hi there!", Translation: "Привет!"}},
	Line:   Line{Speaker: "m", Text: "Hey... {i}Umm{/i}...", Translation: "Эй…"},
	After:  []Line{{Text: "Silence."}},
}

func TestSuggest(t *testing.T) {
	api := &fakeAPI{status: 200, body: message("end_turn",
		`{"variants":[{"text":"Эй… {i}Эмм{/i}…","note":""},{"text":"Эй… {i}Эмм{/i}…","note":"дубль"},{"text":" ","note":"пусто"},{"text":"Слушай… {i}Ну{/i}…","note":"разговорнее"}]}`)}
	res, err := api.client(t, "").Suggest(context.Background(), sampleRequest)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Variants) != 2 || res.Variants[0].Text != "Эй… {i}Эмм{/i}…" || res.Variants[1].Note != "разговорнее" {
		t.Errorf("variants: %+v", res.Variants)
	}
	if res.Model != "claude-opus-5-5" {
		t.Errorf("model: %q", res.Model)
	}

	// the request the API saw
	if api.path != "/v1/messages" {
		t.Errorf("path: %s", api.path)
	}
	// how the key travels is the SDK's business (x-api-key or a bearer token)
	if api.header.Get("X-Api-Key") != "test-key" && api.header.Get("Authorization") != "Bearer test-key" {
		t.Errorf("the API key was not sent")
	}
	if beta := api.header.Get("Anthropic-Beta"); !strings.Contains(beta, "server-side-fallback-2026-07-01") {
		t.Errorf("anthropic-beta: %q", beta)
	}
	if api.req["model"] != DefaultModel || api.req["fallbacks"] != "default" {
		t.Errorf("model=%v fallbacks=%v", api.req["model"], api.req["fallbacks"])
	}
	if _, has := api.req["thinking"]; has {
		t.Errorf("thinking must be left to the model's default")
	}
	out := api.req["output_config"].(map[string]any)
	format := out["format"].(map[string]any)
	if out["effort"] != DefaultEffort || format["type"] != "json_schema" || format["schema"] == nil {
		t.Errorf("output_config: %v", out)
	}

	system := api.req["system"].([]any)[0].(map[string]any)
	if system["cache_control"] == nil {
		t.Errorf("system prompt is not marked cacheable")
	}
	sys := system["text"].(string)
	for _, want := range []string{`"russian"`, "Все на «ты».", "m — Мэри\n", "s — Сильви. подруга детства\n"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt lacks %q", want)
		}
	}
	if strings.Contains(sys, "x —") || strings.Contains(sys, "Umm") {
		t.Errorf("system prompt must hold only what is stable for the project:\n%s", sys)
	}
	if strings.Index(sys, "m — ") > strings.Index(sys, "s — ") {
		t.Errorf("characters are not sorted")
	}

	user := api.req["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	for _, want := range []string{
		"[Сильви (s happy)] Hi there!\n    translated as: Привет!",
		"Speaker: Мэри (m).",
		"<line>\nHey... {i}Umm{/i}...\n</line>",
		"<current_translation>\nЭй…\n</current_translation>",
		"[narration] Silence.",
	} {
		if !strings.Contains(user, want) {
			t.Errorf("user message lacks %q:\n%s", want, user)
		}
	}
}

func TestSuggestOtherModel(t *testing.T) {
	api := &fakeAPI{status: 200, body: message("end_turn", `{"variants":[{"text":"Назад","note":""}]}`)}
	req := Request{Lang: "russian", Interface: true, Line: Line{Text: "Back"}}
	if _, err := api.client(t, "claude-haiku-5-5").Suggest(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	// this model has no server-side fallback: neither the field nor the beta is sent
	if _, has := api.req["fallbacks"]; has || api.header.Get("Anthropic-Beta") != "" {
		t.Errorf("fallbacks sent for a model without them: %v / %q", api.req["fallbacks"], api.header.Get("Anthropic-Beta"))
	}
	user := api.req["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if user != "Translate this interface string:\n<line>\nBack\n</line>" {
		t.Errorf("user message: %q", user)
	}
}

func TestWriteCharactersSpeechStyle(t *testing.T) {
	// Without SpeechStyle the section is unchanged and omits speech_style.
	var without strings.Builder
	writeCharacters(&without, []Character{
		{Code: "s", Name: "Сильви", Note: "подруга детства"},
		{Code: "m", Name: "Мэри"},
		{Code: "x"},
	})
	if strings.Contains(without.String(), "speech_style") {
		t.Errorf("empty SpeechStyle must not emit speech_style:\n%s", without.String())
	}

	// Non-empty SpeechStyle is emitted cleanly on the character line, even alone.
	var with strings.Builder
	writeCharacters(&with, []Character{
		{Code: "s", Name: "Сильви", Note: "подруга детства", SpeechStyle: "  живо,\nна «ты» "},
		{Code: "m", Name: "Мэри"},
		{Code: "k", SpeechStyle: "сухо, на «вы»"},
	})
	got := with.String()
	for _, want := range []string{
		"k — speech_style: сухо, на «вы»\n",
		"m — Мэри\n",
		"s — Сильви. подруга детства. speech_style: живо, на «ты»\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("characters block lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "m — Мэри. speech_style") {
		t.Errorf("character with empty SpeechStyle emitted speech_style:\n%s", got)
	}
}

func TestSuggestFailures(t *testing.T) {
	apiError := func(kind string) string {
		return `{"type":"error","error":{"type":"` + kind + `","message":"nope"}}`
	}
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"bad key", 401, apiError("authentication_error"), KindAuth},
		{"rate limit", 429, apiError("rate_limit_error"), KindRateLimit},
		{"bad model", 404, apiError("not_found_error"), KindRequest},
		{"overloaded", 529, apiError("overloaded_error"), KindUnavailable},
		{"refusal", 200, message("refusal", ""), KindRefused},
		{"cut off", 200, message("max_tokens", `{"variants":[{"te`), KindAnswer},
		{"empty", 200, message("end_turn", `{"variants":[]}`), KindAnswer},
	}
	for _, c := range cases {
		api := &fakeAPI{status: c.status, body: c.body}
		_, err := api.client(t, "").Suggest(context.Background(), sampleRequest)
		var e *Error
		if !errors.As(err, &e) || e.Kind != c.want {
			t.Errorf("%s: got %v, want kind %s", c.name, err, c.want)
		}
	}
}

func TestFromEnv(t *testing.T) {
	all := []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "LOCALE_LLM",
		"LLM_PROVIDER", "LLM_API_KEY", "LLM_MODEL", "LLM_BASE_URL", "LLM_EFFORT"}
	cases := []struct {
		name string
		env  map[string]string
		want string // Describe(); "" = off; "error" = refused
	}{
		{"nothing set", nil, ""},
		{"claude by its own key", map[string]string{"ANTHROPIC_API_KEY": "k"}, "anthropic, claude-opus-5-5"},
		{"claude, other model", map[string]string{"ANTHROPIC_API_KEY": "k", "LLM_MODEL": "claude-sonnet-5-5", "LLM_EFFORT": "bogus"}, "anthropic, claude-sonnet-5-5"},
		{"claude named, generic key", map[string]string{"LLM_PROVIDER": "Anthropic", "LLM_API_KEY": "k"}, "anthropic, claude-opus-5-5"},
		{"claude with valid base url", map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": "https://proxy.example.com"}, "anthropic, claude-opus-5-5"},
		{"claude with bad scheme", map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": "file:///etc/passwd"}, "error"},
		{"claude with missing host", map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": "https:///v1"}, "error"},
		{"preset", map[string]string{"LLM_PROVIDER": "deepseek", "LLM_API_KEY": "k", "LLM_MODEL": "some-model"}, "openai-compatible at api.deepseek.com, some-model"},
		{"preset, own address", map[string]string{"LLM_PROVIDER": "openai", "LLM_MODEL": "m", "LLM_BASE_URL": "http://proxy.local:9000/v1/"}, "openai-compatible at proxy.local:9000, m"},
		{"local, no key", map[string]string{"LLM_PROVIDER": "ollama", "LLM_MODEL": "m"}, "openai-compatible at localhost:11434, m"},
		{"address alone", map[string]string{"LLM_BASE_URL": "https://llm.example.com/v1", "LLM_MODEL": "m"}, "openai-compatible at llm.example.com, m"},
		{"bad base scheme", map[string]string{"LLM_BASE_URL": "ftp://llm.example.com/v1", "LLM_MODEL": "m"}, "error"},
		{"bad base missing host", map[string]string{"LLM_BASE_URL": "https:///v1", "LLM_MODEL": "m"}, "error"},
		{"another provider wins over a stray claude key", map[string]string{"ANTHROPIC_API_KEY": "k", "LLM_PROVIDER": "mistral", "LLM_MODEL": "m"}, "openai-compatible at api.mistral.ai, m"},
		{"switched off", map[string]string{"ANTHROPIC_API_KEY": "k", "LLM_PROVIDER": "off"}, ""},
		{"no model", map[string]string{"LLM_PROVIDER": "openai", "LLM_API_KEY": "k"}, "error"},
		{"no address", map[string]string{"LLM_PROVIDER": "compatible", "LLM_MODEL": "m"}, "error"},
		{"unknown provider", map[string]string{"LLM_PROVIDER": "skynet", "LLM_MODEL": "m"}, "error"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, k := range all {
				t.Setenv(k, c.env[k])
			}
			s, err := FromEnv()
			got := ""
			switch {
			case err != nil:
				got = "error"
			case s != nil:
				got = s.Describe()
			}
			if got != c.want {
				t.Errorf("got %q (err=%v), want %q", got, err, c.want)
			}
		})
	}

	// an unknown effort falls back to the default
	if c := New("", "bogus"); string(c.effort) != DefaultEffort {
		t.Errorf("effort: %q", c.effort)
	}
}

// New disables the Anthropic SDK's built-in retries so they do not multiply
// with runFileJob's own retry backoff.
func TestClaudeDisablesSDKRetriesByDefault(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"boom"}}`)
	}))
	defer srv.Close()

	c := New("", "", option.WithBaseURL(srv.URL), option.WithAPIKey("test-key"))
	_, err := c.Suggest(context.Background(), sampleRequest)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindUnavailable {
		t.Fatalf("got %v, want KindUnavailable", err)
	}
	if calls != 1 {
		t.Errorf("SDK made %d requests on 500, want 1 (no built-in retries)", calls)
	}
}
