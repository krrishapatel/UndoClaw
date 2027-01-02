package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/agent"
)

// slow is a model that waits until released before answering.
type slow struct{ release chan struct{} }

func (s *slow) Next(ctx context.Context, _ agent.Request) (agent.Response, error) {
	select {
	case <-s.release:
	case <-ctx.Done():
		return agent.Response{}, ctx.Err()
	}
	return say("done"), nil
}

// /new while the model is thinking must answer right away, not wait for
// the turn to end.
func TestNewDuringTurnAnswersAtOnce(t *testing.T) {
	h := newHarness(t)
	m := &slow{release: make(chan struct{})}
	defer close(m.release)
	h.g.Agent.Model = m
	h.send("hello")
	time.Sleep(100 * time.Millisecond)
	replied := make(chan struct{})
	go func() {
		h.send("/new")
		close(replied)
	}()
	select {
	case <-replied:
	case <-time.After(2 * time.Second):
		t.Fatal("/new blocked while a turn was running")
	}
}

// undo while a command is still running must not reverse an earlier
// action under it.
func TestUndoWaitsForRunningAction(t *testing.T) {
	h := newHarness(t,
		use("t1", "write_file", map[string]any{"path": filepath.Join("~", "notes/a.txt"), "content": "first"}),
		say("wrote it"),
		use("t2", "run_shell", map[string]any{"command": "sleep 1; echo x > b.txt", "dir": "~/notes"}),
		say("ran it"),
	)
	h.send("write a.txt")
	h.expect(t, "wrote it")
	h.send("run the command")
	time.Sleep(300 * time.Millisecond)
	h.send("undo")
	reply := h.expect(t, "Send undo again")
	h.expect(t, "ran it")
	if _, err := os.Stat(filepath.Join(h.home, "notes/a.txt")); err != nil {
		t.Fatalf("undo during a running command reversed the earlier write (reply %q)", reply)
	}
}

// A message that arrives while a turn runs changes where the chat's
// replies go; the turn's answer must follow it and stay in that chat.
// Messages racing to start a turn must start only one.
func TestRepliesGoToTheRightChatDuringATurn(t *testing.T) {
	h := newHarness(t)
	m := &slow{release: make(chan struct{})}
	h.g.Agent.Model = m
	type box struct {
		mu  sync.Mutex
		got []string
	}
	first, second, other := &box{}, &box{}, &box{}
	to := func(b *box) Send {
		return func(s string) { b.mu.Lock(); b.got = append(b.got, s); b.mu.Unlock() }
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); h.g.Handle(context.Background(), "chat", "hello", to(first)) }()
	}
	wg.Wait()
	first.mu.Lock()
	refused := len(first.got)
	first.mu.Unlock()
	if refused != 7 {
		t.Fatalf("8 messages at once: %d were told a turn is running, want 7", refused)
	}
	h.g.Handle(context.Background(), "chat", "are you there", to(second))
	h.g.Handle(context.Background(), "elsewhere", "/help", to(other))
	close(m.release)
	deadline := time.Now().Add(5 * time.Second)
	for h.g.Busy() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	second.mu.Lock()
	defer second.mu.Unlock()
	if len(second.got) != 2 || !strings.Contains(second.got[1], "done") {
		t.Errorf("the chat's latest send got %q, want the busy note and then the answer", second.got)
	}
	other.mu.Lock()
	defer other.mu.Unlock()
	for _, s := range other.got {
		if strings.Contains(s, "done") {
			t.Errorf("another chat got this chat's answer: %q", s)
		}
	}
}
