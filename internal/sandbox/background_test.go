package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A job the command leaves running in the background must stop when the
// command ends, or it could change files after undo has recorded the
// command.
func TestBackgroundJobStopsWithTheCommand(t *testing.T) {
	p, home := setup(t)
	run(t, p, home, "(sleep 1; echo late > late.txt) >/dev/null 2>&1 &")
	time.Sleep(2 * time.Second)
	if _, err := os.Stat(filepath.Join(home, "notes/late.txt")); err == nil {
		t.Fatal("a background job wrote a file after the command ended")
	}
}

// The same when the command times out.
func TestBackgroundJobStopsAtTimeout(t *testing.T) {
	p, home := setup(t)
	start := time.Now()
	res, err := Run(context.Background(), p, Request{
		Command: "(sleep 1.5; echo late > late.txt) >/dev/null 2>&1 & sleep 10",
		Dir:     filepath.Join(home, "notes"), Home: home, Timeout: 500 * time.Millisecond,
	})
	if err != nil || !res.TimedOut {
		t.Fatalf("want timeout, got %+v %v", res, err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("timed-out command took %v to return", d)
	}
	time.Sleep(2500 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(home, "notes/late.txt")); err == nil {
		t.Fatal("a background job wrote a file after the timeout")
	}
}

// A background job that keeps the output open must not hold the call.
func TestBackgroundJobHoldingOutputDoesNotHang(t *testing.T) {
	p, home := setup(t)
	start := time.Now()
	run(t, p, home, "sleep 8 &")
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("command with a background job took %v to return", d)
	}
}
