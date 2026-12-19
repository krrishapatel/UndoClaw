// Package schedule runs prompts on a timer, such as "every morning at 8,
// summarize what's new in ~/Downloads", and sends each answer to a chat.
//
// A scheduled prompt goes through the gateway like a message you typed in
// that chat, so it gets the same checks: every change lands in the undo
// history, and anything that needs approval asks in that chat and waits
// for your answer.
package schedule

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/workspace"
)

// Handle is the gateway's entry point.
type Handle func(ctx context.Context, chatID, text string, send func(string))

// Runner fires tasks.
type Runner struct {
	Tasks  []workspace.Task
	Handle Handle
	Send   func(ctx context.Context, chatID, text string) error
	Log    *log.Logger

	mu    sync.Mutex
	state []taskState
}

type taskState struct {
	at        string // "HH:MM"
	every     time.Duration
	lastDay   string    // for "at": the day it last fired
	next      time.Time // for "every"
	validated bool
}

// Validate checks every task and returns the first problem.
func Validate(tasks []workspace.Task) error {
	for i, t := range tasks {
		name := t.Name
		if name == "" {
			name = fmt.Sprintf("task %d", i+1)
		}
		switch {
		case strings.TrimSpace(t.Prompt) == "":
			return fmt.Errorf("schedule: %s has no prompt", name)
		case !strings.Contains(t.To, ":"):
			return fmt.Errorf("schedule: %s needs \"to\", a chat like \"imsg:+15551234567\" or \"tg:12345\"", name)
		case (t.At == "") == (t.Every == ""):
			return fmt.Errorf("schedule: %s needs exactly one of \"at\" (like \"08:00\") or \"every\" (like \"2h\")", name)
		case t.At != "":
			if _, err := time.Parse("15:04", t.At); err != nil {
				return fmt.Errorf("schedule: %s: \"at\" must look like 08:00", name)
			}
		default:
			d, err := time.ParseDuration(t.Every)
			if err != nil || d < time.Minute {
				return fmt.Errorf("schedule: %s: \"every\" must be a duration of at least 1m, like 30m or 2h", name)
			}
		}
	}
	return nil
}

// Run checks the clock every 20 seconds until ctx ends.
func (r *Runner) Run(ctx context.Context) error {
	if err := Validate(r.Tasks); err != nil {
		return err
	}
	if r.Log == nil {
		r.Log = log.Default()
	}
	r.Check(ctx, time.Now())
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case now := <-t.C:
			r.Check(ctx, now)
		}
	}
}

// Check fires every task that is due at now. Exported for tests.
func (r *Runner) Check(ctx context.Context, now time.Time) {
	r.mu.Lock()
	if r.state == nil {
		r.state = make([]taskState, len(r.Tasks))
		for i, t := range r.Tasks {
			s := &r.state[i]
			s.at = t.At
			if t.Every != "" {
				s.every, _ = time.ParseDuration(t.Every)
				s.next = now.Add(s.every) // first run one interval after start
			}
			if t.At != "" && now.Format("15:04") > t.At {
				s.lastDay = now.Format("2006-01-02") // already past today's time: wait for tomorrow
			}
		}
	}
	var due []workspace.Task
	for i, t := range r.Tasks {
		s := &r.state[i]
		switch {
		case s.at != "":
			day := now.Format("2006-01-02")
			if now.Format("15:04") >= s.at && s.lastDay != day {
				s.lastDay = day
				due = append(due, t)
			}
		case !now.Before(s.next):
			s.next = now.Add(s.every)
			due = append(due, t)
		}
	}
	r.mu.Unlock()
	for _, t := range due {
		r.fire(ctx, t)
	}
}

func (r *Runner) fire(ctx context.Context, t workspace.Task) {
	send := func(s string) {
		if err := r.Send(ctx, t.To, s); err != nil && r.Log != nil {
			r.Log.Printf("schedule: %s: %v", t.Name, err)
		}
	}
	send(fmt.Sprintf("Scheduled task: %s", t.Name))
	r.Handle(ctx, t.To, t.Prompt, send)
}
