// Package claude connects the agent loop to Claude through the Anthropic Go
// SDK. It uses the Messages API with a manual tool loop, because the loop,
// the sandbox and the snapshots all have to run on the user's own Mac, and
// because every tool call must pass through UndoClaw's own checks and, at
// times, wait for the user's yes in chat.
package claude

import (
	"context"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/krrishapatel/UndoClaw/internal/agent"
)

// Model is the Claude backend.
type Model struct {
	Client    anthropic.Client
	Name      string // e.g. claude-opus-5-5
	MaxTokens int64
	Effort    anthropic.BetaOutputConfigEffort
}

// New builds a backend. Credentials come from the usual places: the
// ANTHROPIC_API_KEY variable, or a sign-in made with `ant auth login`.
func New(model string, opts ...option.RequestOption) *Model {
	opts = append([]option.RequestOption{option.WithRequestTimeout(5 * time.Minute), option.WithMaxRetries(3)}, opts...)
	return &Model{
		Client:    anthropic.NewClient(opts...),
		Name:      model,
		MaxTokens: 16000,
		Effort:    anthropic.BetaOutputConfigEffortMedium,
	}
}

// Next sends the conversation and converts the reply.
func (m *Model) Next(ctx context.Context, req agent.Request) (agent.Response, error) {
	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(m.Name),
		MaxTokens: m.MaxTokens,
		Messages:  toParams(req.Messages),
		Tools:     toTools(req.Tools),
		// Adaptive thinking: the model decides how much to think per step.
		Thinking: anthropic.BetaThinkingConfigParamUnion{OfAdaptive: &anthropic.BetaThinkingConfigAdaptiveParam{}},
		// Effort is set on purpose: Opus 5.5 defaults to medium, and this
		// keeps the choice visible in one place.
		OutputConfig: anthropic.BetaOutputConfigParam{Effort: m.Effort},
		// Cache the stable prefix (tools, system prompt, history) so each
		// tool round only pays full price for what is new.
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		// If a safety classifier declines, the API retries on a fallback
		// model it picks, instead of failing the turn.
		Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
		Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
	}
	if req.System != "" {
		params.System = []anthropic.BetaTextBlockParam{{Text: req.System}}
	}
	resp, err := m.Client.Beta.Messages.New(ctx, params)
	if err != nil {
		return agent.Response{}, err
	}
	r := fromMessage(resp)
	r.Usage = agent.Usage{
		Model:      string(resp.Model),
		Input:      resp.Usage.InputTokens,
		Output:     resp.Usage.OutputTokens,
		CacheRead:  resp.Usage.CacheReadInputTokens,
		CacheWrite: resp.Usage.CacheCreationInputTokens,
	}
	return r, nil
}

func fromMessage(resp *anthropic.BetaMessage) agent.Response {
	msg := agent.Message{Role: "assistant", Raw: resp.ToParam()}
	for _, b := range resp.Content {
		switch b.Type {
		case "text":
			msg.Blocks = append(msg.Blocks, agent.Block{Type: "text", Text: b.Text})
		case "tool_use":
			msg.Blocks = append(msg.Blocks, agent.Block{Type: "tool_use", ToolID: b.ID, Name: b.Name, Input: b.Input})
		}
		// Thinking blocks are not shown, but stay in Raw so they go back
		// to the API unchanged, as it requires.
	}
	stop := agent.StopEnd
	switch resp.StopReason {
	case anthropic.BetaStopReasonToolUse:
		stop = agent.StopToolUse
	case anthropic.BetaStopReasonMaxTokens, anthropic.BetaStopReasonModelContextWindowExceeded:
		stop = agent.StopLength
	case anthropic.BetaStopReasonRefusal:
		stop = agent.StopRefusal
	case anthropic.BetaStopReasonPauseTurn:
		// A long server-side turn paused; sending the history back resumes it.
		stop = agent.StopToolUse
	}
	return agent.Response{Message: msg, Stop: stop}
}

func toParams(msgs []agent.Message) []anthropic.BetaMessageParam {
	out := make([]anthropic.BetaMessageParam, 0, len(msgs))
	for _, m := range msgs {
		if raw, ok := m.Raw.(anthropic.BetaMessageParam); ok {
			out = append(out, raw)
			continue
		}
		var blocks []anthropic.BetaContentBlockParamUnion
		for _, b := range m.Blocks {
			switch b.Type {
			case "text":
				blocks = append(blocks, anthropic.NewBetaTextBlock(b.Text))
			case "tool_result":
				blocks = append(blocks, anthropic.NewBetaToolResultBlock(b.ToolID, b.Text, b.IsError))
			}
		}
		if m.Role == "user" {
			out = append(out, anthropic.NewBetaUserMessage(blocks...))
		} else {
			panic("claude: assistant message without its original API form")
		}
	}
	return out
}

func toTools(specs []agent.ToolSpec) []anthropic.BetaToolUnionParam {
	out := make([]anthropic.BetaToolUnionParam, 0, len(specs))
	for _, s := range specs {
		schema := anthropic.BetaToolInputSchemaParam{Properties: s.Schema["properties"]}
		switch req := s.Schema["required"].(type) {
		case []string:
			schema.Required = req
		case []any: // schemas decoded from JSON, such as a tool server's
			for _, r := range req {
				if name, ok := r.(string); ok {
					schema.Required = append(schema.Required, name)
				}
			}
		}
		if ap, ok := s.Schema["additionalProperties"]; ok {
			schema.ExtraFields = map[string]any{"additionalProperties": ap}
		}
		t := anthropic.BetaToolUnionParamOfTool(schema, s.Name)
		t.OfTool.Description = anthropic.String(s.Description)
		out = append(out, t)
	}
	return out
}
