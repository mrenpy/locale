// Package llm asks a language model for translations.
//
// It is asked in two ways. For a translator at work on a line: the model gets
// the line, the lines around it, the team's notes about the game and its
// characters, and answers with a few variants for the person to pick from
// and edit (this file). And for a whole file: the model translates the lines
// that have no translation, a batch per request, each time with the file
// before it (file.go). Nothing here stores anything — that is the caller's.
//
// Two kinds of provider are supported: Claude through Anthropic's official
// SDK (claude.go), and anything that speaks the OpenAI chat-completions
// protocol — OpenAI itself, DeepSeek, Gemini, Mistral, OpenRouter, a local
// Ollama, … (openai.go). FromEnv picks one from the server's environment.
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

const maxVariants = 3

// Suggester offers translations of a line, translates lines of a file in
// bulk (see file.go), and runs two-phase translation reviews (see review.go).
type Suggester interface {
	Suggest(ctx context.Context, req Request) (*Result, error)
	TranslateLines(ctx context.Context, req FileRequest) (*FileResult, error)
	ReviewA(ctx context.Context, req ReviewARequest) (*ReviewAResult, error)
	ReviewB(ctx context.Context, req ReviewBRequest) (*ReviewBResult, error)
	// Describe names the provider and model, for the server log.
	Describe() string
}

// Character is what the team wrote about one speaker code.
type Character struct {
	Code        string
	Name        string
	Note        string
	SpeechStyle string
}

// Line is one string of the script.
type Line struct {
	Speaker     string // as written in the script: `m`, `e happy`, `"Narrator"`; "" for narration
	Text        string
	Translation string // existing translation, if any
}

// Request describes the line to translate and everything known around it.
type Request struct {
	Lang       string // target language as Ren'Py names it, e.g. "russian"
	Interface  bool   // an interface string (menu, button) rather than dialogue
	Rules      string // what the team asks of a model in every project
	GameNotes  string
	Characters []Character
	Before     []Line
	Line       Line // Translation holds the translator's current draft, if any
	After      []Line
	// Earlier holds wordings this line had before it was edited in the game,
	// with the translations the team made for them.
	Earlier []Line
	// Glossary holds the team's fixed translations of terms found in the line.
	Glossary []Term
}

// Term is a glossary entry: a name or term of the original and the
// translation the team has settled on.
type Term struct {
	Term        string
	Translation string
	Note        string
}

// Variant is one suggested translation.
type Variant struct {
	Text string `json:"text"`
	Note string `json:"note"` // what sets it apart, in a few words; may be empty
}

// Result is the model's answer.
type Result struct {
	Variants []Variant
	Model    string // the model that answered
}

// Kinds of failure, for telling the user what to do about it.
const (
	KindAuth        = "auth"        // key missing, wrong or without access
	KindRateLimit   = "rate_limit"  // 429
	KindRefused     = "refused"     // declined by a safety filter
	KindRequest     = "request"     // the API rejected the request (bad model name, …)
	KindUnavailable = "unavailable" // the API is overloaded or down
	KindNetwork     = "network"     // could not reach the API
	KindAnswer      = "answer"      // answered, but not with usable variants
	KindTooLong     = "too_long"    // the request does not fit the model's context window
)

// Error is a failed suggestion request.
type Error struct {
	Kind       string
	Detail     string
	RetryAfter time.Duration // optional wait asked for by the API (429 Retry-After)
}

func (e *Error) Error() string { return "llm: " + e.Kind + ": " + e.Detail }

// maxRetryAfter caps a provider's Retry-After header so a buggy or hostile
// response cannot stall a background job indefinitely.
const maxRetryAfter = 10 * time.Minute

// parseRetryAfter decodes an HTTP Retry-After header (delta-seconds or
// HTTP-date) relative to now. Non-positive or unparseable values return 0.
func parseRetryAfter(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	var d time.Duration
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		d = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(raw); err == nil {
		d = t.Sub(now)
		if d <= 0 {
			return 0
		}
	} else {
		return 0
	}
	return min(d, maxRetryAfter)
}

// validateBaseURL ensures an API base URL uses http or https and names a host.
func validateBaseURL(envName, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s=%q is not a valid URL: %w", envName, raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s=%q must use http or https", envName, raw)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("%s=%q must include a host", envName, raw)
	}
	return nil
}

// ---------- configuration ----------

// Base URLs of providers with an OpenAI-compatible API, so that
// LLM_PROVIDER=deepseek is enough. LLM_BASE_URL overrides them.
var presets = map[string]string{
	"openai":     "https://api.openai.com/v1",
	"deepseek":   "https://api.deepseek.com/v1",
	"gemini":     "https://generativelanguage.googleapis.com/v1beta/openai",
	"mistral":    "https://api.mistral.ai/v1",
	"groq":       "https://api.groq.com/openai/v1",
	"xai":        "https://api.x.ai/v1",
	"openrouter": "https://openrouter.ai/api/v1",
	"ollama":     "http://localhost:11434/v1",
}

// Providers lists the values LLM_PROVIDER accepts.
func Providers() []string {
	names := []string{"anthropic", "compatible"}
	for name := range presets {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// FromEnv builds the suggester the server's environment asks for. It returns
// nil when suggestions are not configured, and an error when they are
// configured wrongly — better to refuse to start than to stay silently off.
//
//	LLM_PROVIDER  anthropic (Claude), one of the presets above, or
//	              "compatible" for any other OpenAI-compatible API
//	LLM_API_KEY   the provider's key
//	LLM_MODEL     model name; required except for Claude
//	LLM_BASE_URL  API address; required for "compatible"
//	LLM_EFFORT    Claude only: low | medium | high | xhigh | max
//
// Claude also works with nothing but ANTHROPIC_API_KEY set: the Anthropic
// SDK reads its credentials itself. LOCALE_LLM=1 turns Claude on for setups
// where the SDK finds them some other way (a profile from `ant auth login`).
func FromEnv() (Suggester, error) {
	get := func(k string) string { return strings.TrimSpace(os.Getenv(k)) }
	provider := strings.ToLower(get("LLM_PROVIDER"))
	key, model, base := get("LLM_API_KEY"), get("LLM_MODEL"), get("LLM_BASE_URL")

	if provider == "" {
		switch {
		case get("ANTHROPIC_API_KEY") != "" || get("ANTHROPIC_AUTH_TOKEN") != "" || get("LOCALE_LLM") != "":
			provider = "anthropic"
		case base != "":
			provider = "compatible"
		default:
			return nil, nil
		}
	}

	switch provider {
	case "off", "none":
		return nil, nil
	case "anthropic", "claude":
		if ab := get("ANTHROPIC_BASE_URL"); ab != "" {
			if err := validateBaseURL("ANTHROPIC_BASE_URL", ab); err != nil {
				return nil, err
			}
		}
		var opts []option.RequestOption
		if key != "" && get("ANTHROPIC_API_KEY") == "" {
			opts = append(opts, option.WithAPIKey(key))
		}
		return New(model, get("LLM_EFFORT"), opts...), nil
	}

	preset, known := presets[provider]
	if !known && provider != "compatible" {
		return nil, fmt.Errorf("LLM_PROVIDER=%q is not known; use one of: %s", provider, strings.Join(Providers(), ", "))
	}
	if base == "" {
		base = preset
	}
	if base == "" {
		return nil, fmt.Errorf("LLM_PROVIDER=compatible needs LLM_BASE_URL, e.g. https://api.example.com/v1")
	}
	if err := validateBaseURL("LLM_BASE_URL", base); err != nil {
		return nil, err
	}
	if model == "" {
		return nil, fmt.Errorf("LLM_PROVIDER=%s needs LLM_MODEL: the model name as the provider's documentation spells it", provider)
	}
	return NewOpenAICompatible(base, key, model), nil
}

// ---------- prompt ----------

func systemPrompt(req Request) string {
	var b strings.Builder
	b.WriteString(`You are helping a small team translate a visual novel made with Ren'Py. A translator is looking at one line and wants suggestions for it in the target language. They will pick one and edit it by hand, so offer what a careful literary translator would write, not a word-for-word gloss.

`)
	writeLanguage(&b, req.Lang)
	b.WriteString(`The text is shown on screen in the game. Most of it is spoken dialogue: a good suggestion sounds like something this character would say, fits the lines around it, and stays consistent with what the team has already translated — names, forms of address, recurring terms. Interface strings (menus, buttons, labels) want the short, conventional wording players expect.
`)
	b.WriteString(markupRules)
	writeRules(&b, req.Rules)
	writeNotes(&b, req.GameNotes)
	writeCharacters(&b, req.Characters)

	b.WriteString(`
Answer with one to three variants. More than one is worth it only when they differ in something the translator would care about — register, tone, a different reading of an ambiguous line — so do not pad the list with near-duplicates. Give each variant a note of a few words, written in Russian for the team, saying what sets it apart; leave the note empty when there is a single variant or nothing needs saying.`)
	return b.String()
}

// The parts of a system prompt that a single line and a whole file share.

func writeLanguage(b *strings.Builder, lang string) {
	fmt.Fprintf(b, "Target language: %q. This is the name of the game's translation folder (game/tl/%s), so read it as the name of a language.\n\n", lang, lang)
}

const markupRules = `
Ren'Py markup has to come through unchanged, because the engine reads it:
- text tags in curly braces, such as {b}…{/b}, {i}, {w}, {p}, {color=#f00}…{/color};
- interpolations in square brackets, such as [name] or [player.name!t];
- printf-style placeholders such as %s and %(name)s;
- the doubled characters {{ [[ %% — they stand for a literal brace, bracket or percent sign;
- line breaks.
Keep every one of them, spelled exactly as in the original, placed where it fits the translated sentence. Do not translate what is inside them.
`

// writeRules adds what the team asks of a model in whatever game it is
// translating: typography, style, things never to do. The Ren'Py markup
// stands above it — the engine reads that — and the notes about the game
// below: they are about this game, the rules about all of them.
func writeRules(b *strings.Builder, rules string) {
	if rules = strings.TrimSpace(rules); rules != "" {
		b.WriteString("\nThe team's standing rules, the same for every game they translate. Follow them in every translation you write. If their notes about this game, below, say otherwise on some point, the notes about the game win. Ren'Py markup stays as described above whatever these rules say:\n<team_rules>\n")
		b.WriteString(rules)
		b.WriteString("\n</team_rules>\n")
	}
}

func writeNotes(b *strings.Builder, notes string) {
	if notes = strings.TrimSpace(notes); notes != "" {
		b.WriteString("\nWhat the team says about the game. Follow it:\n<game_notes>\n")
		b.WriteString(notes)
		b.WriteString("\n</game_notes>\n")
	}
}

func writeCharacters(b *strings.Builder, all []Character) {
	// sorted, so the prompt is byte-for-byte the same for every line of a project
	chars := make([]Character, 0, len(all))
	for _, c := range all {
		if c.Code != "" && (c.Name != "" || c.Note != "" || c.SpeechStyle != "") {
			chars = append(chars, c)
		}
	}
	sort.Slice(chars, func(i, j int) bool { return chars[i].Code < chars[j].Code })
	if len(chars) == 0 {
		return
	}
	b.WriteString("\nThe script names each speaker by a short code. This is who the codes are, in the team's words:\n<characters>\n")
	for _, c := range chars {
		b.WriteString(c.Code)
		b.WriteString(" — ")
		// a character a line: a description written in paragraphs is told in one
		parts := nonEmpty(c.Name, strings.Join(strings.Fields(c.Note), " "))
		if style := strings.Join(strings.Fields(c.SpeechStyle), " "); style != "" {
			parts = append(parts, "speech_style: "+style)
		}
		b.WriteString(strings.Join(parts, ". "))
		b.WriteString("\n")
	}
	b.WriteString("</characters>\n")
}

// speakerLabel is how a line's speaker is named to the model: by the name the
// team gave the character, with the code as the script writes it.
func speakerLabel(names map[string]string, speaker string) string {
	code, _, _ := strings.Cut(speaker, " ")
	if name := names[code]; name != "" {
		return name + " (" + speaker + ")"
	}
	return speaker
}

func characterNames(chars []Character) map[string]string {
	names := map[string]string{}
	for _, c := range chars {
		names[c.Code] = c.Name
	}
	return names
}

func userPrompt(req Request) string {
	names := characterNames(req.Characters)
	who := func(l Line) string {
		if l.Speaker == "" {
			return "narration"
		}
		return speakerLabel(names, l.Speaker)
	}
	context := func(b *strings.Builder, tag string, lines []Line) {
		if len(lines) == 0 {
			return
		}
		fmt.Fprintf(b, "<%s>\n", tag)
		for _, l := range lines {
			fmt.Fprintf(b, "[%s] %s\n", who(l), l.Text)
			if l.Translation != "" {
				fmt.Fprintf(b, "    translated as: %s\n", l.Translation)
			}
		}
		fmt.Fprintf(b, "</%s>\n\n", tag)
	}

	var b strings.Builder
	context(&b, "lines_before", req.Before)
	if req.Interface {
		b.WriteString("Translate this interface string:\n<line>\n")
	} else {
		fmt.Fprintf(&b, "Translate this line. Speaker: %s.\n<line>\n", who(req.Line))
	}
	b.WriteString(req.Line.Text)
	b.WriteString("\n</line>\n")
	if len(req.Glossary) > 0 {
		b.WriteString("\nThe team's glossary has these terms of the line. Use their translations, in whatever grammatical form the sentence needs unless a note says otherwise:\n<glossary>\n")
		for _, t := range req.Glossary {
			fmt.Fprintf(&b, "%s — %s", t.Term, t.Translation)
			if t.Note != "" {
				fmt.Fprintf(&b, " (%s)", t.Note)
			}
			b.WriteString("\n")
		}
		b.WriteString("</glossary>\n")
	}
	if len(req.Earlier) > 0 {
		b.WriteString("\nThe game used to word this line differently, and the team had translated that wording. Keep what still fits, so the line stays in the voice it had:\n<earlier_wording>\n")
		for _, l := range req.Earlier {
			fmt.Fprintf(&b, "%s\n    translated as: %s\n", l.Text, l.Translation)
		}
		b.WriteString("</earlier_wording>\n")
	}
	if req.Line.Translation != "" {
		b.WriteString("\nThe translator's current version — offer improvements or alternatives rather than repeating it:\n<current_translation>\n")
		b.WriteString(req.Line.Translation)
		b.WriteString("\n</current_translation>\n")
	}
	if len(req.After) > 0 {
		b.WriteString("\n")
		context(&b, "lines_after", req.After)
	}
	return strings.TrimSpace(b.String())
}

func nonEmpty(parts ...string) []string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ---------- answer ----------

// parseVariants reads `{"variants": [{"text": …, "note": …}]}`.
func parseVariants(text string) ([]Variant, error) {
	var answer struct {
		Variants []Variant `json:"variants"`
	}
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		return nil, &Error{Kind: KindAnswer, Detail: "not JSON: " + err.Error()}
	}
	return answer.Variants, nil
}

// result tidies the variants a model returned: drops empty ones and
// duplicates, keeps at most maxVariants.
func result(variants []Variant, model string) (*Result, error) {
	res := &Result{Model: model}
	seen := map[string]bool{}
	for _, v := range variants {
		v.Text = strings.ReplaceAll(v.Text, "\r\n", "\n")
		v.Note = strings.TrimSpace(v.Note)
		if strings.TrimSpace(v.Text) == "" || seen[v.Text] {
			continue
		}
		seen[v.Text] = true
		if res.Variants = append(res.Variants, v); len(res.Variants) == maxVariants {
			break
		}
	}
	if len(res.Variants) == 0 {
		return nil, &Error{Kind: KindAnswer, Detail: "no variants"}
	}
	return res, nil
}
