package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// compatAPI stands in for an OpenAI-compatible service. reply decides the
// answer from the decoded request; every request is recorded.
type compatAPI struct {
	reply func(req map[string]any) (status int, body string)

	paths   []string
	headers []http.Header
	reqs    []map[string]any
}

func (f *compatAPI) client(t *testing.T, key string) *OpenAICompatible {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &req)
		f.paths, f.headers, f.reqs = append(f.paths, r.URL.Path), append(f.headers, r.Header.Clone()), append(f.reqs, req)
		status, body := f.reply(req)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return NewOpenAICompatible(srv.URL+"/v1/", key, "some-model")
}

func completion(finish, content string) string {
	b, _ := json.Marshal(map[string]any{
		"id": "chatcmpl-test", "object": "chat.completion", "model": "some-model-2026",
		"choices": []map[string]any{{
			"index": 0, "finish_reason": finish,
			"message": map[string]any{"role": "assistant", "content": content},
		}},
	})
	return string(b)
}

func TestOpenAICompatible(t *testing.T) {
	api := &compatAPI{reply: func(map[string]any) (int, string) {
		return 200, completion("stop", `{"variants":[{"text":"Эй… {i}Эмм{/i}…","note":""},{"text":"Слушай… {i}Ну{/i}…","note":"разговорнее"}]}`)
	}}
	res, err := api.client(t, "test-key").Suggest(context.Background(), sampleRequest)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Variants) != 2 || res.Variants[1].Note != "разговорнее" || res.Model != "some-model-2026" {
		t.Errorf("result: %+v", res)
	}

	if len(api.reqs) != 1 || api.paths[0] != "/v1/chat/completions" {
		t.Fatalf("requests: %v", api.paths)
	}
	if got := api.headers[0].Get("Authorization"); got != "Bearer test-key" {
		t.Errorf("authorization: %q", got)
	}
	req := api.reqs[0]
	if req["model"] != "some-model" || !reflect.DeepEqual(req["response_format"], map[string]any{"type": "json_object"}) {
		t.Errorf("model=%v response_format=%v", req["model"], req["response_format"])
	}
	// nothing a stricter service might reject
	for _, k := range []string{"max_tokens", "temperature", "reasoning_effort", "thinking", "fallbacks"} {
		if _, has := req[k]; has {
			t.Errorf("request carries %q", k)
		}
	}
	msgs := req["messages"].([]any)
	system, user := msgs[0].(map[string]any), msgs[1].(map[string]any)
	if len(msgs) != 2 || system["role"] != "system" || user["role"] != "user" {
		t.Fatalf("messages: %v", msgs)
	}
	for _, want := range []string{"Все на «ты».", "s — Сильви. подруга детства", `{"variants": [{"text":`, "JSON"} {
		if !strings.Contains(system["content"].(string), want) {
			t.Errorf("system message lacks %q", want)
		}
	}
	if !strings.Contains(user["content"].(string), "<line>\nHey... {i}Umm{/i}...\n</line>") {
		t.Errorf("user message: %s", user["content"])
	}
}

// A service that does not know response_format gets the request again without it.
func TestOpenAICompatibleWithoutJSONMode(t *testing.T) {
	api := &compatAPI{reply: func(req map[string]any) (int, string) {
		if _, has := req["response_format"]; has {
			return 400, `{"error":{"message":"Unknown parameter: response_format","type":"invalid_request_error"}}`
		}
		return 200, completion("stop", "```json\n{\"variants\": [\"Назад\"]}\n```")
	}}
	res, err := api.client(t, "").Suggest(context.Background(), Request{Lang: "russian", Interface: true, Line: Line{Text: "Back"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(api.reqs) != 2 || len(res.Variants) != 1 || res.Variants[0].Text != "Назад" {
		t.Errorf("requests=%d result=%+v", len(api.reqs), res)
	}
	if api.headers[0].Get("Authorization") != "" {
		t.Errorf("a local server without a key must not get an Authorization header")
	}
}

func TestOpenAICompatibleFailures(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"bad key", 401, `{"error":{"message":"Incorrect API key"}}`, KindAuth},
		{"rate limit", 429, `{"error":{"message":"slow down"}}`, KindRateLimit},
		{"bad model", 404, `{"error":"model not found"}`, KindRequest},
		{"still bad after retry", 400, `{"error":{"message":"nope"}}`, KindRequest},
		{"down", 503, `upstream unavailable`, KindUnavailable},
		{"filtered", 200, completion("content_filter", ""), KindRefused},
		{"cut off", 200, completion("length", `{"variants":[{"te`), KindAnswer},
		{"broken json", 200, completion("stop", `{"variants":[{"text":"a",}`), KindAnswer},
		{"empty", 200, completion("stop", "  "), KindAnswer},
		{"not a completion", 200, `{"ok":true}`, KindAnswer},
	}
	for _, c := range cases {
		api := &compatAPI{reply: func(map[string]any) (int, string) { return c.status, c.body }}
		_, err := api.client(t, "k").Suggest(context.Background(), sampleRequest)
		var e *Error
		if !errors.As(err, &e) || e.Kind != c.want {
			t.Errorf("%s: got %v, want kind %s", c.name, err, c.want)
		}
	}

	// nobody listening
	dead := NewOpenAICompatible("http://127.0.0.1:1/v1", "", "m")
	_, err := dead.Suggest(context.Background(), sampleRequest)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindNetwork {
		t.Errorf("unreachable: got %v", err)
	}
}

func TestLooseVariants(t *testing.T) {
	texts := func(vs []Variant) []string {
		var out []string
		for _, v := range vs {
			out = append(out, v.Text)
		}
		return out
	}
	cases := map[string][]string{
		`{"variants":[{"text":"А","note":"x"},{"text":"Б","note":""}]}`:           {"А", "Б"},
		"Вот варианты:\n{\"variants\": [{\"text\": \"А\"}]}\nГотово.":             {"А"},
		"```json\n{\"variants\":[{\"text\":\"А\"}]}\n```":                         {"А"},
		"<think>\nНадо подумать {…}\n</think>\n{\"variants\":[{\"text\":\"А\"}]}": {"А"},
		`[{"text":"А"},{"text":"Б"}]`:                                             {"А", "Б"},
		`["А","Б"]`:                                                               {"А", "Б"},
		"Привет, [name]! {w}Как дела?":                                            {"Привет, [name]! {w}Как дела?"},
		"{i}Эмм{/i}… Эй.":                                                         {"{i}Эмм{/i}… Эй."},
		"[name], привет!":                                                         {"[name], привет!"},
		"Просто перевод.":                                                         {"Просто перевод."},
	}
	for in, want := range cases {
		got, err := looseVariants(in)
		if err != nil || !reflect.DeepEqual(texts(got), want) {
			t.Errorf("looseVariants(%q) = %v, %v; want %v", in, texts(got), err, want)
		}
	}
	for _, bad := range []string{"", "   ", `{"variants":[{"text":"А",}`, "<think>только мысли</think>"} {
		if got, err := looseVariants(bad); err == nil {
			t.Errorf("looseVariants(%q) = %v, want an error", bad, got)
		}
	}
}
