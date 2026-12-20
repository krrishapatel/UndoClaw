package channel

import (
	"regexp"
	"strings"
)

var (
	fence     = regexp.MustCompile("(?m)^```[a-zA-Z0-9_-]*\\s*$\\n?")
	heading   = regexp.MustCompile(`(?m)^#{1,6}\s+`)
	bold      = regexp.MustCompile(`\*\*([^*\n]+)\*\*|__([^_\n]+)__`)
	italic    = regexp.MustCompile(`(^|[\s(])\*([^*\s][^*\n]*?)\*([\s).,!?:;]|$)`)
	code      = regexp.MustCompile("`([^`\n]+)`")
	link      = regexp.MustCompile(`\[([^\]\n]+)\]\((https?://[^)\s]+)\)`)
	bullet    = regexp.MustCompile(`(?m)^(\s*)[*+-]\s+`)
	threeDash = regexp.MustCompile(`(?m)^\s*(-{3,}|\*{3,})\s*$\n?`)
)

// Plain turns markdown into plain text for chat apps that show it raw,
// such as iMessage, Signal and Telegram: **bold** becomes bold, `code`
// becomes code, [text](url) becomes "text (url)", and bullets become •.
func Plain(s string) string {
	s = fence.ReplaceAllString(s, "")
	s = threeDash.ReplaceAllString(s, "")
	s = heading.ReplaceAllString(s, "")
	s = link.ReplaceAllString(s, "$1 ($2)")
	s = bold.ReplaceAllString(s, "$1$2")
	s = italic.ReplaceAllString(s, "$1$2$3")
	s = code.ReplaceAllString(s, "$1")
	s = bullet.ReplaceAllString(s, "$1• ")
	return strings.TrimSpace(s)
}
