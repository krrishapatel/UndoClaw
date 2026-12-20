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

func TestPlain(t *testing.T) {
	cases := map[string]string{
		"I made `ideas.md` in `~/.undoclaw/files/`.":     "I made ideas.md in ~/.undoclaw/files/.",
		"1. **Personal Reading Tracker:** log books":     "1. Personal Reading Tracker: log books",
		"## Ideas\n- one\n- two":                         "Ideas\n• one\n• two",
		"see [the docs](https://go.dev) for *more* info": "see the docs (https://go.dev) for more info",
		"```go\nfmt.Println(1)\n```":                     "fmt.Println(1)",
		"2 * 3 * 4 = 24, and file_name_here stays":       "2 * 3 * 4 = 24, and file_name_here stays",
		"(4,547 tokens in, 747 out, about 2.8¢)":         "(4,547 tokens in, 747 out, about 2.8¢)",
	}
	for in, want := range cases {
		if got := Plain(in); got != want {
			t.Errorf("Plain(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}
