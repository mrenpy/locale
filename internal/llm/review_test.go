package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"locale/internal/qa"
)

func TestReviewAPromptNoSourceLeak(t *testing.T) {
	// Structural invariant: neither ReviewARequest nor ReviewLine carries source text or glossary.
	for _, typ := range []reflect.Type{reflect.TypeOf(ReviewARequest{}), reflect.TypeOf(ReviewLine{})} {
		for i := 0; i < typ.NumField(); i++ {
			name := strings.ToLower(typ.Field(i).Name)
			if strings.Contains(name, "source") || name == "tr" || strings.Contains(name, "glossary") || strings.Contains(name, "machine") {
				t.Errorf("%s must not have field %q", typ.Name(), typ.Field(i).Name)
			}
		}
	}

	// Dynamic invariant: source canary words never appear in system+user prompt.
	type sourceLine struct {
		source string
		target string
		who    string
	}
	script := []sourceLine{
		{source: "CANARY_SOURCE_ONE alpha", target: "Доброе утро.", who: "e"},
		{source: "CANARY_SOURCE_TWO beta", target: "Я сделала это сама.", who: "e"},
		{source: "CANARY_SOURCE_THREE gamma", target: "", who: "m"},
	}

	req := ReviewARequest{
		Lang:      "russian",
		Rules:     "Keep dialogue natural.",
		GameNotes: "School slice of life.",
		Characters: []Character{
			{Code: "e", Name: "Eileen", Note: "Cheerful student.", SpeechStyle: "casual, energetic"},
		},
		Before: []ReviewLine{{Who: "Eileen (e)", UI: "say", Text: script[0].target}},
		Batch:  []ReviewLine{{N: 1, Who: "Eileen (e)", UI: "say", Text: script[1].target}},
		After:  []ReviewLine{{Who: "m", UI: "say", Text: script[2].target}},
	}
	full := reviewASystemPrompt(req) + "\n" + reviewAUserPrompt(req)
	for _, canary := range []string{"CANARY_SOURCE_ONE", "CANARY_SOURCE_TWO", "CANARY_SOURCE_THREE", "alpha", "beta", "gamma"} {
		if strings.Contains(full, canary) {
			t.Errorf("Phase A prompt leaked source canary %q:\n%s", canary, full)
		}
	}
	if !strings.Contains(full, "speech_style: casual, energetic") {
		t.Errorf("Phase A system prompt missing character speech_style")
	}
	if strings.Contains(full, "<glossary>") {
		t.Errorf("Phase A prompt must not include glossary")
	}
}

func TestReviewAPromptNeighborsPlaceholder(t *testing.T) {
	req := ReviewARequest{
		Lang:   "russian",
		Before: []ReviewLine{{Who: "m", UI: "say", Text: ""}},
		Batch:  []ReviewLine{{N: 1, Who: "e", UI: "say", Text: "Привет!"}},
		After:  []ReviewLine{{Who: "m", UI: "say", Text: "   "}},
	}
	user := reviewAUserPrompt(req)
	if count := strings.Count(user, ReviewUntranslated); count != 2 {
		t.Fatalf("expected 2 %q placeholders in neighbors, got %d:\n%s", ReviewUntranslated, count, user)
	}
	if !strings.Contains(user, `"context":true`) {
		t.Errorf("neighbors should be marked context:true:\n%s", user)
	}
}

func TestReviewBFalsePositiveParse(t *testing.T) {
	batch := []ReviewCandidate{
		{N: 1, SourceText: "Hello", CurrentText: "Привет"},
		{N: 2, SourceText: "Bye", CurrentText: "Пока"},
		{N: 3, SourceText: "Wait", CurrentText: "Подожди"},
		{N: 4, SourceText: "Run", CurrentText: "Беги"},
	}
	raw := `{"results":[
		{"n":1,"verdict":"false_positive","rationale":"Natural in context."},
		{"n":2,"verdict":"false positive","suggestion":"ignored","rationale":"Matches source."},
		{"n":3,"verdict":"fix","suggestion":"","rationale":"Empty fix must be skipped."},
		{"n":4,"verdict":"fix","suggestion":"Беги быстрее!","rationale":"Adds missing urgency.","category":"non_idiomatic"},
		{"n":99,"verdict":"fix","suggestion":"Out of range","rationale":"Ignored."}
	]}`
	res, err := reviewBFromJSON(raw, batch)
	if err != nil {
		t.Fatalf("reviewBFromJSON: %v", err)
	}
	if len(res.Results) != 3 {
		t.Fatalf("got %d results, want 3: %+v", len(res.Results), res.Results)
	}
	if res.Results[0].N != 1 || res.Results[0].Verdict != "false_positive" || res.Results[0].Suggestion != "" {
		t.Errorf("item 0: %+v", res.Results[0])
	}
	if res.Results[1].N != 2 || res.Results[1].Verdict != "false_positive" || res.Results[1].Suggestion != "" {
		t.Errorf("item 1 (normalized false positive): %+v", res.Results[1])
	}
	if res.Results[2].N != 4 || res.Results[2].Verdict != "fix" || res.Results[2].Suggestion != "Беги быстрее!" || res.Results[2].Category != "non_idiomatic" {
		t.Errorf("item 2: %+v", res.Results[2])
	}
}

func TestReviewBBadMarkupRejected(t *testing.T) {
	batch := []ReviewCandidate{
		{N: 1, UI: "say", SourceText: "{b}Hello, [player]!{/b}", CurrentText: "{b}Привет, [player]!{/b}"},
	}
	raw := `{"results":[{"n":1,"verdict":"fix","suggestion":"{b}Здравствуй, [unknown_var]!","rationale":"Broke tags."}]}`
	res, err := reviewBFromJSON(raw, batch)
	if err != nil {
		t.Fatalf("parser must not fail/panic on broken Ren'Py markup: %v", err)
	}
	if len(res.Results) != 1 {
		t.Fatalf("expected 1 parsed item, got %d", len(res.Results))
	}
	// Orchestrator filters via qa.Verdict / qa.Check: confirm it catches the broken markup as qa.Error.
	if got := qa.Verdict(batch[0].SourceText, res.Results[0].Suggestion, true); got != qa.Error {
		t.Errorf("qa.Verdict on broken markup = %v, want qa.Error", got)
	}
}

func TestReviewAParserTolerantToFenced(t *testing.T) {
	batch := []ReviewLine{
		{N: 1, Text: "Один"},
		{N: 2, Text: "Два"},
		{N: 3, Text: "Три"},
	}
	raw := "<think>checking lines...</think>\nВот результат:\n```json\n" +
		`{"findings":[` +
		`{"n":1,"category":"grammar","reason":"Agreement mismatch."},` +
		`{"n":"2","category":"made_up_cat","reason":"Unknown category maps to other."},` +
		`{"n":1,"category":"ambiguity","reason":"Duplicate n is ignored."},` +
		`{"n":99,"category":"grammar","reason":"Out of range is ignored."}` +
		`]}` + "\n```"

	res, err := reviewAFromJSON(raw, batch)
	if err != nil {
		t.Fatalf("reviewAFromJSON fenced: %v", err)
	}
	if len(res.Findings) != 2 {
		t.Fatalf("got %d findings, want 2: %+v", len(res.Findings), res.Findings)
	}
	if res.Findings[0].N != 1 || res.Findings[0].Category != "grammar" {
		t.Errorf("finding 0: %+v", res.Findings[0])
	}
	if res.Findings[1].N != 2 || res.Findings[1].Category != "other" {
		t.Errorf("finding 1: %+v", res.Findings[1])
	}

	// Empty findings array is valid and returns no error.
	emptyRes, err := reviewAFromJSON(`{"findings":[]}`, batch)
	if err != nil || len(emptyRes.Findings) != 0 {
		t.Errorf("empty findings: res=%+v err=%v", emptyRes, err)
	}

	// Non-JSON text returns KindAnswer.
	_, err = reviewAFromJSON("I cannot check this right now.", batch)
	var llmErr *Error
	if !errors.As(err, &llmErr) || llmErr.Kind != KindAnswer {
		t.Errorf("non-JSON error: %v, want KindAnswer", err)
	}
}

func TestReviewClientsOpenAICompatible(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body struct {
			ResponseFormat map[string]string `json:"response_format"`
			Messages       []chatMessage     `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		// First call rejects response_format with 400 to verify fallback.
		if calls == 1 && body.ResponseFormat != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"response_format unsupported"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Messages[1].Content, "<candidates>") {
			_, _ = w.Write([]byte(`{"model":"m","choices":[{"message":{"content":"{\"results\":[{\"n\":1,\"verdict\":\"fix\",\"suggestion\":\"Исправлено\",\"rationale\":\"Better\"}]}"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"model":"m","choices":[{"message":{"content":"{\"findings\":[{\"n\":1,\"category\":\"continuity\",\"reason\":\"Off topic.\"}]}"}}]}`))
	}))
	defer srv.Close()

	client := NewOpenAICompatible(srv.URL, "k", "m")
	resA, err := client.ReviewA(context.Background(), ReviewARequest{
		Lang:  "russian",
		Batch: []ReviewLine{{N: 1, Text: "Тест"}},
	})
	if err != nil || len(resA.Findings) != 1 || resA.Findings[0].Category != "continuity" {
		t.Fatalf("ReviewA: res=%+v err=%v", resA, err)
	}
	resB, err := client.ReviewB(context.Background(), ReviewBRequest{
		Lang: "russian",
		Batch: []ReviewCandidate{
			{N: 1, SourceText: "Test", CurrentText: "Тест", Reason: "Off topic."},
		},
	})
	if err != nil || len(resB.Results) != 1 || resB.Results[0].Suggestion != "Исправлено" {
		t.Fatalf("ReviewB: res=%+v err=%v", resB, err)
	}
}
