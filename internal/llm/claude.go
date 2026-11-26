package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"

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
	return &Client{
		api:    anthropic.NewClient(opts...),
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

func classify(err error) error {
	var apierr *anthropic.Error
	if !errors.As(err, &apierr) {
		if errors.Is(err, context.DeadlineExceeded) {
			return &Error{Kind: KindUnavailable, Detail: "timed out"}
		}
		return &Error{Kind: KindNetwork, Detail: err.Error()}
	}
	return &Error{Kind: kindOfStatus(apierr.StatusCode), Detail: fmt.Sprintf("HTTP %d: %s", apierr.StatusCode, apierr.Error())}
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
