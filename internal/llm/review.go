package llm

import (
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
)

// Two-phase LLM review of existing translations.
//
// Phase A (blind read) evaluates target-language lines without ever seeing
// the source text or glossary, flagging lines that sound wrong or unnatural
// to a native speaker. Phase B then compares each flagged line against its
// original source text, surrounding dialogue, character descriptions and
// matching glossary terms to either propose a targeted fix or dismiss the
// flag as a false_positive.

// ReviewUntranslated stands in for untranslated neighbor lines in review
// prompts so the model sees scene gaps without leaking source text.
const ReviewUntranslated = "[не переведено]"

// GlossaryTerm is a glossary entry supplied to Phase B.
type GlossaryTerm = Term

// ReviewLine is one target-language line shown to the review model.
// It intentionally carries no source text.
type ReviewLine struct {
	N    int    `json:"n,omitempty"`
	Who  string `json:"who,omitempty"` // speaker as displayed (Name (code) or "")
	UI   string `json:"ui,omitempty"`  // "say" | "string"
	Text string `json:"text"`          // target language text; "" -> "[не переведено]"
}

// ReviewCandidate is one Phase A finding fed into Phase B together with its
// source text and nearby dialogue.
type ReviewCandidate struct {
	N           int
	Who         string
	UI          string
	SourceText  string // original text — Phase B only, Phase A must never receive this
	CurrentText string // current target translation
	Reason      string // reason produced by Phase A
	Before      []ReviewLine
	After       []ReviewLine
}

// ReviewARequest asks Phase A to blind-read a batch of translated lines.
// By construction it holds no source text, no glossary and no machine flag.
type ReviewARequest struct {
	Lang            string               // target language name
	Rules           string               // db.SettingModelRules
	GameNotes       string               // projects.notes
	Characters      []Character          // Code, Name, Note, SpeechStyle
	IncludeApproved bool                 // only affects surrounding text selection, not prompt logic
	Before          []ReviewLine         // up to 2 surrounding lines before Batch (context only)
	Batch           []ReviewLine         // lines to evaluate
	After           []ReviewLine         // up to 1 surrounding line after Batch (context only)
	Between         map[int][]ReviewLine // optional context-only lines immediately after Batch[i]
}

// ReviewAFinding is one line flagged by Phase A.
type ReviewAFinding struct {
	N        int
	Category string // self_reference | non_idiomatic | register_mismatch | grammar | ambiguity | continuity | other
	Reason   string // 1-3 short sentences explaining why the line was flagged
}

// ReviewAResult is the model's answer to a Phase A batch.
type ReviewAResult struct {
	Findings []ReviewAFinding
	Model    string
}

// ReviewBRequest asks Phase B to check flagged lines against their source text.
type ReviewBRequest struct {
	Lang       string
	Rules      string
	GameNotes  string
	Characters []Character
	Glossary   []GlossaryTerm
	Batch      []ReviewCandidate
}

// ReviewBResultItem is Phase B's decision for one candidate.
type ReviewBResultItem struct {
	N          int
	Verdict    string // "fix" | "false_positive"
	Suggestion string // required when Verdict == "fix"
	Rationale  string // required in both cases
	Category   string // optionally refines Phase A category
}

// ReviewBResult is the model's answer to a Phase B batch.
type ReviewBResult struct {
	Results []ReviewBResultItem
	Model   string
}

// Valid Phase A / Phase B categories.
var reviewCategories = map[string]bool{
	"self_reference":    true,
	"non_idiomatic":     true,
	"register_mismatch": true,
	"grammar":           true,
	"ambiguity":         true,
	"continuity":        true,
}

func normalizeReviewCategory(raw string, allowEmpty bool) string {
	c := strings.ToLower(strings.TrimSpace(raw))
	if c == "" && allowEmpty {
		return ""
	}
	if reviewCategories[c] {
		return c
	}
	return "other"
}

// ---------- prompts ----------

// reviewAPrompt and reviewBPrompt are typological and language-agnostic: no
// examples in any specific language pair.
const reviewAPrompt = `You are a native-level editor of {target_language}. The text you receive is already translated; you do NOT see the source text. Your job is to catch lines that would read as wrong or unnatural to a native speaker, or that do not connect with the surrounding dialogue.

For each line in <batch>, decide: does it read naturally and correctly as spontaneous {target_language} speech for this speaker in this scene?

Flag a line ONLY if it falls into one of these categories. Categories are language-agnostic:

self_reference — the way the speaker refers to themselves (person, gender, formality) does not match the speaker's declared speech_style, or the grammatical norm of {target_language} for that register. Do NOT flag if the deviation matches the declared speech_style (for example, a character whose declared style uses a non-standard person or formality).

non_idiomatic — grammatically valid but reads as carried over from another language; a native {target_language} speaker would not say it this way in this situation.

register_mismatch — the word or construction is marked for a register that does not match the speaker and the scene (overly formal/administrative in casual speech, or the reverse).

grammar — agreement, case, tense, word order, or any other grammatical error in {target_language}.

ambiguity — unclear subject, unclear pronoun referent, or the meaning is lost without the source.

continuity — the line does not connect with the surrounding lines: a reply does not answer the question, a reaction does not fit the previous line.

Do NOT flag:
stylistic preferences, line length, punctuation (unless it changes meaning), or personal taste.

Context:
The surrounding lines (in <context_before>, <context_after>, or marked "context": true) are provided for scene context only — NEVER flag context lines, only lines with an "n" index inside <batch>.
Lines marked [не переведено] in the target language have not been translated yet — do not treat the gap as an error.
Speaker descriptions (name, note, speech_style) are team metadata, not source text; they may be written in any language.

This translation is already high quality. Be conservative: prefer missing a borderline case over creating a false flag. If in doubt, do not flag.

Return JSON:
{"findings":[{"n":<batch index>,"category":"<one of above>","reason":"<1-3 short sentences>"}]}
If nothing is worth flagging, return {"findings":[]}.`

const reviewBPrompt = `You are checking flagged lines against their source text. A blind read of the target text flagged each line; your job is to decide whether the concern is real and, if so, propose a fix.

For each candidate you will see:
- the current translation in {target_language}
- the source text
- the reason the blind read flagged it
- the speaker description and nearby lines for context

Decide:
- If the current translation is correct and natural: return verdict="false_positive" with a short rationale.
- If there is a real problem: return verdict="fix" with a suggestion that fixes specifically what was flagged, keeps the meaning of the source, matches the speaker's declared style, and is close in length and tone to the current translation. Do not rewrite the line for stylistic preference alone.

Preserve any markup, tags, or variables exactly — do not translate or alter them. If the current translation contains markup, the suggestion must contain identical markup.

The current translation is good on the whole. Prefer false_positive unless the problem is genuine.

Return JSON:
{"results":[{"n":<index>,"verdict":"fix"|"false_positive","suggestion":"<target-language text; empty for false_positive>","rationale":"<1-3 short sentences>","category":"<optional, one of: self_reference, non_idiomatic, register_mismatch, grammar, ambiguity, continuity>"}]}`

func reviewASystemPrompt(req ReviewARequest) string {
	var b strings.Builder
	b.WriteString(strings.ReplaceAll(reviewAPrompt, "{target_language}", req.Lang))
	b.WriteString("\n")
	b.WriteString(markupRules)
	writeRules(&b, req.Rules)
	writeNotes(&b, req.GameNotes)
	writeCharacters(&b, req.Characters)
	return b.String()
}

func reviewBSystemPrompt(req ReviewBRequest) string {
	var b strings.Builder
	b.WriteString(strings.ReplaceAll(reviewBPrompt, "{target_language}", req.Lang))
	b.WriteString("\n")
	b.WriteString(markupRules)
	writeRules(&b, req.Rules)
	writeNotes(&b, req.GameNotes)
	writeCharacters(&b, req.Characters)
	if len(req.Glossary) > 0 {
		b.WriteString("\nThe team's glossary for terms occurring in these lines. Use their translations unless a note says otherwise:\n<glossary>\n")
		for _, t := range req.Glossary {
			fmt.Fprintf(&b, "%s — %s", t.Term, t.Translation)
			if t.Note != "" {
				fmt.Fprintf(&b, " (%s)", t.Note)
			}
			b.WriteString("\n")
		}
		b.WriteString("</glossary>\n")
	}
	return b.String()
}

type reviewContextRow struct {
	Context bool   `json:"context"`
	Who     string `json:"who,omitempty"`
	UI      string `json:"ui,omitempty"`
	Text    string `json:"text"`
}

func normReviewText(text string) string {
	if strings.TrimSpace(text) == "" {
		return ReviewUntranslated
	}
	return text
}

func reviewAUserPrompt(req ReviewARequest) string {
	var b strings.Builder
	writeCtxLine := func(l ReviewLine) {
		b.WriteString(compactJSON(reviewContextRow{
			Context: true,
			Who:     l.Who,
			UI:      l.UI,
			Text:    normReviewText(l.Text),
		}))
		b.WriteString("\n")
	}
	if len(req.Before) > 0 {
		b.WriteString("Surrounding lines before this batch (context only, do not flag):\n<context_before>\n")
		for _, l := range req.Before {
			writeCtxLine(l)
		}
		b.WriteString("</context_before>\n\n")
	}
	b.WriteString("Evaluate these lines:\n<batch>\n")
	for i, l := range req.Batch {
		l.Text = normReviewText(l.Text)
		b.WriteString(compactJSON(l))
		b.WriteString("\n")
		for _, mid := range req.Between[i] {
			writeCtxLine(mid)
		}
	}
	b.WriteString("</batch>")
	if len(req.After) > 0 {
		b.WriteString("\n\nSurrounding lines after this batch (context only, do not flag):\n<context_after>\n")
		for _, l := range req.After {
			writeCtxLine(l)
		}
		b.WriteString("</context_after>")
	}
	return b.String()
}

type reviewBCandidateRow struct {
	N           int                `json:"n"`
	Who         string             `json:"who,omitempty"`
	UI          string             `json:"ui,omitempty"`
	SourceText  string             `json:"source_text"`
	CurrentText string             `json:"current_translation"`
	Reason      string             `json:"flagged_reason"`
	Before      []reviewContextRow `json:"before,omitempty"`
	After       []reviewContextRow `json:"after,omitempty"`
}

func reviewBUserPrompt(req ReviewBRequest) string {
	toCtx := func(lines []ReviewLine) []reviewContextRow {
		if len(lines) == 0 {
			return nil
		}
		out := make([]reviewContextRow, len(lines))
		for i, l := range lines {
			out[i] = reviewContextRow{
				Context: true,
				Who:     l.Who,
				UI:      l.UI,
				Text:    normReviewText(l.Text),
			}
		}
		return out
	}
	var b strings.Builder
	b.WriteString("Check these flagged lines against their source text:\n<candidates>\n")
	for _, c := range req.Batch {
		row := reviewBCandidateRow{
			N:           c.N,
			Who:         c.Who,
			UI:          c.UI,
			SourceText:  c.SourceText,
			CurrentText: c.CurrentText,
			Reason:      c.Reason,
			Before:      toCtx(c.Before),
			After:       toCtx(c.After),
		}
		b.WriteString(compactJSON(row))
		b.WriteString("\n")
	}
	b.WriteString("</candidates>")
	return b.String()
}

// ---------- parsers ----------

var reAnyFence = regexp.MustCompile("(?s)```[a-zA-Z]*\\s*(.*?)\\s*```")

// stripModelWrapper removes reasoning tags and extracts fenced code content if present.
func stripModelWrapper(raw string) string {
	text := strings.TrimSpace(reThink.ReplaceAllString(raw, ""))
	if m := reAnyFence.FindStringSubmatch(text); m != nil {
		text = strings.TrimSpace(m[1])
	}
	return text
}

func parseFlexInt(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var n int
	if err := json.Unmarshal(raw, &n); err == nil {
		return n, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(s), "#"))
	return n, err == nil
}

type rawReviewAFinding struct {
	N        json.RawMessage `json:"n"`
	Category string          `json:"category"`
	Reason   string          `json:"reason"`
}

// reviewAFromJSON parses Phase A's JSON answer tolerantly. Bare JSON,
// fenced blocks and prose prefixes are accepted; out-of-range indices are
// skipped; unknown categories fall back to "other". An empty findings list is
// valid.
func reviewAFromJSON(raw string, batch []ReviewLine) (*ReviewAResult, error) {
	text := stripModelWrapper(raw)
	start, end := strings.IndexAny(text, "{["), strings.LastIndexAny(text, "}]")
	if start < 0 {
		return nil, &Error{Kind: KindAnswer, Detail: "no JSON in review_a answer: " + clipBytes([]byte(raw), 300)}
	}

	var entries []rawReviewAFinding
	parsed := false
	if end > start {
		doc := []byte(text[start : end+1])
		var obj struct {
			Findings []rawReviewAFinding `json:"findings"`
		}
		switch {
		case json.Unmarshal(doc, &obj) == nil && obj.Findings != nil:
			entries = obj.Findings
			parsed = true
		case json.Unmarshal(doc, &entries) == nil:
			parsed = true
		}
	}
	if !parsed {
		// Recover complete objects from a truncated or noisy JSON answer.
		for _, loc := range reLineStart.FindAllStringIndex(text, -1) {
			var e rawReviewAFinding
			if json.NewDecoder(strings.NewReader(text[loc[0]:])).Decode(&e) == nil {
				entries = append(entries, e)
				parsed = true
			}
		}
	}
	if !parsed {
		return nil, &Error{Kind: KindAnswer, Detail: "malformed JSON in review_a answer: " + clipBytes([]byte(raw), 300)}
	}

	allowed := make(map[int]bool, len(batch))
	for _, l := range batch {
		allowed[l.N] = true
	}
	res := &ReviewAResult{}
	for _, e := range entries {
		n, ok := parseFlexInt(e.N)
		if !ok || !allowed[n] {
			continue
		}
		allowed[n] = false // deduplicate by batch index
		res.Findings = append(res.Findings, ReviewAFinding{
			N:        n,
			Category: normalizeReviewCategory(e.Category, false),
			Reason:   strings.TrimSpace(strings.ReplaceAll(e.Reason, "\r\n", "\n")),
		})
	}
	return res, nil
}

type rawReviewBItem struct {
	N          json.RawMessage `json:"n"`
	Verdict    string          `json:"verdict"`
	Suggestion string          `json:"suggestion"`
	Rationale  string          `json:"rationale"`
	Category   string          `json:"category"`
}

func normalizeReviewVerdict(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "fix" {
		return "fix"
	}
	collapsed := strings.NewReplacer("_", "", "-", "", " ", "").Replace(v)
	if collapsed == "falsepositive" {
		return "false_positive"
	}
	return ""
}

// reviewBFromJSON parses Phase B's JSON answer tolerantly. Out-of-range
// indices, unrecognized verdicts and "fix" verdicts with an empty suggestion
// are skipped (and logged) rather than failing the whole batch.
func reviewBFromJSON(raw string, batch []ReviewCandidate) (*ReviewBResult, error) {
	text := stripModelWrapper(raw)
	start, end := strings.IndexAny(text, "{["), strings.LastIndexAny(text, "}]")
	if start < 0 {
		return nil, &Error{Kind: KindAnswer, Detail: "no JSON in review_b answer: " + clipBytes([]byte(raw), 300)}
	}

	var entries []rawReviewBItem
	parsed := false
	if end > start {
		doc := []byte(text[start : end+1])
		var obj struct {
			Results []rawReviewBItem `json:"results"`
		}
		switch {
		case json.Unmarshal(doc, &obj) == nil && obj.Results != nil:
			entries = obj.Results
			parsed = true
		case json.Unmarshal(doc, &entries) == nil:
			parsed = true
		}
	}
	if !parsed {
		for _, loc := range reLineStart.FindAllStringIndex(text, -1) {
			var e rawReviewBItem
			if json.NewDecoder(strings.NewReader(text[loc[0]:])).Decode(&e) == nil {
				entries = append(entries, e)
				parsed = true
			}
		}
	}
	if !parsed {
		return nil, &Error{Kind: KindAnswer, Detail: "malformed JSON in review_b answer: " + clipBytes([]byte(raw), 300)}
	}

	allowed := make(map[int]bool, len(batch))
	for _, c := range batch {
		allowed[c.N] = true
	}
	res := &ReviewBResult{}
	for _, e := range entries {
		n, ok := parseFlexInt(e.N)
		if !ok || !allowed[n] {
			continue
		}
		verdict := normalizeReviewVerdict(e.Verdict)
		if verdict == "" {
			log.Printf("llm review_b: n=%d unknown verdict %q, skipping", n, e.Verdict)
			continue
		}
		sug := strings.ReplaceAll(e.Suggestion, "\r\n", "\n")
		if verdict == "fix" && strings.TrimSpace(sug) == "" {
			log.Printf("llm review_b: n=%d verdict=fix with empty suggestion, skipping", n)
			continue
		}
		if verdict == "false_positive" {
			sug = ""
		}
		allowed[n] = false // deduplicate by batch index
		res.Results = append(res.Results, ReviewBResultItem{
			N:          n,
			Verdict:    verdict,
			Suggestion: sug,
			Rationale:  strings.TrimSpace(strings.ReplaceAll(e.Rationale, "\r\n", "\n")),
			Category:   normalizeReviewCategory(e.Category, true),
		})
	}
	return res, nil
}
