// Package telegram is a chat channel over the Telegram Bot API, using long
// polling so it needs no public address: the bot runs on the Mac and asks
// Telegram for new messages.
//
// Only user ids on the allow list are answered. Anyone can find and message
// a Telegram bot, so without the list a stranger could run commands on this
// machine.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/channel"
)

// Bot polls Telegram and hands messages to a Handler.
type Bot struct {
	Token   string
	Allowed map[int64]bool
	API     string // default https://api.telegram.org
	Client  *http.Client
	Log     *log.Logger
}

type update struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		Text string `json:"text"`
		From struct {
			ID int64 `json:"id"`
		} `json:"from"`
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
	} `json:"message"`
}

// Run polls until ctx ends.
func (b *Bot) Run(ctx context.Context, h channel.Handler) error {
	b.defaults()
	var offset int64
	for ctx.Err() == nil {
		var ups []update
		err := b.call(ctx, "getUpdates", map[string]any{"offset": offset, "timeout": 30, "allowed_updates": []string{"message"}}, &ups)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			b.Log.Printf("telegram: %v; retrying in 5s", err)
			select {
			case <-time.After(5 * time.Second):
			case <-ctx.Done():
			}
			continue
		}
		for _, u := range ups {
			offset = u.UpdateID + 1
			if u.Message == nil || u.Message.Text == "" {
				continue
			}
			if !b.Allowed[u.Message.From.ID] {
				b.Log.Printf("telegram: ignored a message from user %d (not on the allow list)", u.Message.From.ID)
				continue
			}
			chat := u.Message.Chat.ID
			h(ctx, "tg:"+strconv.FormatInt(chat, 10), u.Message.Text, func(s string) { b.send(ctx, chat, s) })
		}
	}
	return ctx.Err()
}

// Prefix is "tg".
func (b *Bot) Prefix() string { return "tg" }

// Send delivers a message to a chat id like "tg:12345".
func (b *Bot) Send(ctx context.Context, chatID, text string) error {
	b.defaults()
	id, err := strconv.ParseInt(strings.TrimPrefix(chatID, "tg:"), 10, 64)
	if err != nil {
		return fmt.Errorf("bad telegram chat id %q", chatID)
	}
	b.send(ctx, id, text)
	return nil
}

func (b *Bot) defaults() {
	if b.API == "" {
		b.API = "https://api.telegram.org"
	}
	if b.Client == nil {
		b.Client = &http.Client{Timeout: 60 * time.Second}
	}
	if b.Log == nil {
		b.Log = log.Default()
	}
}

// send posts a reply, split into Telegram's 4096-character limit.
func (b *Bot) send(ctx context.Context, chat int64, text string) {
	for _, part := range channel.Split(channel.Plain(text), 4000) {
		if err := b.call(ctx, "sendMessage", map[string]any{"chat_id": chat, "text": part}, nil); err != nil {
			b.Log.Printf("telegram: send failed: %v", err)
			return
		}
	}
}

func (b *Bot) call(ctx context.Context, method string, args, result any) error {
	body, _ := json.Marshal(args)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.API+"/bot"+b.Token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.Client.Do(req)
	if err != nil {
		// The URL holds the token; drop it from the error.
		return fmt.Errorf("%s: request failed", method)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	var env struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("%s: bad response (HTTP %d)", method, resp.StatusCode)
	}
	if !env.OK {
		return fmt.Errorf("%s: %s", method, env.Description)
	}
	if result != nil {
		return json.Unmarshal(env.Result, result)
	}
	return nil
}
