// Package slack is a chat channel over a Slack app's direct messages.
//
// It uses Slack's Web API and checks each allowed member's direct message
// conversation every few seconds, so it needs no extra library and no
// public address. The app needs the bot scopes im:history, im:write and
// chat:write. Only direct messages from allowed member ids are answered.
package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/channel"
)

// Bot polls direct messages.
type Bot struct {
	Token   string
	Allowed []string // Slack member ids, like U012ABCDEF
	API     string   // default https://slack.com/api
	Poll    time.Duration
	Client  *http.Client
	Log     *log.Logger

	dms map[string]string // member id -> conversation id
}

func (b *Bot) Prefix() string { return "slack" }

type message struct {
	TS      string `json:"ts"`
	Text    string `json:"text"`
	User    string `json:"user"`
	BotID   string `json:"bot_id"`
	Subtype string `json:"subtype"`
}

func (b *Bot) setup(ctx context.Context) error {
	if b.API == "" {
		b.API = "https://slack.com/api"
	}
	if b.Poll == 0 {
		b.Poll = 3 * time.Second
	}
	if b.Client == nil {
		b.Client = &http.Client{Timeout: 30 * time.Second}
	}
	if b.Log == nil {
		b.Log = log.Default()
	}
	if b.dms != nil {
		return nil
	}
	b.dms = map[string]string{}
	for _, u := range b.Allowed {
		var r struct {
			Channel struct {
				ID string `json:"id"`
			} `json:"channel"`
		}
		if err := b.call(ctx, "conversations.open", map[string]any{"users": u}, &r); err != nil {
			return fmt.Errorf("open a direct message with %s: %w", u, err)
		}
		b.dms[u] = r.Channel.ID
	}
	return nil
}

// Run polls until ctx ends.
func (b *Bot) Run(ctx context.Context, h channel.Handler) error {
	if err := b.setup(ctx); err != nil {
		return err
	}
	last := map[string]string{}
	for u, ch := range b.dms {
		ms, err := b.history(ctx, ch, "", 1)
		if err != nil {
			return err
		}
		if len(ms) > 0 {
			last[u] = ms[0].TS
		} else {
			last[u] = strconv.FormatInt(time.Now().Unix(), 10)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(b.Poll):
		}
		for u, ch := range b.dms {
			ms, err := b.history(ctx, ch, last[u], 50)
			if err != nil {
				if ctx.Err() == nil {
					b.Log.Printf("slack: %v", err)
				}
				continue
			}
			slices.Reverse(ms) // Slack returns newest first
			for _, m := range ms {
				if m.TS == last[u] {
					continue
				}
				last[u] = m.TS
				if m.User != u || m.BotID != "" || m.Subtype != "" || strings.TrimSpace(m.Text) == "" {
					continue
				}
				user := u
				h(ctx, "slack:"+u, unescape(m.Text), func(s string) {
					if err := b.Send(ctx, "slack:"+user, s); err != nil {
						b.Log.Printf("slack: send failed: %v", err)
					}
				})
			}
		}
	}
}

func (b *Bot) history(ctx context.Context, ch, oldest string, limit int) ([]message, error) {
	args := map[string]any{"channel": ch, "limit": limit}
	if oldest != "" {
		args["oldest"] = oldest
	}
	var r struct {
		Messages []message `json:"messages"`
	}
	return r.Messages, b.call(ctx, "conversations.history", args, &r)
}

// Send delivers a message to "slack:<member id>".
func (b *Bot) Send(ctx context.Context, chatID, text string) error {
	if err := b.setup(ctx); err != nil {
		return err
	}
	ch, ok := b.dms[strings.TrimPrefix(chatID, "slack:")]
	if !ok {
		return fmt.Errorf("not an allowed slack member: %s", chatID)
	}
	for _, part := range channel.Split(text, 3500) {
		if err := b.call(ctx, "chat.postMessage", map[string]any{"channel": ch, "text": part}, nil); err != nil {
			return err
		}
	}
	return nil
}

// call makes one Web API request. Reads go as form GETs and writes as JSON
// POSTs, which every method accepts. A rate limit is waited out once.
func (b *Bot) call(ctx context.Context, method string, args map[string]any, out any) error {
	for attempt := 0; ; attempt++ {
		var req *http.Request
		var err error
		if method == "conversations.history" {
			q := url.Values{}
			for k, v := range args {
				q.Set(k, fmt.Sprint(v))
			}
			req, err = http.NewRequestWithContext(ctx, "GET", b.API+"/"+method+"?"+q.Encode(), nil)
		} else {
			j, _ := json.Marshal(args)
			req, err = http.NewRequestWithContext(ctx, "POST", b.API+"/"+method, bytes.NewReader(j))
			if err == nil {
				req.Header.Set("Content-Type", "application/json; charset=utf-8")
			}
		}
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+b.Token)
		resp, err := b.Client.Do(req)
		if err != nil {
			return fmt.Errorf("%s: request failed", method)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests && attempt == 0 {
			wait, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			select {
			case <-time.After(time.Duration(wait)*time.Second + 100*time.Millisecond):
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		var env struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return fmt.Errorf("%s: bad response (HTTP %d)", method, resp.StatusCode)
		}
		if !env.OK {
			return fmt.Errorf("%s: %s", method, env.Error)
		}
		if out != nil {
			return json.Unmarshal(raw, out)
		}
		return nil
	}
}

// unescape undoes Slack's escaping of &, < and > in message text.
func unescape(s string) string {
	return strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&").Replace(s)
}
