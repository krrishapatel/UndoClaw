// Package signal is a chat channel over Signal, through signal-cli
// (https://github.com/AsamK/signal-cli), which must be installed and
// registered or linked to the bot's own number first.
//
// The bot needs a Signal number of its own. Messages from allowed numbers
// in one-to-one chats are answered; group messages are ignored.
package signal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/channel"
)

// Client runs signal-cli.
type Client struct {
	Account string        // the bot's number, e.g. +15550001111
	Allowed []string      // numbers allowed to talk to it
	CLI     string        // path to signal-cli; default "signal-cli"
	Retry   time.Duration // wait after a failed receive; default 5s
	Log     *log.Logger
}

func (c *Client) Prefix() string { return "signal" }

type envelope struct {
	Envelope struct {
		SourceNumber string `json:"sourceNumber"`
		Source       string `json:"source"`
		DataMessage  *struct {
			Message   string          `json:"message"`
			GroupInfo json.RawMessage `json:"groupInfo"`
		} `json:"dataMessage"`
	} `json:"envelope"`
}

func (c *Client) setup() error {
	if c.CLI == "" {
		c.CLI = "signal-cli"
	}
	if c.Log == nil {
		c.Log = log.Default()
	}
	if c.Retry == 0 {
		c.Retry = 5 * time.Second
	}
	if c.Account == "" || len(c.Allowed) == 0 {
		return errors.New("signal needs signal_account and signal_allowed")
	}
	if _, err := exec.LookPath(c.CLI); err != nil {
		return fmt.Errorf("signal-cli not found (%s); install it and register the bot's number first", c.CLI)
	}
	return nil
}

// Run receives in a loop until ctx ends.
func (c *Client) Run(ctx context.Context, h channel.Handler) error {
	if err := c.setup(); err != nil {
		return err
	}
	allowed := map[string]bool{}
	for _, a := range c.Allowed {
		allowed[a] = true
	}
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, c.CLI, "-a", c.Account, "-o", "json", "receive", "--timeout", "5")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			c.Log.Printf("signal: %v: %s", err, strings.TrimSpace(stderr.String()))
			select {
			case <-time.After(c.Retry):
			case <-ctx.Done():
			}
			continue
		}
		sc := bufio.NewScanner(bytes.NewReader(out))
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var e envelope
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				continue
			}
			from := e.Envelope.SourceNumber
			if from == "" {
				from = e.Envelope.Source
			}
			dm := e.Envelope.DataMessage
			if dm == nil || len(dm.GroupInfo) > 0 || !allowed[from] || strings.TrimSpace(dm.Message) == "" {
				continue
			}
			h(ctx, "signal:"+from, dm.Message, func(s string) {
				if err := c.Send(ctx, "signal:"+from, s); err != nil {
					c.Log.Printf("signal: send failed: %v", err)
				}
			})
		}
	}
	return ctx.Err()
}

// Send delivers a message to "signal:<number>". The text goes in on
// standard input, so nothing in it can be read as a command-line option.
func (c *Client) Send(ctx context.Context, chatID, text string) error {
	if err := c.setup(); err != nil {
		return err
	}
	to := strings.TrimPrefix(chatID, "signal:")
	for _, part := range channel.Split(channel.Plain(text), 4000) {
		cmd := exec.CommandContext(ctx, c.CLI, "-a", c.Account, "send", "--message-from-stdin", "--", to)
		cmd.Stdin = strings.NewReader(part)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("signal-cli send: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}
