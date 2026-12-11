package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// OpenAICompatible asks any service that speaks the OpenAI chat-completions
// protocol: POST {base}/chat/completions with a bearer key. That covers
// OpenAI, DeepSeek, Gemini's compatibility endpoint, Mistral, Groq, xAI,
// OpenRouter and local servers such as Ollama or LM Studio.
//
// These services differ in what they accept beyond the basics, so the request
// carries only the model and the messages, plus a request for JSON that is
// dropped if the service objects to it.
type OpenAICompatible struct {
	base  string
	key   string
	model string
	http  *http.Client
}

var errCrossHostRedirect = errors.New("cross-host redirect refused")

// checkSameHostRedirect keeps API calls and bearer keys on the configured host:
// cross-host redirects, cross-port redirects and HTTPS->HTTP downgrades are
// refused.
func checkSameHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return fmt.Errorf("%w: scheme %q", errCrossHostRedirect, req.URL.Scheme)
	}
	if len(via) == 0 {
		return nil
	}
	orig := via[0].URL
	if orig.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("%w: downgrade from https to %s", errCrossHostRedirect, req.URL.Scheme)
	}
	if !strings.EqualFold(orig.Hostname(), req.URL.Hostname()) {
		return fmt.Errorf("%w: %s -> %s", errCrossHostRedirect, orig.Host, req.URL.Host)
	}
	origPort, nextPort := effectivePort(orig), effectivePort(req.URL)
	if origPort != nextPort && !(orig.Scheme == "http" && origPort == "80" && req.URL.Scheme == "https" && nextPort == "443") {
		return fmt.Errorf("%w: %s -> %s", errCrossHostRedirect, orig.Host, req.URL.Host)
	}
	return nil
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// NewOpenAICompatible returns a client for the API at base, e.g.
// "https://api.deepseek.com/v1". key may be empty for local servers.
func NewOpenAICompatible(base, key, model string) *OpenAICompatible {
	return &OpenAICompatible{
		base:  strings.TrimRight(base, "/"),
		key:   key,
		model: model,
		http:  &http.Client{CheckRedirect: checkSameHostRedirect},
	}
}

func (c *OpenAICompatible) Describe() string {
	host := c.base
	if u, err := url.Parse(c.base); err == nil && u.Host != "" {
		host = u.Host
	}
	return "openai-compatible at " + host + ", " + c.model
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model          string            `json:"model"`
	Messages       []chatMessage     `json:"messages"`
	ResponseFormat map[string]string `json:"response_format,omitempty"`
}

type chatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content json.RawMessage `json:"content"` // a string, or a list of {type, text} parts
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// Without a schema to hold the model to, the shape is spelled out.
const jsonInstruction = `

Reply with a single JSON object and nothing else — no explanations, no code fences — in this shape:
{"variants": [{"text": "the translation", "note": "what sets it apart, or an empty string"}]}`

// Suggest asks for translation variants of req.Line.
func (c *OpenAICompatible) Suggest(ctx context.Context, req Request) (*Result, error) {
	body := chatRequest{
		Model: c.model,
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt(req) + jsonInstruction},
			{Role: "user", Content: userPrompt(req)},
		},
		ResponseFormat: map[string]string{"type": "json_object"},
	}
	status, raw, retryAfter, err := c.post(ctx, body)
	if err == nil && (status == 400 || status == 422) && !tooLong(status, errorMessage(raw)) {
		// some services do not know response_format; the prompt asks for JSON anyway
		body.ResponseFormat = nil
		status, raw, retryAfter, err = c.post(ctx, body)
	}
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		detail := fmt.Sprintf("HTTP %d: %s", status, errorMessage(raw))
		if tooLong(status, detail) {
			return nil, &Error{Kind: KindTooLong, Detail: detail}
		}
		return nil, &Error{Kind: kindOfStatus(status), Detail: detail, RetryAfter: retryAfter}
	}

	var resp chatResponse
	if err := json.Unmarshal(raw, &resp); err != nil || len(resp.Choices) == 0 {
		return nil, &Error{Kind: KindAnswer, Detail: "unexpected response: " + clipBytes(raw, 200)}
	}
	choice := resp.Choices[0]
	switch choice.FinishReason {
	case "content_filter":
		return nil, &Error{Kind: KindRefused, Detail: "content_filter"}
	case "length":
		return nil, &Error{Kind: KindAnswer, Detail: "the answer was cut off"}
	}
	variants, err := looseVariants(messageText(choice.Message.Content))
	if err != nil {
		return nil, err
	}
	model := resp.Model
	if model == "" {
		model = c.model
	}
	return result(variants, model)
}

// The same for a batch of lines.
const linesInstruction = `

Reply with that JSON object and nothing else — no explanations, no code fences.`

// TranslateLines translates the lines of req.Batch, with the whole file as
// context. See file.go.
func (c *OpenAICompatible) TranslateLines(ctx context.Context, req FileRequest) (*FileResult, error) {
	file, done, task := filePrompt(req)
	parts := append(append([]string{file}, done...), task)
	body := chatRequest{
		Model: c.model,
		Messages: []chatMessage{
			{Role: "system", Content: fileSystemPrompt(req) + linesInstruction},
			// one message that grows at its end from request to request: what
			// services that cache prompts by prefix need
			{Role: "user", Content: strings.Join(parts, "\n\n")},
		},
		ResponseFormat: map[string]string{"type": "json_object"},
	}
	status, raw, retryAfter, err := c.post(ctx, body)
	if err == nil && (status == 400 || status == 422) && !tooLong(status, errorMessage(raw)) {
		// some services do not know response_format; the prompt asks for JSON anyway
		body.ResponseFormat = nil
		status, raw, retryAfter, err = c.post(ctx, body)
	}
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		detail := fmt.Sprintf("HTTP %d: %s", status, errorMessage(raw))
		if tooLong(status, detail) {
			return nil, &Error{Kind: KindTooLong, Detail: detail}
		}
		return nil, &Error{Kind: kindOfStatus(status), Detail: detail, RetryAfter: retryAfter}
	}

	var resp chatResponse
	if err := json.Unmarshal(raw, &resp); err != nil || len(resp.Choices) == 0 {
		return nil, &Error{Kind: KindAnswer, Detail: "unexpected response: " + clipBytes(raw, 200)}
	}
	choice := resp.Choices[0]
	if choice.FinishReason == "content_filter" {
		return nil, &Error{Kind: KindRefused, Detail: "content_filter"}
	}
	model := resp.Model
	if model == "" {
		model = c.model
	}
	// an answer cut off at the model's output limit still has whole lines in it
	return fileResult(messageText(choice.Message.Content), req, model, choice.FinishReason == "length")
}

// chatJSON sends a chat-completions request asking for a JSON object, dropping
// response_format on 400/422 if the service does not support it.
func (c *OpenAICompatible) chatJSON(ctx context.Context, system, user string) (text, model string, err error) {
	body := chatRequest{
		Model: c.model,
		Messages: []chatMessage{
			{Role: "system", Content: system + linesInstruction},
			{Role: "user", Content: user},
		},
		ResponseFormat: map[string]string{"type": "json_object"},
	}
	status, raw, retryAfter, err := c.post(ctx, body)
	if err == nil && (status == 400 || status == 422) && !tooLong(status, errorMessage(raw)) {
		body.ResponseFormat = nil
		status, raw, retryAfter, err = c.post(ctx, body)
	}
	if err != nil {
		return "", "", err
	}
	if status != http.StatusOK {
		detail := fmt.Sprintf("HTTP %d: %s", status, errorMessage(raw))
		if tooLong(status, detail) {
			return "", "", &Error{Kind: KindTooLong, Detail: detail}
		}
		return "", "", &Error{Kind: kindOfStatus(status), Detail: detail, RetryAfter: retryAfter}
	}
	var resp chatResponse
	if err := json.Unmarshal(raw, &resp); err != nil || len(resp.Choices) == 0 {
		return "", "", &Error{Kind: KindAnswer, Detail: "unexpected response: " + clipBytes(raw, 200)}
	}
	choice := resp.Choices[0]
	if choice.FinishReason == "content_filter" {
		return "", "", &Error{Kind: KindRefused, Detail: "content_filter"}
	}
	model = resp.Model
	if model == "" {
		model = c.model
	}
	return messageText(choice.Message.Content), model, nil
}

// ReviewA runs Phase A (blind read) over a batch of translated lines.
func (c *OpenAICompatible) ReviewA(ctx context.Context, req ReviewARequest) (*ReviewAResult, error) {
	answer, model, err := c.chatJSON(ctx, reviewASystemPrompt(req), reviewAUserPrompt(req))
	if err != nil {
		return nil, err
	}
	res, err := reviewAFromJSON(answer, req.Batch)
	if err != nil {
		return nil, err
	}
	res.Model = model
	return res, nil
}

// ReviewB runs Phase B (source comparison) over a batch of flagged candidates.
func (c *OpenAICompatible) ReviewB(ctx context.Context, req ReviewBRequest) (*ReviewBResult, error) {
	answer, model, err := c.chatJSON(ctx, reviewBSystemPrompt(req), reviewBUserPrompt(req))
	if err != nil {
		return nil, err
	}
	res, err := reviewBFromJSON(answer, req.Batch)
	if err != nil {
		return nil, err
	}
	res.Model = model
	return res, nil
}

func (c *OpenAICompatible) post(ctx context.Context, body chatRequest) (int, []byte, time.Duration, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return 0, nil, 0, &Error{Kind: KindRequest, Detail: "bad LLM_BASE_URL: " + err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, 0, transportError(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 0, nil, 0, transportError(err)
	}
	var retryAfter time.Duration
	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	}
	return resp.StatusCode, raw, retryAfter, nil
}

// transportError says why no answer came at all. A request its caller gave
// up on is not a failure of the service, and is passed on as it is.
func transportError(err error) error {
	switch {
	case errors.Is(err, errCrossHostRedirect):
		return &Error{Kind: KindRequest, Detail: err.Error()}
	case errors.Is(err, context.DeadlineExceeded):
		return &Error{Kind: KindUnavailable, Detail: "timed out"}
	case errors.Is(err, context.Canceled):
		return err
	}
	return &Error{Kind: KindNetwork, Detail: err.Error()}
}

// errorMessage pulls the human-readable part out of an error body, which is
// usually {"error": {"message": "…"}} and sometimes {"error": "…"}.
func errorMessage(raw []byte) string {
	var e struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && len(e.Error) > 0 {
		var obj struct {
			Message string `json:"message"`
		}
		var str string
		if json.Unmarshal(e.Error, &obj) == nil && obj.Message != "" {
			return clipBytes([]byte(obj.Message), 300)
		}
		if json.Unmarshal(e.Error, &str) == nil && str != "" {
			return clipBytes([]byte(str), 300)
		}
	}
	return clipBytes(raw, 300)
}

func clipBytes(b []byte, n int) string {
	s := strings.TrimSpace(strings.ToValidUTF8(string(b), ""))
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// messageText returns the text of a chat message, whose content is a string
// or a list of typed parts.
func messageText(content json.RawMessage) string {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "" || p.Type == "text" || p.Type == "output_text" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}

var (
	reThink = regexp.MustCompile(`(?s)<think>.*?</think>`)
	reFence = regexp.MustCompile("(?s)^```[a-zA-Z]*\\s*(.*?)\\s*```$")
	// text that was meant to be JSON, as opposed to a sentence with {tags}
	reJSONish = regexp.MustCompile(`"variants"|^\s*[\[{]\s*["\[{]`)
)

// looseVariants reads an answer that was asked for, but not guaranteed, to be
// the JSON object described in jsonInstruction. Models wrap it in code
// fences, prepend their reasoning, return bare strings instead of objects —
// and some just answer with the translation.
func looseVariants(text string) ([]Variant, error) {
	text = strings.TrimSpace(reThink.ReplaceAllString(text, ""))
	if m := reFence.FindStringSubmatch(text); m != nil {
		text = m[1]
	}
	if text == "" {
		return nil, &Error{Kind: KindAnswer, Detail: "empty answer"}
	}

	start, end := strings.IndexAny(text, "{["), strings.LastIndexAny(text, "}]")
	if start < 0 || end <= start {
		// not JSON at all: take the answer as the translation itself
		return []Variant{{Text: text}}, nil
	}
	doc := []byte(text[start : end+1])

	var list []json.RawMessage
	var obj struct {
		Variants []json.RawMessage `json:"variants"`
	}
	switch {
	case json.Unmarshal(doc, &obj) == nil && obj.Variants != nil:
		list = obj.Variants
	case json.Unmarshal(doc, &list) == nil:
	default:
		if !reJSONish.MatchString(text) {
			// a translation that merely contains braces — Ren'Py tags, most likely
			return []Variant{{Text: text}}, nil
		}
		return nil, &Error{Kind: KindAnswer, Detail: "malformed JSON: " + clipBytes(doc, 200)}
	}

	var out []Variant
	for _, item := range list {
		var v Variant
		var s string
		switch {
		case json.Unmarshal(item, &s) == nil:
			out = append(out, Variant{Text: s})
		case json.Unmarshal(item, &v) == nil:
			out = append(out, v)
		}
	}
	return out, nil
}
