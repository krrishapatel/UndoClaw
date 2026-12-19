package claude

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/krrishapatel/UndoClaw/internal/agent"
)

// A fake API server: it records each request and answers with canned
// replies, so the test checks exactly what would be sent to Claude.
func TestRequestShapeAndToolRoundTrip(t *testing.T) {
	var bodies []map[string]any
	var betas []string
	replies := []string{
		`{"id":"m1","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5},
		  "content":[{"type":"thinking","thinking":"","signature":"sig1"},{"type":"text","text":"Checking."},{"type":"tool_use","id":"tu1","name":"list_dir","input":{"path":"~/notes"}}]}`,
		`{"id":"m2","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"end_turn","usage":{"input_tokens":20,"output_tokens":5},
		  "content":[{"type":"text","text":"Two files."}]}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		json.Unmarshal(b, &m)
		bodies = append(bodies, m)
		betas = append(betas, r.Header.Get("anthropic-beta"))
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, replies[len(bodies)-1])
	}))
	defer srv.Close()

	m := New("claude-opus-5-5", option.WithBaseURL(srv.URL), option.WithAPIKey("test"))
	tools := []agent.ToolSpec{{Name: "list_dir", Description: "List a folder.", Schema: map[string]any{
		"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}},
		"required": []string{"path"}, "additionalProperties": false,
	}}}
	hist := []agent.Message{{Role: "user", Blocks: []agent.Block{{Type: "text", Text: "what's in my notes"}}}}

	r1, err := m.Next(context.Background(), agent.Request{System: "be brief", Tools: tools, Messages: hist})
	if err != nil {
		t.Fatal(err)
	}
	if r1.Stop != agent.StopToolUse || len(r1.Message.Blocks) != 2 || r1.Message.Blocks[1].Name != "list_dir" {
		t.Fatalf("bad conversion: %+v", r1)
	}
	if string(r1.Message.Blocks[1].Input) != `{"path":"~/notes"}` {
		t.Fatalf("tool input: %s", r1.Message.Blocks[1].Input)
	}

	hist = append(hist, r1.Message, agent.Message{Role: "user", Blocks: []agent.Block{{Type: "tool_result", ToolID: "tu1", Text: "a.md\nb.md"}}})
	r2, err := m.Next(context.Background(), agent.Request{System: "be brief", Tools: tools, Messages: hist})
	if err != nil || r2.Stop != agent.StopEnd || r2.Message.Blocks[0].Text != "Two files." {
		t.Fatalf("%+v %v", r2, err)
	}

	first := bodies[0]
	check := func(name string, got, want any) {
		t.Helper()
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		if string(g) != string(w) {
			t.Errorf("%s: got %s want %s", name, g, w)
		}
	}
	check("model", first["model"], "claude-opus-5-5")
	check("thinking", first["thinking"], map[string]any{"type": "adaptive"})
	check("effort", first["output_config"], map[string]any{"effort": "medium"})
	check("fallbacks", first["fallbacks"], "default")
	check("cache", first["cache_control"], map[string]any{"type": "ephemeral"})
	check("system", first["system"], []any{map[string]any{"type": "text", "text": "be brief"}})
	tool := first["tools"].([]any)[0].(map[string]any)
	check("tool schema", tool["input_schema"].(map[string]any)["additionalProperties"], false)
	if !strings.Contains(betas[0], "server-side-fallback-2026-07-01") {
		t.Errorf("beta header: %q", betas[0])
	}

	// The second request sends the assistant turn back unchanged, thinking
	// block and signature included, then the tool result.
	msgs := bodies[1]["messages"].([]any)
	asst := msgs[1].(map[string]any)["content"].([]any)
	check("thinking replayed", asst[0].(map[string]any)["signature"], "sig1")
	res := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	check("tool_use_id", res["tool_use_id"], "tu1")
}

func TestRefusalAndLength(t *testing.T) {
	for reason, want := range map[string]string{"refusal": agent.StopRefusal, "max_tokens": agent.StopLength} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "application/json")
			io.WriteString(w, `{"id":"m","type":"message","role":"assistant","model":"x","stop_reason":"`+reason+`","usage":{},"content":[]}`)
		}))
		m := New("claude-opus-5-5", option.WithBaseURL(srv.URL), option.WithAPIKey("test"))
		r, err := m.Next(context.Background(), agent.Request{Messages: []agent.Message{{Role: "user", Blocks: []agent.Block{{Type: "text", Text: "hi"}}}}})
		srv.Close()
		if err != nil || r.Stop != want {
			t.Errorf("%s: got %q %v", reason, r.Stop, err)
		}
	}
}
