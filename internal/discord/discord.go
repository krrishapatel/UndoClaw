// Package discord is a chat channel over a Discord bot's direct messages.
//
// It uses Discord's HTTP API and checks each allowed user's direct message
// channel every few seconds, so it needs no extra library and no public
// address. Only direct messages from allowed user ids are answered; the bot
// must share a server with you so it can open a direct message.
package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/channel"
)

// Bot polls direct messages.
type Bot struct {
	Token   string
	Allowed []string // Discord user ids
	API     string   // default https://discord.com/api/v10
	Poll    time.Duration
	Client  *http.Client
	Log     *log.Logger

	dms map[string]string // user id -> DM channel id
}

func (b *Bot) Prefix() string { return "discord" }

type message struct {
	ID      string `json:"id"`
	Content string `json:"content"`
	Author  struct {
		ID  string `json:"id"`
		Bot bool   `json:"bot"`
	} `json:"author"`
}

func (b *Bot) setup(ctx context.Context) error {
	if b.API == "" {
		b.API = "https://discord.com/api/v10"
	}
	if b.Poll == 0 {
		b.Poll = 2 * time.Second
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
		var ch struct {
			ID string `json:"id"`
		}
		if err := b.call(ctx, "POST", "/users/@me/channels", map[string]any{"recipient_id": u}, &ch); err != nil {
			return fmt.Errorf("open a direct message with %s: %w", u, err)
		}
		b.dms[u] = ch.ID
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
		var ms []message
		if err := b.call(ctx, "GET", "/channels/"+ch+"/messages?limit=1", nil, &ms); err != nil {
			return err
		}
		if len(ms) > 0 {
			last[u] = ms[0].ID
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(b.Poll):
		}
		for u, ch := range b.dms {
			path := "/channels/" + ch + "/messages?limit=50"
			if last[u] != "" {
				path += "&after=" + last[u]
			}
			var ms []message
			if err := b.call(ctx, "GET", path, nil, &ms); err != nil {
				if ctx.Err() == nil {
					b.Log.Printf("discord: %v", err)
				}
				continue
			}
			slices.Reverse(ms) // Discord returns newest first
			for _, m := range ms {
				last[u] = m.ID
				if m.Author.ID != u || m.Author.Bot || strings.TrimSpace(m.Content) == "" {
					continue
				}
				user := u
				h(ctx, "discord:"+u, m.Content, func(s string) {
					if err := b.Send(ctx, "discord:"+user, s); err != nil {
						b.Log.Printf("discord: send failed: %v", err)
					}
				})
			}
		}
	}
}

// Send delivers a message to "discord:<user id>".
func (b *Bot) Send(ctx context.Context, chatID, text string) error {
	if err := b.setup(ctx); err != nil {
		return err
	}
	ch, ok := b.dms[strings.TrimPrefix(chatID, "discord:")]
	if !ok {
		return fmt.Errorf("not an allowed discord user: %s", chatID)
	}
	for _, part := range channel.Split(text, 1900) {
		if err := b.call(ctx, "POST", "/channels/"+ch+"/messages", map[string]any{"content": part}, nil); err != nil {
			return err
		}
	}
	return nil
}

// call makes one request, waiting and retrying once when rate limited.
func (b *Bot) call(ctx context.Context, method, path string, body, out any) error {
	for attempt := 0; ; attempt++ {
		var r io.Reader
		if body != nil {
			j, _ := json.Marshal(body)
			r = bytes.NewReader(j)
		}
		req, err := http.NewRequestWithContext(ctx, method, b.API+path, r)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bot "+b.Token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "DiscordBot (https://github.com/krrishapatel/UndoClaw, 0.1)")
		resp, err := b.Client.Do(req)
		if err != nil {
			return fmt.Errorf("%s %s: request failed", method, strings.SplitN(path, "?", 2)[0])
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests && attempt == 0 {
			var rl struct {
				RetryAfter float64 `json:"retry_after"`
			}
			json.Unmarshal(raw, &rl)
			select {
			case <-time.After(time.Duration(rl.RetryAfter*1000)*time.Millisecond + 100*time.Millisecond):
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if resp.StatusCode >= 300 {
			return fmt.Errorf("%s %s: HTTP %d: %.200s", method, strings.SplitN(path, "?", 2)[0], resp.StatusCode, raw)
		}
		if out != nil {
			return json.Unmarshal(raw, out)
		}
		return nil
	}
}
