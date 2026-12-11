package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Translating a file.
//
// Here the model is not advising a translator about one line: it translates
// the untranslated lines of a file itself, a batch per request, and what it
// writes is stored as a draft for people to check. So that a line is
// translated as part of its scene, every request carries the project's whole
// context — the team's notes, the characters, the glossary — and the whole
// file, with the translations it already has.
//
// A run over a file is many requests, and they are built to share a prefix:
// instructions, then the file as it was when the run began, then what the run
// has translated so far, which only grows. Only the tail — the lines asked
// for now — differs. Providers that cache prompts by prefix (Claude with the
// markers set in claude.go; OpenAI, DeepSeek and others on their own) then
// charge the file once, not once per batch.

// FileLine is one string of a file as the model is shown it.
type FileLine struct {
	N           int    // the string's number in the project; answers refer to lines by it
	Speaker     string // as written in the script: `m`, `e happy`; "" for narration
	Text        string
	Translation string // what the team already has; "" if nothing
	Interface   bool   // an interface string (menu, button) rather than dialogue
}

// Translated is one line as the model translated it.
type Translated struct {
	N    int
	Text string
}

// FileRequest asks for translations of some lines of a file.
type FileRequest struct {
	Lang       string // target language as Ren'Py names it, e.g. "russian"
	Rules      string // what the team asks of a model in every project
	GameNotes  string
	Characters []Character
	Glossary   []Term // the whole glossary of the language
	File       string // name of the file, e.g. "script.rpy"
	// Lines is the file in script order. To keep the prefix of a run's
	// requests the same, pass it as it was when the run began and report what
	// the run has done since in Done.
	Lines []FileLine
	// Excerpt says that Lines is a part of the file — one too large to show
	// whole — around the lines asked for.
	Excerpt bool
	// Done is what earlier requests of this run translated, a batch each, in
	// the order they were made.
	Done [][]Translated
	// Batch holds the numbers of the lines to translate now. All of them are
	// among Lines.
	Batch []int
}

// FileResult is the model's answer: translations of lines of the batch. Some
// may be missing — the model skipped them, or its answer was cut short.
type FileResult struct {
	Lines []Translated
	Model string
}

// EvalPromptTokens estimates how many tokens the variable project context in
// fileSystemPrompt (team rules, game notes, characters and glossary) adds to a
// FileRequest, using the same ~3 bytes/token rule of thumb as web.lineCost.
// Returns 0 when none of those fields are populated so bare requests keep their
// full line budget.
func EvalPromptTokens(req FileRequest) int {
	n := len(strings.TrimSpace(req.Rules)) + len(strings.TrimSpace(req.GameNotes))
	items := 0
	for _, c := range req.Characters {
		if c.Code != "" && (c.Name != "" || c.Note != "" || c.SpeechStyle != "") {
			n += len(c.Code) + len(c.Name) + len(c.Note) + len(c.SpeechStyle)
			items++
		}
	}
	for _, t := range req.Glossary {
		n += len(t.Term) + len(t.Translation) + len(t.Note)
		items++
	}
	if n == 0 {
		return 0
	}
	return n/3 + items*6
}

// ---------- prompt ----------

func fileSystemPrompt(req FileRequest) string {
	var b strings.Builder
	b.WriteString(`You are translating a visual novel made with Ren'Py for a small team. They give you a file of the game's script and ask for its lines a batch at a time. What you write goes into the game as a draft that a translator will read and correct later, so write what a careful literary translator would: natural speech in the target language, not a word-for-word gloss.

`)
	writeLanguage(&b, req.Lang)
	b.WriteString(`The text is shown on screen in the game. Most of it is spoken dialogue: a good translation sounds like something this character would say, fits the lines around it, and stays consistent with what is already translated — names, forms of address, recurring terms. Interface strings (menus, buttons, labels) want the short, conventional wording players expect.
`)
	b.WriteString(markupRules)
	writeRules(&b, req.Rules)
	writeNotes(&b, req.GameNotes)
	writeCharacters(&b, req.Characters)

	if len(req.Glossary) > 0 {
		b.WriteString("\nThe team's glossary: names and terms with the translations they have settled on. Use them wherever the term occurs, in whatever grammatical form the sentence needs unless a note says otherwise:\n<glossary>\n")
		for _, t := range req.Glossary {
			fmt.Fprintf(&b, "%s — %s", t.Term, t.Translation)
			if t.Note != "" {
				fmt.Fprintf(&b, " (%s)", t.Note)
			}
			b.WriteString("\n")
		}
		b.WriteString("</glossary>\n")
	}

	b.WriteString(`
How the work goes:
- The file is given one line of the game per row, each row a JSON object: "n" is the line's number, "who" the speaker (absent for narration), "ui": true marks an interface string, "text" is the original, and "tr" is the translation the team already has, where there is one.
- Read the whole file before you translate: who is talking to whom, how they address each other, what the scene is about, what comes later. Keep names, forms of address and recurring terms as they are in the existing translations, and the same from one batch to the next.
- Translate only the lines you are asked for. Each is one string of the game: never merge two lines, split one, or move words from one into another, even when a sentence runs across them.
- Answer with a JSON object {"lines": [{"n": 12, "text": "…"}]}: one entry for every line asked for, in the order asked, "n" being the line's number and "text" its translation.`)
	return b.String()
}

// filePrompt returns the user message of a request in parts: the file, then
// what the run has translated so far (a part per earlier batch), then the
// lines to translate now. Of two requests of one run, the later one's parts
// begin with all of the earlier one's but its last.
func filePrompt(req FileRequest) (file string, done []string, task string) {
	names := characterNames(req.Characters)
	row := func(b *strings.Builder, l FileLine, withTranslation bool) {
		r := fileRow{N: l.N, UI: l.Interface, Text: l.Text}
		if l.Speaker != "" {
			r.Who = speakerLabel(names, l.Speaker)
		}
		if withTranslation {
			r.Tr = l.Translation
		}
		b.WriteString(compactJSON(r))
		b.WriteString("\n")
	}

	var b strings.Builder
	if req.Excerpt {
		fmt.Fprintf(&b, "The file is %s. It is too long to show whole; this is the part of it around the lines you will be asked for:\n<file>\n", req.File)
	} else {
		fmt.Fprintf(&b, "The file is %s. All of it:\n<file>\n", req.File)
	}
	byN := make(map[int]FileLine, len(req.Lines))
	for _, l := range req.Lines {
		byN[l.N] = l
		row(&b, l, true)
	}
	b.WriteString("</file>")
	file = b.String()

	for _, batch := range req.Done {
		b.Reset()
		b.WriteString("You have already translated these lines of it:\n<translated>\n")
		for _, t := range batch {
			b.WriteString(compactJSON(doneRow{N: t.N, Tr: t.Text}))
			b.WriteString("\n")
		}
		b.WriteString("</translated>")
		done = append(done, b.String())
	}

	b.Reset()
	b.WriteString("Now translate these lines:\n<translate>\n")
	for _, n := range req.Batch {
		if l, ok := byN[n]; ok {
			row(&b, l, false)
		}
	}
	b.WriteString("</translate>")
	return file, done, b.String()
}

type fileRow struct {
	N    int    `json:"n"`
	Who  string `json:"who,omitempty"`
	UI   bool   `json:"ui,omitempty"`
	Text string `json:"text"`
	Tr   string `json:"tr,omitempty"`
}

type doneRow struct {
	N  int    `json:"n"`
	Tr string `json:"tr"`
}

// compactJSON is json.Marshal without the escaping of < > & meant for HTML:
// the model should see Ren'Py's text as it is written.
func compactJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "{}"
	}
	return strings.TrimRight(buf.String(), "\n")
}

// ---------- answer ----------

// answerLine is an entry of the answer. Models asked for JSON without a
// schema to hold them to vary the names; the common ones are accepted.
type answerLine struct {
	N           json.RawMessage `json:"n"`
	Text        *string         `json:"text"`
	Tr          *string         `json:"tr"`
	Translation *string         `json:"translation"`
}

func (a answerLine) line() (Translated, bool) {
	var n int
	if err := json.Unmarshal(a.N, &n); err != nil {
		var s string // "12" instead of 12
		if json.Unmarshal(a.N, &s) != nil {
			return Translated{}, false
		}
		if n, err = strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(s), "#")); err != nil {
			return Translated{}, false
		}
	}
	for _, text := range []*string{a.Text, a.Tr, a.Translation} {
		if text != nil {
			return Translated{N: n, Text: *text}, true
		}
	}
	return Translated{}, false
}

// reLineStart finds where an entry of the answer begins, for reading what is
// left of an answer that is not valid JSON as a whole.
var reLineStart = regexp.MustCompile(`\{\s*"n"\s*:`)

// parseLines reads the translations out of a model's answer. The answer
// should be {"lines": [{"n": …, "text": …}]}; a bare list of such entries and
// an object of number → text are understood as well. From an answer that was
// cut off, or is otherwise broken, the entries that are whole are taken.
func parseLines(text string) []Translated {
	text = strings.TrimSpace(reThink.ReplaceAllString(text, ""))
	if m := reFence.FindStringSubmatch(text); m != nil {
		text = m[1]
	}
	start, end := strings.IndexAny(text, "{["), strings.LastIndexAny(text, "}]")
	if start < 0 {
		return nil
	}
	if end > start {
		doc := []byte(text[start : end+1])
		var entries []answerLine
		var obj struct {
			Lines        []answerLine `json:"lines"`
			Translations []answerLine `json:"translations"`
		}
		var byNumber map[string]string
		switch {
		case json.Unmarshal(doc, &obj) == nil && (obj.Lines != nil || obj.Translations != nil):
			entries = append(obj.Lines, obj.Translations...)
		case json.Unmarshal(doc, &entries) == nil:
		case json.Unmarshal(doc, &byNumber) == nil:
			var out []Translated
			for key, tr := range byNumber {
				if n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(key), "#")); err == nil {
					out = append(out, Translated{N: n, Text: tr})
				}
			}
			return out
		default:
			entries = nil
		}
		if entries != nil {
			var out []Translated
			for _, e := range entries {
				if l, ok := e.line(); ok {
					out = append(out, l)
				}
			}
			return out
		}
	}

	// not JSON as a whole: read the entries one by one, as far as they go
	var out []Translated
	for _, loc := range reLineStart.FindAllStringIndex(text, -1) {
		var e answerLine
		if json.NewDecoder(strings.NewReader(text[loc[0]:])).Decode(&e) != nil {
			continue
		}
		if l, ok := e.line(); ok {
			out = append(out, l)
		}
	}
	return out
}

// fileResult reads a model's answer and keeps of it what was asked for: lines
// of the batch, each once, with a translation that is not blank. cutOff says
// the answer stopped before its end, which explains an empty one. An answer
// with nothing to keep is quoted in the error, for the server log.
func fileResult(answer string, req FileRequest, model string, cutOff bool) (*FileResult, error) {
	lines := parseLines(answer)
	source := make(map[int]string, len(req.Lines))
	for _, l := range req.Lines {
		source[l.N] = l.Text
	}
	asked := make(map[int]bool, len(req.Batch))
	for _, n := range req.Batch {
		asked[n] = true
	}
	res := &FileResult{Model: model}
	for _, l := range lines {
		if !asked[l.N] {
			continue // not asked for, or given twice
		}
		l.Text = strings.ReplaceAll(l.Text, "\r\n", "\n")
		if strings.TrimSpace(l.Text) == "" {
			continue
		}
		// models pad their answers; the original says whether a space at
		// either end belongs there
		if src := source[l.N]; src == strings.TrimSpace(src) {
			l.Text = strings.TrimSpace(l.Text)
		}
		asked[l.N] = false
		res.Lines = append(res.Lines, l)
	}
	if len(res.Lines) == 0 {
		detail := "no translations in the answer: "
		if cutOff {
			detail = "the answer was cut off: "
		}
		return nil, &Error{Kind: KindAnswer, Detail: detail + clipBytes([]byte(answer), 300)}
	}
	return res, nil
}

// tooLong tells a request the API rejected for its size from other rejected
// requests, by what the API said: services word it differently, and none has
// a code for it that the others share.
func tooLong(status int, detail string) bool {
	if status != 400 && status != 413 && status != 422 {
		return false
	}
	detail = strings.ToLower(detail)
	for _, phrase := range []string{
		"context length", "context_length", "context window", "maximum context", "context size",
		"too many tokens", "token limit", "too long", "too large", "reduce the length", "exceeds the maximum",
	} {
		if strings.Contains(detail, phrase) {
			return true
		}
	}
	return false
}
