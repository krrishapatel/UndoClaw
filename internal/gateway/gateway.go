// Package gateway sits between chat channels and the agent. It keeps one
// session per chat, handles the commands that never go to the model (undo,
// history, new), and routes yes/no answers to tool calls waiting for
// approval.
//
// Undo is handled here on purpose, outside the model: "undo" must work even
// when the model is confused or the API is down, and text the model read
// must never be able to trigger or block an undo.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/agent"
	"github.com/krrishapatel/UndoClaw/internal/cost"
	"github.com/krrishapatel/UndoClaw/internal/journal"
	"github.com/krrishapatel/UndoClaw/internal/snapshot"
	"github.com/krrishapatel/UndoClaw/internal/tools"
	"github.com/krrishapatel/UndoClaw/internal/undo"
)

// Send delivers a message to one chat.
type Send func(text string)

// Gateway routes messages. Create it with New.
type Gateway struct {
	Agent   *agent.Agent
	Journal *journal.Journal
	Store   snapshot.Store
	// Ledger, if set, records each turn's token use, and the cost note is
	// added to every reply.
	Ledger *cost.Ledger

	mu       sync.Mutex
	sessions map[string]*chat
}

// chat is one conversation. send, busy and pending are shared between
// Handle and the turn running in the background, so they are read and
// written only with Gateway.mu held. session is used by one turn at a time:
// busy is set, under the same lock, before a turn starts, and /new resets
// the session only while holding the lock and seeing no turn.
type chat struct {
	session *agent.Session
	send    Send
	busy    bool
	pending chan bool // set while a tool call waits for yes/no
}

// say sends text to the chat, through the Send of its latest message.
func (g *Gateway) say(c *chat, text string) {
	g.mu.Lock()
	send := c.send
	g.mu.Unlock()
	send(text)
}

// New builds a gateway and installs its approval function on the executor.
func New(a *agent.Agent, j *journal.Journal, store snapshot.Store) *Gateway {
	g := &Gateway{Agent: a, Journal: j, Store: store, sessions: map[string]*chat{}}
	a.Exec.Approve = g.approve
	return g
}

type chatKey struct{}

// Handle processes one incoming message from chat id. Replies go to send.
// It returns right away; a model turn runs in the background.
func (g *Gateway) Handle(ctx context.Context, id, text string, send Send) {
	g.mu.Lock()
	c, ok := g.sessions[id]
	if !ok {
		c = &chat{session: &agent.Session{ID: id}}
		g.sessions[id] = c
	}
	c.send = send
	pending := c.pending
	g.mu.Unlock()

	text = strings.TrimSpace(text)
	if pending != nil {
		switch strings.ToLower(text) {
		case "yes", "y", "ok", "approve":
			pending <- true
		case "no", "n", "deny", "stop":
			pending <- false
		default:
			send("A change is waiting for your answer. Reply yes or no.")
		}
		return
	}
	if reply, ok := g.command(id, c, text); ok {
		send(reply)
		return
	}
	// Check and set busy in one step, so two messages arriving together
	// cannot both start a turn.
	g.mu.Lock()
	busy := c.busy
	c.busy = true
	g.mu.Unlock()
	if busy {
		send("Still working on the last message.")
		return
	}
	go func() {
		defer func() {
			g.mu.Lock()
			c.busy = false
			g.mu.Unlock()
		}()
		g.turn(context.WithValue(ctx, chatKey{}, c), c, text)
	}()
}

// Busy reports whether any chat has a turn running.
func (g *Gateway) Busy() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.sessions {
		if c.busy {
			return true
		}
	}
	return false
}

func (g *Gateway) turn(ctx context.Context, c *chat, text string) {
	var used agent.Usage
	ev := agent.Events{
		Usage:    func(u agent.Usage) { used = used.Add(u) },
		ToolCall: func(name, summary string) {},
		Tainted: func(source string) {
			g.say(c, fmt.Sprintf("(Read text from outside your workspace: %s. Changes now need your yes until you send /new.)", source))
		},
	}
	answer, err := g.Agent.Turn(ctx, c.session, text, ev)
	if g.Ledger != nil && used.Model != "" {
		g.Ledger.Add(c.session.ID, used)
		if strings.TrimSpace(answer) != "" {
			answer += "\n\n" + cost.Line(used)
		}
	}
	if strings.TrimSpace(answer) != "" {
		g.say(c, answer)
	}
	if err != nil {
		g.say(c, "Error: "+err.Error())
	}
}

// approve is the executor's Approver: it asks in the chat that started the
// turn and waits for yes or no.
func (g *Gateway) approve(ctx context.Context, tool string, call *tools.Call, reason string) (bool, error) {
	c, ok := ctx.Value(chatKey{}).(*chat)
	if !ok {
		return false, errors.New("no chat to ask for approval")
	}
	ch := make(chan bool, 1)
	g.mu.Lock()
	c.pending = ch
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		c.pending = nil
		g.mu.Unlock()
	}()
	g.say(c, fmt.Sprintf("Approve? %s\nWhy I'm asking: %s.\nReply yes or no.", call.Summary, reason))
	select {
	case ok := <-ch:
		return ok, nil
	case <-time.After(10 * time.Minute):
		g.say(c, "No answer in 10 minutes; skipped it.")
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

const help = `Commands:
undo          undo the last change
undo 3        undo the last 3 changes
undo! 3       undo even if a file changed since (that change is kept in a folder undo names)
history       list recent changes
/cost         what the assistant has cost today and this month
/new          start a fresh conversation (also clears the untrusted-text flag)
/help         this list
Anything else goes to the assistant.`

// command handles messages that never reach the model.
func (g *Gateway) command(id string, c *chat, text string) (string, bool) {
	fields := strings.Fields(strings.ToLower(text))
	if len(fields) == 0 {
		return "", false
	}
	switch fields[0] {
	case "/help", "help":
		return help, true
	case "/cost", "cost":
		if g.Ledger == nil {
			return "Cost tracking is off.", true
		}
		s, err := g.Ledger.Summary(time.Now())
		if err != nil {
			return "Could not read usage: " + err.Error(), true
		}
		return s, true
	case "/new":
		// The running turn holds the conversation until it ends, and
		// clearing the untrusted-text flag under it would be unsafe, so
		// /new waits for the turn instead of blocking.
		// Reset while holding the lock, so no turn can start halfway.
		g.mu.Lock()
		defer g.mu.Unlock()
		if c.busy {
			return "Still working on the last message. Send /new again when it's done.", true
		}
		c.session.Reset()
		return "Started a new conversation.", true
	case "history", "/history":
		n := 10
		if len(fields) > 1 {
			if v, err := strconv.Atoi(fields[1]); err == nil {
				n = v
			}
		}
		return g.history(n), true
	case "undo", "/undo", "undo!", "/undo!":
		if len(fields) > 2 {
			return "", false // "undo the thing I did to my notes" is a request for the model
		}
		n := 1
		if len(fields) == 2 {
			v, err := strconv.Atoi(fields[1])
			if err != nil {
				return "", false
			}
			n = v
		}
		force := strings.HasSuffix(fields[0], "!")
		return g.undo(n, force), true
	}
	return "", false
}

func (g *Gateway) undo(n int, force bool) string {
	res, err := undo.Last(g.Journal, g.Store, n, force)
	if errors.Is(err, undo.ErrBusy) {
		return "A change is being made right now. Send undo again when it finishes."
	}
	var conflict *undo.ConflictError
	if errors.As(err, &conflict) {
		return fmt.Sprintf("Did not undo anything: %s was changed after the assistant changed it (%s). Send undo! %d to undo anyway; the later change will be kept in a folder undo names.",
			strings.Join(conflict.Paths, ", "), conflict.Action.Summary, n)
	}
	if err != nil {
		return "Undo failed: " + err.Error()
	}
	var b strings.Builder
	if len(res.Undone) == 0 {
		b.WriteString("Nothing to undo.")
	}
	for _, a := range res.Undone {
		fmt.Fprintf(&b, "Undid: %s\n", a.Summary)
	}
	for _, a := range res.Skipped {
		if a.Status == journal.Damaged {
			b.WriteString("Can't undo one change: its history record is damaged.\n")
			continue
		}
		fmt.Fprintf(&b, "Can't undo (it reached outside this computer): %s\n", a.Summary)
	}
	if res.Kept != "" {
		fmt.Fprintf(&b, "The versions undo replaced are saved in %s\n", res.Kept)
	}
	return strings.TrimSpace(b.String())
}

func (g *Gateway) history(n int) string {
	acts, err := g.Journal.Actions()
	if err != nil {
		return "Could not read the journal: " + err.Error()
	}
	if len(acts) == 0 {
		return "No changes yet."
	}
	if len(acts) > n {
		acts = acts[len(acts)-n:]
	}
	var b strings.Builder
	for i := len(acts) - 1; i >= 0; i-- {
		a := acts[i]
		if a.Status == journal.Damaged {
			b.WriteString("(a record here is damaged and can't be read)\n")
			continue
		}
		mark := ""
		switch {
		case a.Status == journal.Undone:
			mark = " (undone)"
		case a.Status == journal.Failed:
			mark = " (failed, rolled back)"
		case a.Status == journal.Running:
			mark = " (stopped partway)"
		case a.External:
			mark = " (can't be undone)"
		}
		fmt.Fprintf(&b, "%s  %s%s\n", a.Time.Local().Format("Jan 2 15:04"), a.Summary, mark)
	}
	return strings.TrimSpace(b.String())
}
