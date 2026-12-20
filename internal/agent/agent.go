// Package agent is the loop: send the conversation to the model, run the
// tool calls it asks for through the executor, send back the results, and
// repeat until it answers.
//
// The model sits behind a small interface so the loop can be tested with a
// scripted model, and so another backend (a local model) can be added
// later. The Claude adapter lives in package claude.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/krrishapatel/UndoClaw/internal/tools"
)

// Block is one piece of a message.
type Block struct {
	Type string // "text", "tool_use" or "tool_result"

	Text string // text

	ToolID string          // tool_use and tool_result
	Name   string          // tool_use
	Input  json.RawMessage // tool_use

	IsError bool // tool_result
}

// Message is one turn of the conversation.
type Message struct {
	Role   string // "user" or "assistant"
	Blocks []Block
	// Raw is the model backend's own copy of an assistant message. Backends
	// that must get their messages back unchanged (Claude does, for its
	// thinking blocks) keep it here and send it instead of Blocks.
	Raw any
}

// ToolSpec describes a tool to the model.
type ToolSpec struct {
	Name        string
	Description string
	Schema      map[string]any
}

// Request is everything the model sees.
type Request struct {
	System   string
	Tools    []ToolSpec
	Messages []Message
}

// Stop reasons a backend reports.
const (
	StopEnd     = "end"      // finished its answer
	StopToolUse = "tool_use" // wants tools run
	StopLength  = "length"   // ran out of output tokens
	StopRefusal = "refusal"  // declined
)

// Response is the model's next message.
// Usage is what one model call consumed, in tokens.
type Usage struct {
	Model      string
	Input      int64 // input tokens billed at the full rate
	Output     int64 // output tokens, thinking included
	CacheRead  int64 // input tokens read from the prompt cache
	CacheWrite int64 // input tokens written to the prompt cache
}

// Add sums two usages.
func (u Usage) Add(v Usage) Usage {
	if u.Model == "" {
		u.Model = v.Model
	}
	u.Input += v.Input
	u.Output += v.Output
	u.CacheRead += v.CacheRead
	u.CacheWrite += v.CacheWrite
	return u
}

type Response struct {
	Message Message
	Stop    string
	Usage   Usage
}

// Model is a backend that produces the next assistant message.
type Model interface {
	Next(ctx context.Context, req Request) (Response, error)
}

// Session is one ongoing conversation, usually one chat.
type Session struct {
	ID      string
	mu      sync.Mutex
	History []Message
	// Tainted turns on the first time untrusted text enters the
	// conversation and stays on until the conversation is cleared, because
	// that text stays in the history the model reads.
	Tainted bool
	// TaintSource says where the first untrusted text came from.
	TaintSource string
}

// Reset clears the conversation, and with it the taint.
func (s *Session) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.History = nil
	s.Tainted = false
	s.TaintSource = ""
}

// Agent runs turns.
type Agent struct {
	Model    Model
	Exec     *tools.Executor
	System   func() string // rebuilt each turn, so edits to workspace files apply right away
	MaxSteps int           // tool rounds per turn; 0 means 30
}

// Events lets the caller show progress while a turn runs.
type Events struct {
	Text     func(string)               // text the model wrote
	ToolCall func(name, summary string) // a tool is about to run
	Tainted  func(source string)        // the conversation just became tainted
	Usage    func(Usage)                // tokens used by one model call
}

// Turn sends one user message and runs until the model answers. It returns
// the model's final text.
func (a *Agent) Turn(ctx context.Context, s *Session, user string, ev Events) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.History = append(s.History, Message{Role: "user", Blocks: []Block{{Type: "text", Text: user}}})

	specs := a.specs()
	maxSteps := a.MaxSteps
	if maxSteps == 0 {
		maxSteps = 30
	}
	var final strings.Builder
	for step := 0; ; step++ {
		if step == maxSteps {
			return final.String(), fmt.Errorf("stopped after %d tool rounds without an answer", maxSteps)
		}
		system := ""
		if a.System != nil {
			system = a.System()
		}
		resp, err := a.Model.Next(ctx, Request{System: system, Tools: specs, Messages: s.History})
		if err != nil {
			// Drop the user message so a retry does not send it twice.
			if step == 0 {
				s.History = s.History[:len(s.History)-1]
			}
			return final.String(), err
		}
		s.History = append(s.History, resp.Message)
		if ev.Usage != nil {
			ev.Usage(resp.Usage)
		}

		var calls []Block
		var said []string
		for _, b := range resp.Message.Blocks {
			switch b.Type {
			case "text":
				if b.Text != "" {
					said = append(said, b.Text)
					if final.Len() > 0 {
						final.WriteString("\n\n")
					}
					final.WriteString(b.Text)
					if ev.Text != nil {
						ev.Text(b.Text)
					}
				}
			case "tool_use":
				calls = append(calls, b)
			}
		}

		switch resp.Stop {
		case StopRefusal:
			return final.String(), errors.New("the model declined this request")
		case StopLength:
			if len(calls) == 0 {
				return final.String(), errors.New("the answer was cut off (output limit)")
			}
			// A tool call cut off mid-way would have half its input; don't run it.
			return final.String(), errors.New("the model was cut off while writing a tool call")
		case StopEnd:
			if len(calls) == 0 {
				// The answer is what the model wrote last. Notes it wrote
				// before its tool calls ("I'll create the file") repeat it.
				if len(said) > 0 {
					return strings.Join(said, "\n\n"), nil
				}
				return final.String(), nil
			}
		}
		if len(calls) == 0 {
			return final.String(), nil
		}

		// Run every call and send all results back in one message.
		results := make([]Block, 0, len(calls))
		for _, c := range calls {
			if ev.ToolCall != nil {
				ev.ToolCall(c.Name, summarize(c))
			}
			out, err := a.Exec.Call(ctx, c.Name, c.Input, s.Tainted)
			if err != nil {
				return final.String(), err
			}
			if out.Untrusted && !s.Tainted {
				s.Tainted = true
				s.TaintSource = out.Source
				if ev.Tainted != nil {
					ev.Tainted(out.Source)
				}
			}
			results = append(results, Block{Type: "tool_result", ToolID: c.ToolID, Text: tools.Wrap(out), IsError: out.IsError})
		}
		s.History = append(s.History, Message{Role: "user", Blocks: results})
	}
}

func (a *Agent) specs() []ToolSpec {
	var out []ToolSpec
	for _, name := range a.Exec.Names() {
		t := a.Exec.Tools[name]
		out = append(out, ToolSpec{Name: name, Description: t.Description(), Schema: t.Schema()})
	}
	return out
}

func summarize(b Block) string {
	s := string(b.Input)
	if len(s) > 120 {
		s = s[:120] + "..."
	}
	return s
}
