package schedule

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/workspace"
)

func TestAtFiresOncePerDayAndEveryOnInterval(t *testing.T) {
	var fired []string
	var sent []string
	r := &Runner{
		Tasks: []workspace.Task{
			{Name: "morning", At: "08:00", Prompt: "summarize Downloads", To: "imsg:+1555"},
			{Name: "check", Every: "30m", Prompt: "check inbox", To: "tg:1"},
		},
		Handle: func(_ context.Context, chat, text string, send func(string)) { fired = append(fired, chat+" "+text) },
		Send:   func(_ context.Context, chat, text string) error { sent = append(sent, chat+" "+text); return nil },
	}
	day := func(h, m int) time.Time { return time.Date(2026, 12, 20, h, m, 0, 0, time.Local) }
	ctx := context.Background()
	r.Check(ctx, day(7, 50))                                       // start: nothing due
	r.Check(ctx, day(8, 0))                                        // morning fires
	r.Check(ctx, day(8, 10))                                       // not again today
	r.Check(ctx, day(8, 20))                                       // 30m since start: check fires
	r.Check(ctx, day(8, 30))                                       // not yet
	r.Check(ctx, day(8, 50))                                       // check fires again
	r.Check(ctx, time.Date(2026, 12, 21, 8, 0, 30, 0, time.Local)) // next day: morning again (and check)
	want := []string{"imsg:+1555 summarize Downloads", "tg:1 check inbox", "tg:1 check inbox", "imsg:+1555 summarize Downloads", "tg:1 check inbox"}
	if strings.Join(fired, "|") != strings.Join(want, "|") {
		t.Fatalf("fired %q\nwant  %q", fired, want)
	}
	if sent[0] != "imsg:+1555 Scheduled task: morning" {
		t.Fatalf("sent %q", sent)
	}
}

func TestStartingAfterTheTimeWaitsForTomorrow(t *testing.T) {
	n := 0
	r := &Runner{Tasks: []workspace.Task{{Name: "m", At: "08:00", Prompt: "p", To: "tg:1"}},
		Handle: func(context.Context, string, string, func(string)) { n++ },
		Send:   func(context.Context, string, string) error { return nil }}
	r.Check(context.Background(), time.Date(2026, 12, 20, 15, 0, 0, 0, time.Local))
	if n != 0 {
		t.Fatal("fired late on the first day")
	}
}

func TestValidate(t *testing.T) {
	bad := []workspace.Task{
		{Name: "a", At: "8am", Prompt: "p", To: "tg:1"},
		{Name: "b", Every: "10s", Prompt: "p", To: "tg:1"},
		{Name: "c", At: "08:00", Every: "1h", Prompt: "p", To: "tg:1"},
		{Name: "d", At: "08:00", Prompt: "", To: "tg:1"},
		{Name: "e", At: "08:00", Prompt: "p", To: "nowhere"},
	}
	for _, task := range bad {
		if Validate([]workspace.Task{task}) == nil {
			t.Errorf("%s: accepted", task.Name)
		}
	}
	if err := Validate([]workspace.Task{{Name: "ok", Every: "2h", Prompt: "p", To: "slack:U1"}}); err != nil {
		t.Fatal(err)
	}
}
