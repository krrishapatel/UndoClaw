// Package channel defines what a chat app connection looks like, so the
// gateway treats Telegram, iMessage, Discord, Slack and Signal the same way:
// undo, approvals and the flag for outside text work identically on each.
package channel

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// Handler gets each message from an allowed sender. chatID starts with the
// channel's prefix (for example "tg:" or "imsg:"), so one gateway can serve
// every channel without two chats colliding. Replies go through send.
type Handler func(ctx context.Context, chatID, text string, send func(string))

// Channel is one chat app.
type Channel interface {
	// Prefix is the start of every chat id this channel produces, e.g. "tg".
	Prefix() string
	// Run receives messages until ctx ends.
	Run(ctx context.Context, h Handler) error
	// Send delivers a message to a chat id this channel produced. Used for
	// messages nobody asked for, such as scheduled task results.
	Send(ctx context.Context, chatID, text string) error
}

// Set runs several channels and routes outgoing messages by prefix.
type Set struct {
	mu       sync.Mutex
	channels map[string]Channel
}

// NewSet builds a set; two channels may not share a prefix.
func NewSet(cs ...Channel) (*Set, error) {
	s := &Set{channels: map[string]Channel{}}
	for _, c := range cs {
		if _, dup := s.channels[c.Prefix()]; dup {
			return nil, fmt.Errorf("two channels use the prefix %q", c.Prefix())
		}
		s.channels[c.Prefix()] = c
	}
	return s, nil
}

// Names lists the prefixes.
func (s *Set) Names() []string {
	var out []string
	for p := range s.channels {
		out = append(out, p)
	}
	return out
}

// Run runs every channel until ctx ends or one fails. A failing channel
// stops all of them, so a broken setup is noticed instead of half working.
func (s *Set) Run(ctx context.Context, h Handler) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, len(s.channels))
	for p, c := range s.channels {
		go func() {
			err := c.Run(ctx, h)
			if err != nil && ctx.Err() == nil {
				err = fmt.Errorf("%s: %w", p, err)
			} else {
				err = nil
			}
			errs <- err
		}()
	}
	var first error
	for range s.channels {
		if err := <-errs; err != nil && first == nil {
			first = err
			cancel()
		}
	}
	return first
}

// Send routes a message to the channel that owns chatID.
func (s *Set) Send(ctx context.Context, chatID, text string) error {
	prefix, _, ok := strings.Cut(chatID, ":")
	c, found := s.channels[prefix]
	if !ok || !found {
		return fmt.Errorf("no channel for chat %q", chatID)
	}
	return c.Send(ctx, chatID, text)
}

// Split cuts text into pieces of at most n bytes, at line breaks where it
// can and never inside a character. Chat apps cap message length.
func Split(s string, n int) []string {
	var out []string
	for len(s) > n {
		cut := n
		for cut > 0 && (s[cut]&0xC0) == 0x80 {
			cut--
		}
		if i := strings.LastIndexByte(s[:cut], '\n'); i > n/2 {
			cut = i + 1
		}
		out = append(out, s[:cut])
		s = s[cut:]
	}
	if s != "" {
		out = append(out, s)
	}
	return out
}
