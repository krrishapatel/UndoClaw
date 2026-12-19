// Package mcp connects tool servers that speak the Model Context Protocol,
// such as servers for email or calendar, and offers their tools to the
// assistant.
//
// Each server is a child process the user configures, talking JSON-RPC over
// its standard input and output, one message per line.
//
// What its tools do happens outside this computer (an email sent, an event
// created), where UndoClaw cannot take it back. So every tool from a server
// counts as an action that cannot be undone and asks the user first, unless
// the user listed it as read only in config.json. Whatever a server returns,
// such as the text of an email, counts as text from outside, which turns on
// the approval rule for the rest of the conversation.
//
// Servers run as the user, outside the sandbox: they need the network to do
// their job. Only install servers you trust.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/tools"
	"github.com/krrishapatel/UndoClaw/internal/workspace"
)

const protocolVersion = "2025-06-18"

// Client is one running server.
type Client struct {
	Name string

	cmd     *exec.Cmd
	in      io.WriteCloser
	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan response
	done    chan struct{}
	stderr  *tail
}

type response struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Start launches a server and completes the handshake.
func Start(ctx context.Context, name string, srv workspace.MCPServer) (*Client, error) {
	cmd := exec.Command(srv.Command, srv.Args...)
	cmd.Env = os.Environ()
	for k, v := range srv.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	c := &Client{Name: name, cmd: cmd, in: in, pending: map[int64]chan response{}, done: make(chan struct{}), stderr: &tail{}}
	cmd.Stderr = c.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("mcp %s: %w", name, err)
	}
	go c.read(out)

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	err = c.request(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "undoclaw", "version": "0.1"},
	}, &init)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("mcp %s: start: %w", name, err)
	}
	if err := c.notify("notifications/initialized"); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// read handles everything the server writes: replies to our requests, and
// its own requests to us (answered so the server never hangs).
func (c *Client) read(r io.Reader) {
	defer close(c.done)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var m struct {
			ID     *json.RawMessage `json:"id"`
			Method string           `json:"method"`
			response
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch {
		case m.Method != "" && m.ID != nil:
			// A request from the server. ping is answered; anything else
			// (sampling, roots) is declined, since nothing is offered.
			if m.Method == "ping" {
				c.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{}})
			} else {
				c.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "not supported"}})
			}
		case m.Method != "":
			// a notification; nothing to do
		case m.ID != nil:
			var id int64
			if json.Unmarshal(*m.ID, &id) != nil {
				continue
			}
			c.mu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if ch != nil {
				ch <- m.response
			}
		}
	}
}

func (c *Client) write(v any) error {
	b, _ := json.Marshal(v)
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.in.Write(append(b, '\n'))
	return err
}

func (c *Client) notify(method string) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": method})
}

func (c *Client) request(ctx context.Context, method string, params, out any) error {
	ch := make(chan response, 1)
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return fmt.Errorf("server stopped: %s", c.stderr)
	}
	select {
	case r := <-ch:
		if r.Error != nil {
			return fmt.Errorf("%s: %s", method, r.Error.Message)
		}
		if out != nil {
			return json.Unmarshal(r.Result, out)
		}
		return nil
	case <-c.done:
		return fmt.Errorf("server stopped: %s", c.stderr)
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	}
}

// Info describes one tool from a server.
type Info struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations struct {
		ReadOnlyHint *bool `json:"readOnlyHint"`
	} `json:"annotations"`
}

// List returns every tool the server offers.
func (c *Client) List(ctx context.Context) ([]Info, error) {
	var all []Info
	cursor := ""
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Tools      []Info `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := c.request(ctx, "tools/list", params, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Tools...)
		if page.NextCursor == "" {
			return all, nil
		}
		cursor = page.NextCursor
	}
}

// Call runs a tool and returns its text.
func (c *Client) Call(ctx context.Context, name string, args json.RawMessage) (string, bool, error) {
	var r struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := c.request(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, &r); err != nil {
		return "", false, err
	}
	var parts []string
	for _, p := range r.Content {
		if p.Type == "text" {
			parts = append(parts, p.Text)
		} else {
			parts = append(parts, "["+p.Type+" content not shown]")
		}
	}
	return strings.Join(parts, "\n"), r.IsError, nil
}

// Close stops the server.
func (c *Client) Close() {
	c.in.Close()
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
		c.cmd.Process.Kill()
	}
	c.cmd.Wait()
}

// Tool adapts one server tool to UndoClaw's tool interface.
type Tool struct {
	Client   *Client
	Info     Info
	ReadOnly bool
	name     string
}

var unsafe = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// Tools lists a server's tools as UndoClaw tools. Names get the server's
// name in front, so two servers cannot clash and the user can see where a
// tool comes from.
func Tools(ctx context.Context, c *Client, readOnly []string) ([]tools.Tool, error) {
	infos, err := c.List(ctx)
	if err != nil {
		return nil, err
	}
	ro := map[string]bool{}
	for _, n := range readOnly {
		ro[n] = true
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })
	var out []tools.Tool
	for _, info := range infos {
		name := unsafe.ReplaceAllString("mcp_"+c.Name+"_"+info.Name, "_")
		if len(name) > 64 {
			name = name[:64]
		}
		out = append(out, &Tool{Client: c, Info: info, ReadOnly: ro[info.Name], name: name})
	}
	return out, nil
}

func (t *Tool) Name() string { return t.name }

func (t *Tool) Description() string {
	d := strings.TrimSpace(t.Info.Description)
	if t.ReadOnly {
		return fmt.Sprintf("[%s server, read only] %s", t.Client.Name, d)
	}
	return fmt.Sprintf("[%s server] %s Its effects are outside this computer and cannot be undone; the user is asked first.", t.Client.Name, d)
}

func (t *Tool) Schema() map[string]any {
	s := t.Info.InputSchema
	if s == nil {
		s = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return s
}

func (t *Tool) Plan(env *tools.Env, input json.RawMessage) (*tools.Call, error) {
	var obj map[string]any
	if err := json.Unmarshal(input, &obj); err != nil || obj == nil {
		return nil, errors.New("bad input: arguments must be a JSON object")
	}
	args := string(input)
	if len(args) > 400 {
		args = args[:400] + "..."
	}
	return &tools.Call{
		Summary:  fmt.Sprintf("%s on %s: %s", t.Info.Name, t.Client.Name, args),
		External: !t.ReadOnly,
		Run: func(ctx context.Context) (tools.Output, error) {
			text, isErr, err := t.Client.Call(ctx, t.Info.Name, input)
			if err != nil {
				return tools.Output{}, err
			}
			return tools.Output{Text: text, IsError: isErr, Untrusted: true, Source: "the " + t.Client.Name + " server (" + t.Info.Name + ")"}, nil
		},
	}, nil
}

// tail keeps the last few kilobytes a server wrote to stderr, for errors.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 4096 {
		t.buf = t.buf[len(t.buf)-4096:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := strings.TrimSpace(string(t.buf))
	if s == "" {
		return "(no error output)"
	}
	return s
}
