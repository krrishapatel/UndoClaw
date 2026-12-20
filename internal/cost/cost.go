// Package cost turns token counts into dollars and keeps a running record
// in usage.jsonl, so the user always knows what the assistant costs.
package cost

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/agent"
)

// Price is dollars per million tokens.
type Price struct {
	Input, Output, CacheRead, CacheWrite float64
}

// Prices are list prices for the Claude API. Cache writes are billed at
// 1.25 times the input rate (five-minute cache). Update this table when
// prices change; a model missing from it shows tokens only.
var Prices = map[string]Price{
	"claude-opus-5-5":   {Input: 4, Output: 20, CacheRead: 0.20, CacheWrite: 5},
	"claude-sonnet-5-5": {Input: 2, Output: 10, CacheRead: 0.10, CacheWrite: 2.5},
	"claude-haiku-5-5":  {Input: 0.10, Output: 0.50, CacheRead: 0.01, CacheWrite: 0.125},
}

// Dollars prices a usage. ok is false for a model not in the table.
func Dollars(u agent.Usage) (float64, bool) {
	p, ok := Prices[u.Model]
	if !ok {
		return 0, false
	}
	return (float64(u.Input)*p.Input + float64(u.Output)*p.Output +
		float64(u.CacheRead)*p.CacheRead + float64(u.CacheWrite)*p.CacheWrite) / 1e6, true
}

// Line is the short note shown after a reply.
func Line(u agent.Usage) string {
	in := u.Input + u.CacheRead + u.CacheWrite
	s := fmt.Sprintf("%s tokens in, %s out", comma(in), comma(u.Output))
	if d, ok := Dollars(u); ok {
		s += ", about " + Money(d)
	}
	return "(" + s + ")"
}

// Money formats small amounts in cents.
func Money(d float64) string {
	if d < 1 {
		c := d * 100
		if c < 0.1 {
			return "under 0.1¢"
		}
		return fmt.Sprintf("%.1f¢", c)
	}
	return fmt.Sprintf("$%.2f", d)
}

func comma(n int64) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// Ledger appends one line per turn to a file.
type Ledger struct {
	Path string
	mu   sync.Mutex
}

type record struct {
	Time time.Time `json:"time"`
	Chat string    `json:"chat"`
	agent.Usage
}

// Add records a turn's usage.
func (l *Ledger) Add(chat string, u agent.Usage) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, _ := json.Marshal(record{Time: time.Now(), Chat: chat, Usage: u})
	f, err := os.OpenFile(l.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Summary totals today, the last 30 days and everything.
func (l *Ledger) Summary(now time.Time) (string, error) {
	f, err := os.Open(l.Path)
	if os.IsNotExist(err) {
		return "No usage recorded yet.", nil
	} else if err != nil {
		return "", err
	}
	defer f.Close()
	var today, month, all float64
	var turns int
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	for sc.Scan() {
		var r record
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue
		}
		d, _ := Dollars(r.Usage)
		all += d
		turns++
		if !r.Time.Before(start) {
			today += d
		}
		if r.Time.After(now.AddDate(0, 0, -30)) {
			month += d
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Today: about %s\nLast 30 days: about %s\nAll time: about %s over %d %s\n", Money(today), Money(month), Money(all), turns, plural(turns))
	b.WriteString("Estimates from list prices; your Claude Console shows the exact bill.")
	return b.String(), sc.Err()
}

func plural(n int) string {
	if n == 1 {
		return "reply"
	}
	return "replies"
}
