package gateway

import (
	"context"
	"os"
	"path/filepath"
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
