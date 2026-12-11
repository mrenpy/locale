package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Defaults for Claude.
const (
	DefaultModel  = "claude-opus-5-5"
	DefaultEffort = "medium"
)

// Client asks Claude through Anthropic's official SDK.
type Client struct {
	api    anthropic.Client
	model  string
	effort anthropic.BetaOutputConfigEffort
}

// Model returns the model suggestions are requested from.
func (c *Client) Model() string { return c.model }

func (c *Client) Describe() string { return "anthropic, " + c.model }

// New returns a Claude client. Empty model or effort mean the defaults.
// Without options the SDK finds its credentials itself (ANTHROPIC_API_KEY,
// ANTHROPIC_AUTH_TOKEN, a profile from `ant auth login`).
func New(model, effort string, opts ...option.RequestOption) *Client {
	if model == "" {
		model = DefaultModel
	}
	switch effort {
	case "low", "medium", "high", "xhigh", "max":
	default:
		effort = DefaultEffort
	}
	// disable the SDK's own retry loop by default so it does not multiply with
	// runFileJob's backoff; callers may still override it through opts
	all := make([]option.RequestOption, 0, len(opts)+1)
	all = append(all, option.WithMaxRetries(0))
	all = append(all, opts...)
	return &Client{
		api:    anthropic.NewClient(all...),
		model:  model,
		effort: anthropic.BetaOutputConfigEffort(effort),
	}
}

// Models that can hand a request declined by a safety classifier to another
// model on the server side.
var serverFallback = map[string]bool{
	"claude-opus-5-5":   true,
	"claude-opus-5":     true,
	"claude-sonnet-5-5": true,
	"claude-fable-5-2":  true,
	"claude-fable-5-1":  true,
}

var answerSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"variants": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text": map[string]any{"type": "string"},
					"note": map[string]any{"type": "string"},
				},
				"required":             []string{"text", "note"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []string{"variants"},
	"additionalProperties": false,
}

// Suggest asks for translation variants of req.Line.
func (c *Client) Suggest(ctx context.Context, req Request) (*Result, error) {
	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(c.model),
		MaxTokens: 16000,
		// Instructions, notes and characters are the same for every line of a
		// project, so they go first and are marked cacheable; the line itself
		// follows in the user message.
		System: []anthropic.BetaTextBlockParam{{
			Text:         systemPrompt(req),
			CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		}},
		Messages: []anthropic.BetaMessageParam{
			anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(userPrompt(req))),
		},
		OutputConfig: anthropic.BetaOutputConfigParam{
			Effort: c.effort,
			Format: anthropic.BetaJSONSchemaOutputFormat(answerSchema),
		},
	}
	if serverFallback[c.model] {
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
		params.Betas = []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01}
	}

	msg, err := c.api.Beta.Messages.New(ctx, params)
	if err != nil {
		return nil, classify(err)
	}
	switch msg.StopReason {
	case anthropic.BetaStopReasonRefusal:
		return nil, &Error{Kind: KindRefused, Detail: string(msg.StopDetails.Category)}
	case anthropic.BetaStopReasonMaxTokens:
		return nil, &Error{Kind: KindAnswer, Detail: "the answer was cut off"}
	}

	var text strings.Builder
	for _, block := range msg.Content {
		if t, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			text.WriteString(t.Text)
		}
	}
	variants, err := parseVariants(text.String())
	if err != nil {
		return nil, err
	}
	return result(variants, string(msg.Model))
}

var linesSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"lines": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"n":    map[string]any{"type": "integer"},
					"text": map[string]any{"type": "string"},
				},
				"required":             []string{"n", "text"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []string{"lines"},
	"additionalProperties": false,
}

// TranslateLines translates the lines of req.Batch, with the whole file as
// context. See file.go.
func (c *Client) TranslateLines(ctx context.Context, req FileRequest) (*FileResult, error) {
	text := func(s string, cached bool) anthropic.BetaContentBlockParamUnion {
		block := anthropic.BetaTextBlockParam{Text: s}
		if cached {
			block.CacheControl = anthropic.NewBetaCacheControlEphemeralParam()
		}
		return anthropic.BetaContentBlockParamUnion{OfText: &block}
	}
	// Three cache breakpoints, at the three places where a run's requests stop
	// being alike: after the instructions (the same for every file of the
	// project), after the file (the same for the whole run) and after what the
	// run has translated so far (the previous request's, plus one batch).
	file, done, task := filePrompt(req)
	content := []anthropic.BetaContentBlockParamUnion{text(file, true)}
	for i, part := range done {
		content = append(content, text(part, i == len(done)-1))
	}
	content = append(content, text(task, false))

	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(c.model),
		MaxTokens: 32000,
		System: []anthropic.BetaTextBlockParam{{
			Text:         fileSystemPrompt(req),
			CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		}},
		Messages: []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(content...)},
		OutputConfig: anthropic.BetaOutputConfigParam{
			Effort: c.effort,
			Format: anthropic.BetaJSONSchemaOutputFormat(linesSchema),
		},
	}
	if serverFallback[c.model] {
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
		params.Betas = []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01}
	}

	// streamed: with a file in the prompt the answer can be a while in coming,
	// and a connection that stays silent that long may be dropped on the way
	stream := c.api.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	var msg anthropic.BetaMessage
	for stream.Next() {
		if err := msg.Accumulate(stream.Current()); err != nil {
			return nil, &Error{Kind: KindAnswer, Detail: "broken stream: " + err.Error()}
		}
	}
	if err := stream.Err(); err != nil {
		return nil, classify(err)
	}
	if msg.StopReason == anthropic.BetaStopReasonRefusal {
		return nil, &Error{Kind: KindRefused, Detail: string(msg.StopDetails.Category)}
	}

	var answer strings.Builder
	for _, block := range msg.Content {
		if t, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			answer.WriteString(t.Text)
		}
	}
	// an answer cut off at max_tokens still has whole lines in it
	return fileResult(answer.String(), req, string(msg.Model), msg.StopReason == anthropic.BetaStopReasonMaxTokens)
}

var reviewASchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"findings": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"n":        map[string]any{"type": "integer"},
					"category": map[string]any{"type": "string"},
					"reason":   map[string]any{"type": "string"},
				},
				"required":             []string{"n", "category", "reason"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []string{"findings"},
	"additionalProperties": false,
}

var reviewBSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"results": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"n":          map[string]any{"type": "integer"},
					"verdict":    map[string]any{"type": "string", "enum": []string{"fix", "false_positive"}},
					"suggestion": map[string]any{"type": "string"},
					"rationale":  map[string]any{"type": "string"},
					"category":   map[string]any{"type": "string"},
				},
				"required":             []string{"n", "verdict", "suggestion", "rationale", "category"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []string{"results"},
	"additionalProperties": false,
}

// streamBetaJSON sends a streaming Beta Messages request with a cached system
// block and a strict JSON schema output format.
func (c *Client) streamBetaJSON(ctx context.Context, system, user string, schema map[string]any) (text, model string, err error) {
	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(c.model),
		MaxTokens: 32000,
		System: []anthropic.BetaTextBlockParam{{
			Text:         system,
			CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		}},
		Messages: []anthropic.BetaMessageParam{
			anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(user)),
		},
		OutputConfig: anthropic.BetaOutputConfigParam{
			Effort: c.effort,
			Format: anthropic.BetaJSONSchemaOutputFormat(schema),
		},
	}
	if serverFallback[c.model] {
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
		params.Betas = []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01}
	}
	stream := c.api.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	var msg anthropic.BetaMessage
	for stream.Next() {
		if err := msg.Accumulate(stream.Current()); err != nil {
			return "", "", &Error{Kind: KindAnswer, Detail: "broken stream: " + err.Error()}
		}
	}
	if err := stream.Err(); err != nil {
		return "", "", classify(err)
	}
	if msg.StopReason == anthropic.BetaStopReasonRefusal {
		return "", "", &Error{Kind: KindRefused, Detail: string(msg.StopDetails.Category)}
	}
	var answer strings.Builder
	for _, block := range msg.Content {
		if t, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			answer.WriteString(t.Text)
		}
	}
	return answer.String(), string(msg.Model), nil
}

// ReviewA runs Phase A (blind read) over a batch of translated lines.
func (c *Client) ReviewA(ctx context.Context, req ReviewARequest) (*ReviewAResult, error) {
	answer, model, err := c.streamBetaJSON(ctx, reviewASystemPrompt(req), reviewAUserPrompt(req), reviewASchema)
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
func (c *Client) ReviewB(ctx context.Context, req ReviewBRequest) (*ReviewBResult, error) {
	answer, model, err := c.streamBetaJSON(ctx, reviewBSystemPrompt(req), reviewBUserPrompt(req), reviewBSchema)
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

func classify(err error) error {
	var apierr *anthropic.Error
	if !errors.As(err, &apierr) {
		if errors.Is(err, context.DeadlineExceeded) {
			return &Error{Kind: KindUnavailable, Detail: "timed out"}
		}
		if errors.Is(err, context.Canceled) {
			return err
		}
		return &Error{Kind: KindNetwork, Detail: err.Error()}
	}
	detail := fmt.Sprintf("HTTP %d: %s", apierr.StatusCode, apierr.Error())
	if tooLong(apierr.StatusCode, detail) {
		return &Error{Kind: KindTooLong, Detail: detail}
	}
	var retryAfter time.Duration
	if apierr.StatusCode == http.StatusTooManyRequests && apierr.Response != nil {
		retryAfter = parseRetryAfter(apierr.Response.Header.Get("Retry-After"), time.Now())
	}
	return &Error{Kind: kindOfStatus(apierr.StatusCode), Detail: detail, RetryAfter: retryAfter}
}

// kindOfStatus maps an HTTP error status to a failure kind.
func kindOfStatus(status int) string {
	switch {
	case status == 401 || status == 403:
		return KindAuth
	case status == 429:
		return KindRateLimit
	case status >= 500:
		return KindUnavailable
	default:
		return KindRequest
	}
}
