package channel

import (
	"strings"
	"testing"
)

func TestSplitKeepsLongRepliesUnderTheLimit(t *testing.T) {
	s := strings.Repeat("line of text é🦞\n", 1000)
	parts := Split(s, 4000)
	if strings.Join(parts, "") != s {
		t.Fatal("split lost text")
	}
	for _, p := range parts {
		if len(p) > 4000 || !strings.HasSuffix(p, "\n") && p != parts[len(parts)-1] {
			t.Fatalf("bad part (%d bytes)", len(p))
		}
	}
}
