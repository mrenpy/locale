package llm

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// A small file: two lines translated by the team, three not, one a menu choice.
var sampleFile = FileRequest{
	Lang:      "russian",
	GameNotes: "Все на «ты».",
	Characters: []Character{
		{Code: "s", Name: "Сильви", Note: "подруга детства"},
		{Code: "m", Name: "Мэри"},
	},
	Glossary: []Term{
		{Term: "Sylvie", Translation: "Сильви", Note: "не склоняется"},
		{Term: "the Meadow", Translation: "Луг"},
	},
	File: "script.rpy",
	Lines: []FileLine{
		{N: 1, Speaker: "s happy", Text: "Hi there!", Translation: "Привет!"},
		{N: 2, Speaker: "m", Text: "Hey... {i}Umm{/i}..."},
		{N: 3, Text: "Silence.", Translation: "Тишина."},
		{N: 7, Text: "Go to the <Meadow> & back", Interface: true},
		{N: 8, Speaker: "s", Text: " Wait!\nPlease. "},
	},
	Batch: []int{2, 7},
}

func TestFilePrompt(t *testing.T) {
	sys := fileSystemPrompt(sampleFile)
	for _, want := range []string{
		`"russian"`, "Все на «ты».", "m — Мэри\n", "s — Сильви. подруга детства\n",
		"Sylvie — Сильви (не склоняется)\n", "the Meadow — Луг\n",
		"{b}…{/b}", `{"lines": [{"n": 12, "text": "…"}]}`,
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt lacks %q", want)
		}
	}
	if strings.Contains(sys, "Umm") || strings.Contains(sys, "script.rpy") {
		t.Errorf("system prompt must hold only what is the same for every file of the project:\n%s", sys)
	}

	file, done, task := filePrompt(sampleFile)
	wantFile := `The file is script.rpy. All of it:
<file>
{"n":1,"who":"Сильви (s happy)","text":"Hi there!","tr":"Привет!"}
{"n":2,"who":"Мэри (m)","text":"Hey... {i}Umm{/i}..."}
{"n":3,"text":"Silence.","tr":"Тишина."}
{"n":7,"ui":true,"text":"Go to the <Meadow> & back"}
{"n":8,"who":"Сильви (s)","text":" Wait!\nPlease. "}
</file>`
	if file != wantFile {
		t.Errorf("file part:\n%s\nwant:\n%s", file, wantFile)
	}
	if len(done) != 0 {
		t.Errorf("nothing was translated yet, but: %q", done)
	}
	wantTask := `Now translate these lines:
<translate>
{"n":2,"who":"Мэри (m)","text":"Hey... {i}Umm{/i}..."}
{"n":7,"ui":true,"text":"Go to the <Meadow> & back"}
</translate>`
	if task != wantTask {
		t.Errorf("task part:\n%s\nwant:\n%s", task, wantTask)
	}

	// the next request of the run: the same file, what was done, another batch
	next := sampleFile
	next.Done = [][]Translated{{{N: 2, Text: "Эй… {i}Эмм{/i}…"}, {N: 7, Text: "На Луг и обратно"}}}
	next.Batch = []int{8}
	file2, done2, task2 := filePrompt(next)
	if file2 != file || fileSystemPrompt(next) != sys {
		t.Errorf("the start of the prompt changed between two requests of a run")
	}
	wantDone := `You have already translated these lines of it:
<translated>
{"n":2,"tr":"Эй… {i}Эмм{/i}…"}
{"n":7,"tr":"На Луг и обратно"}
</translated>`
	if len(done2) != 1 || done2[0] != wantDone {
		t.Errorf("done part: %q", done2)
	}
	if !strings.Contains(task2, `{"n":8,"who":"Сильви (s)","text":" Wait!\nPlease. "}`) || strings.Contains(task2, `"n":2`) {
		t.Errorf("task part of the next request:\n%s", task2)
	}

	excerpt := sampleFile
	excerpt.Excerpt = true
	if file, _, _ := filePrompt(excerpt); !strings.Contains(file, "too long to show whole") {
		t.Errorf("an excerpt is not called one:\n%s", file)
	}
}

func TestEvalPromptTokens(t *testing.T) {
	if n := EvalPromptTokens(FileRequest{Lang: "russian", File: "script.rpy"}); n != 0 {
		t.Errorf("bare FileRequest: got %d, want 0", n)
	}
	small := EvalPromptTokens(sampleFile)
	if small <= 0 || small > 500 {
		t.Errorf("small sampleFile system prompt estimate: %d", small)
	}
	big := sampleFile
	big.Rules = strings.Repeat("Правило стиля. ", 400)
	big.GameNotes = strings.Repeat("Заметка об игре. ", 400)
	for i := 0; i < 40; i++ {
		big.Characters = append(big.Characters, Character{
			Code:        "c" + string(rune('a'+i%26)),
			Name:        "Персонаж",
			Note:        strings.Repeat("Описание. ", 20),
			SpeechStyle: "резко и на «ты»",
		})
	}
	if large := EvalPromptTokens(big); large < 5000 {
		t.Errorf("large project system prompt estimate too small: %d", large)
	}
}

func TestParseLines(t *testing.T) {
	both := []Translated{{N: 2, Text: "Эй…"}, {N: 7, Text: "На {b}Луг{/b}"}}
	for name, c := range map[string]struct {
		answer string
		want   []Translated
	}{
		"as asked":       {`{"lines":[{"n":2,"text":"Эй…"},{"n":7,"text":"На {b}Луг{/b}"}]}`, both},
		"in a fence":     {"```json\n{\"lines\":[{\"n\":2,\"text\":\"Эй…\"},{\"n\":7,\"text\":\"На {b}Луг{/b}\"}]}\n```", both},
		"after thinking": {"<think>line 2 is Mary, {n: 2}…</think>\n" + `{"lines":[{"n":2,"text":"Эй…"},{"n":7,"text":"На {b}Луг{/b}"}]}`, both},
		"with a preface": {`Here you go: {"lines":[{"n":2,"text":"Эй…"},{"n":7,"text":"На {b}Луг{/b}"}]} Hope it helps!`, both},
		"a bare list":    {`[{"n":2,"text":"Эй…"},{"n":7,"text":"На {b}Луг{/b}"}]`, both},
		"other names":    {`{"translations":[{"n":"2","tr":"Эй…"},{"n":"#7","translation":"На {b}Луг{/b}"}]}`, both},
		"by number":      {`{"2":"Эй…","7":"На {b}Луг{/b}"}`, both},
		"a single entry": {`{"n":2,"text":"Эй…"}`, both[:1]},
		"cut off":        {`{"lines":[{"n":2,"text":"Эй…"},{"n":7,"text":"На {b}Луг{/b}"},{"n":8,"te`, both},
		"cut off early":  {`{"lines":[{"n":2,"text":"Эй…"},{"n":7,"text":"На {b}Лу`, both[:1]},
		"no text":        {`{"lines":[{"n":2},{"n":7,"text":"На {b}Луг{/b}"}]}`, both[1:]},
		"not an answer":  {`I can't help with that.`, nil},
		"a translation":  {`Эй… {i}Эмм{/i}…`, nil},
		"empty":          {``, nil},
	} {
		got := parseLines(c.answer)
		sort.Slice(got, func(i, j int) bool { return got[i].N < got[j].N })
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}

func TestTranslateLinesCompatible(t *testing.T) {
	api := &compatAPI{reply: func(map[string]any) (int, string) {
		// line 3 was not asked for, line 2 comes twice, line 8 is blank;
		// line 7 is padded, which its original is not
		return 200, completion("stop", `{"lines":[{"n":2,"text":"Эй… {i}Эмм{/i}…"},{"n":3,"text":"Молчание."},{"n":2,"text":"Ещё раз"},{"n":8,"text":"  "},{"n":7,"text":" На Луг и обратно\n"}]}`)
	}}
	req := sampleFile
	req.Batch = []int{2, 7, 8}
	res, err := api.client(t, "test-key").TranslateLines(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	want := []Translated{{N: 2, Text: "Эй… {i}Эмм{/i}…"}, {N: 7, Text: "На Луг и обратно"}}
	if !reflect.DeepEqual(res.Lines, want) || res.Model != "some-model-2026" {
		t.Errorf("result: %+v", res)
	}

	sent := api.reqs[0]
	msgs := sent["messages"].([]any)
	system := msgs[0].(map[string]any)["content"].(string)
	user := msgs[1].(map[string]any)["content"].(string)
	if !strings.Contains(system, "Sylvie — Сильви") || !strings.HasSuffix(system, "no code fences.") {
		t.Errorf("system message:\n%s", system)
	}
	file, _, task := filePrompt(req)
	if user != file+"\n\n"+task {
		t.Errorf("user message:\n%s", user)
	}
	if sent["response_format"] == nil || sent["model"] != "some-model" {
		t.Errorf("request: model=%v response_format=%v", sent["model"], sent["response_format"])
	}

	// a space the original has at its ends is the translation's to keep
	api.reply = func(map[string]any) (int, string) {
		return 200, completion("stop", `{"lines":[{"n":8,"text":" Стой!\r\nПожалуйста. "}]}`)
	}
	res, err = api.client(t, "").TranslateLines(context.Background(), req)
	if err != nil || len(res.Lines) != 1 || res.Lines[0].Text != " Стой!\nПожалуйста. " {
		t.Errorf("padded line: %+v err=%v", res, err)
	}

	// an answer cut off at the output limit gives what it has; one with nothing is a failure
	api.reply = func(map[string]any) (int, string) {
		return 200, completion("length", `{"lines":[{"n":2,"text":"Эй…"},{"n":7,"text":"На Лу`)
	}
	res, err = api.client(t, "").TranslateLines(context.Background(), req)
	if err != nil || len(res.Lines) != 1 || res.Lines[0].N != 2 {
		t.Errorf("cut off: %+v err=%v", res, err)
	}
	for name, c := range map[string]struct {
		status int
		body   string
		kind   string
	}{
		"cut off at once":    {200, completion("length", `{"lines":[{"n":2,"te`), KindAnswer},
		"nothing asked for":  {200, completion("stop", `{"lines":[{"n":3,"text":"Молчание."}]}`), KindAnswer},
		"prose":              {200, completion("stop", `Sorry, I cannot do that.`), KindAnswer},
		"filtered":           {200, completion("content_filter", ``), KindRefused},
		"too long":           {400, `{"error":{"message":"This model's maximum context length is 65536 tokens. However, you requested 91000 tokens."}}`, KindTooLong},
		"too long, as a 413": {413, `{"error":"Request too large"}`, KindTooLong},
		"bad model":          {400, `{"error":{"message":"model not found"}}`, KindRequest},
		"rate limit":         {429, `{"error":{"message":"slow down"}}`, KindRateLimit},
		"down":               {503, `oops`, KindUnavailable},
	} {
		api.reply = func(map[string]any) (int, string) { return c.status, c.body }
		_, err := api.client(t, "").TranslateLines(context.Background(), req)
		var e *Error
		if !errors.As(err, &e) || e.Kind != c.kind {
			t.Errorf("%s: %v, want kind %s", name, err, c.kind)
		}
	}

	// a service that does not know response_format is asked again without it,
	// but not when the trouble is the size of the prompt
	api.reqs = nil
	api.reply = func(req map[string]any) (int, string) {
		if req["response_format"] != nil {
			return 400, `{"error":{"message":"unknown field response_format"}}`
		}
		return 200, completion("stop", `{"lines":[{"n":2,"text":"Эй…"}]}`)
	}
	if res, err := api.client(t, "").TranslateLines(context.Background(), req); err != nil || len(res.Lines) != 1 || len(api.reqs) != 2 {
		t.Errorf("without JSON mode: %+v err=%v, %d requests", res, err, len(api.reqs))
	}
	api.reqs = nil
	api.reply = func(map[string]any) (int, string) { return 400, `{"error":{"message":"prompt is too long"}}` }
	if _, err := api.client(t, "").TranslateLines(context.Background(), req); err == nil || len(api.reqs) != 1 {
		t.Errorf("too long: err=%v, %d requests", err, len(api.reqs))
	}

	// a run that was stopped is not a failure of the service
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := api.client(t, "").TranslateLines(ctx, req); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestTranslateLinesClaude(t *testing.T) {
	api := &fakeAPI{status: 200, body: events("end_turn", `{"lines":[{"n":2,"text":"Эй… {i}Эмм{/i}…"},{"n":7,"text":"На Луг и обратно"}]}`)}
	req := sampleFile
	req.Done = [][]Translated{{{N: 20, Text: "Раз"}}, {{N: 21, Text: "Два"}}}
	res, err := api.client(t, "").TranslateLines(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	want := []Translated{{N: 2, Text: "Эй… {i}Эмм{/i}…"}, {N: 7, Text: "На Луг и обратно"}}
	if !reflect.DeepEqual(res.Lines, want) || res.Model != "claude-opus-5-5" {
		t.Errorf("result: %+v", res)
	}

	if api.path != "/v1/messages" || api.req["stream"] != true {
		t.Errorf("path=%s stream=%v", api.path, api.req["stream"])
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

	// the prompt, in the order a run's requests share it, with a cache
	// breakpoint where each shared part ends
	system := api.req["system"].([]any)[0].(map[string]any)
	if system["cache_control"] == nil || system["text"] != fileSystemPrompt(req) {
		t.Errorf("system prompt: cache_control=%v", system["cache_control"])
	}
	file, done, task := filePrompt(req)
	blocks := api.req["messages"].([]any)[0].(map[string]any)["content"].([]any)
	wantText := []string{file, done[0], done[1], task}
	wantCached := []bool{true, false, true, false}
	if len(blocks) != len(wantText) {
		t.Fatalf("%d content blocks, want %d", len(blocks), len(wantText))
	}
	for i, b := range blocks {
		block := b.(map[string]any)
		if block["text"] != wantText[i] || (block["cache_control"] != nil) != wantCached[i] {
			t.Errorf("block %d: cached=%v\n%s", i, block["cache_control"] != nil, block["text"])
		}
	}

	// an answer cut off at max_tokens gives what it has
	api.body = events("max_tokens", `{"lines":[{"n":2,"text":"Эй…"},{"n":7,"text":"На Лу`)
	if res, err := api.client(t, "").TranslateLines(context.Background(), req); err != nil || len(res.Lines) != 1 {
		t.Errorf("cut off: %+v err=%v", res, err)
	}
	for name, c := range map[string]struct {
		status int
		body   string
		kind   string
	}{
		"refused":       {200, events("refusal", ``), KindRefused},
		"nothing":       {200, events("end_turn", `{"lines":[]}`), KindAnswer},
		"cut off early": {200, events("max_tokens", `{"lines":[{"n":2,"te`), KindAnswer},
		"too long":      {400, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 1200000 tokens > 1000000 maximum"}}`, KindTooLong},
		"bad key":       {401, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`, KindAuth},
		"overloaded":    {529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, KindUnavailable},
	} {
		api.status, api.body = c.status, c.body
		_, err := api.client(t, "").TranslateLines(context.Background(), req)
		var e *Error
		if !errors.As(err, &e) || e.Kind != c.kind {
			t.Errorf("%s: %v, want kind %s", name, err, c.kind)
		}
	}
}
