package cost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/agent"
)

func TestDollars(t *testing.T) {
	// 1M input at $4 + 100k output at $20 + 1M cache reads at $0.20 = $6.20
	d, ok := Dollars(agent.Usage{Model: "claude-opus-5-5", Input: 1_000_000, Output: 100_000, CacheRead: 1_000_000})
	if !ok || d < 6.199 || d > 6.201 {
		t.Fatalf("got %v %v", d, ok)
	}
	if _, ok := Dollars(agent.Usage{Model: "some-other-model"}); ok {
		t.Fatal("unknown model priced")
	}
	if got := Line(agent.Usage{Model: "claude-opus-5-5", Input: 3000, CacheRead: 1200, Output: 450}); got != "(4,200 tokens in, 450 out, about 2.1¢)" {
		t.Fatalf("line: %s", got)
	}
}

func TestLedgerSummary(t *testing.T) {
	l := &Ledger{Path: filepath.Join(t.TempDir(), "usage.jsonl")}
	for i := 0; i < 3; i++ {
		l.Add("cli", agent.Usage{Model: "claude-opus-5-5", Input: 10_000, Output: 1_000})
	}
	s, err := l.Summary(time.Now())
	if err != nil || !strings.Contains(s, "Today: about 18.0¢") || !strings.Contains(s, "3 replies") {
		t.Fatalf("%v\n%s", err, s)
	}
}

func TestLedgerKeepsTurnsAfterAHalfWrittenLine(t *testing.T) {
	l := &Ledger{Path: filepath.Join(t.TempDir(), "usage.jsonl")}
	u := agent.Usage{Model: "claude-opus-5-5", Input: 10_000, Output: 1_000}
	l.Add("cli", u)
	b, _ := os.ReadFile(l.Path)
	os.WriteFile(l.Path, append(b, b[:len(b)/2]...), 0o600)
	l.Add("cli", u)
	if s, err := l.Summary(time.Now()); err != nil || !strings.Contains(s, "2 replies") {
		t.Fatalf("%v\n%s", err, s)
	}
}
