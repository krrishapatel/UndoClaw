// Package imessage is a chat channel over Apple Messages on the Mac.
//
// Incoming texts are read from the Messages database
// (~/Library/Messages/chat.db) with the sqlite3 program that ships with
// macOS, opened read only. Replies are sent through the Messages app with
// AppleScript, passing the text as an argument so a message can never be
// run as script.
//
// Reading the database needs Full Disk Access for the program that runs
// UndoClaw (Terminal, or whatever starts it). That grant is wide: it lets
// the UndoClaw process read almost every file. The assistant's tools do not
// inherit it in practice, because every file tool checks the policy first
// and every shell command runs in the sandbox, which is built from the
// policy, not from what the parent process could reach.
//
// Only one-to-one chats with an allowed phone number or Apple ID are
// answered. Group chats are ignored, so someone else in a group cannot
// command the assistant.
package imessage

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/channel"
)

// Marker starts every reply. When you text yourself, your own replies come
// back into the database as new messages; the marker is how they are told
// apart from what you typed.
const Marker = "🦞 "

// Channel reads and sends iMessages.
type Channel struct {
	DB      string   // default ~/Library/Messages/chat.db
	Allowed []string // phone numbers and Apple IDs
	// Self is for a Mac signed in with your own Apple ID: you text
	// yourself, and those texts can be stored as sent by you. With Self
	// on, messages you send in the chat with your own allowed handle count
	// too. Leave it off if the allow list has anyone else's number, or
	// your texts to them would reach the assistant.
	Self    bool
	Debug   bool                                             // log every new message seen and whether it was answered
	Poll    time.Duration                                    // default 2s
	Sender  func(ctx context.Context, to, text string) error // default AppleScript
	Log     *log.Logger
	allowed map[string]bool
	recent  map[string]time.Time // text -> when it was last handled, to drop duplicate copies
	started func()               // tests: called once Run has noted where history ends
}

func (c *Channel) Prefix() string { return "imsg" }

type row struct {
	ID     int64  `json:"id"`
	Text   string `json:"text"`
	Body   string `json:"body"`
	FromMe int    `json:"from_me"`
	Handle string `json:"handle"`
	Chat   string `json:"chat"`
	Style  int    `json:"style"`
	Room   string `json:"room"`
}

// address is who the chat is with. Some messages, such as ones synced
// from another device, are stored with no chat attached; for those the
// handle says who it is with.
func (r row) address() string {
	if r.Chat != "" {
		return r.Chat
	}
	return r.Handle
}

// direct reports whether the message is in a one-to-one chat. A message
// with no chat attached counts as one-to-one only if it carries no group
// name either.
func (r row) direct() bool {
	if r.Chat != "" {
		return r.Style == directChat
	}
	return r.Room == "" && r.Handle != ""
}

// style values in the chat table
const directChat = 45

func (c *Channel) setup() error {
	if c.DB == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		c.DB = filepath.Join(home, "Library", "Messages", "chat.db")
	}
	if c.Poll == 0 {
		c.Poll = 2 * time.Second
	}
	if c.Sender == nil {
		c.Sender = appleScriptSend
	}
	if c.Log == nil {
		c.Log = log.Default()
	}
	c.recent = map[string]time.Time{}
	c.allowed = map[string]bool{}
	for _, a := range c.Allowed {
		c.allowed[Normalize(a)] = true
	}
	if len(c.allowed) == 0 {
		return errors.New("no allowed phone numbers or Apple IDs")
	}
	return nil
}

// Run polls the database for new messages.
func (c *Channel) Run(ctx context.Context, h channel.Handler) error {
	if err := c.setup(); err != nil {
		return err
	}
	last, err := c.maxID(ctx)
	if err != nil {
		return err
	}
	if c.started != nil {
		c.started()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.Poll):
		}
		rows, err := c.since(ctx, last)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			c.Log.Printf("imessage: %v", err)
			continue
		}
		for _, r := range rows {
			last = max(last, r.ID)
			text := r.Text
			if text == "" {
				text = DecodeBody(r.Body)
			}
			ok := c.accept(r, text)
			if c.Debug {
				preview := []rune(text)
				if len(preview) > 20 {
					preview = preview[:20]
				}
				c.Log.Printf("imessage debug: id=%d from_me=%d handle=%q chat=%q style=%d text=%q answered=%v",
					r.ID, r.FromMe, r.Handle, r.address(), r.Style, string(preview), ok)
			}
			if !ok {
				continue
			}
			// A text to yourself can be stored twice, once sent and once
			// received. Handle the same words in the same chat only once
			// within a few seconds.
			key := Normalize(r.address()) + "\x00" + text
			if t, seen := c.recent[key]; seen && time.Since(t) < 15*time.Second {
				continue
			}
			c.recent[key] = time.Now()
			to := r.Handle
			if to == "" || r.FromMe != 0 {
				to = r.address()
			}
			h(ctx, "imsg:"+Normalize(to), text, func(s string) {
				if err := c.send(ctx, to, s); err != nil {
					c.Log.Printf("imessage: send failed: %v", err)
				}
			})
		}
	}
}

func (c *Channel) accept(r row, text string) bool {
	switch {
	case !r.direct():
		return false
	case r.FromMe != 0 && !(c.Self && c.allowed[Normalize(r.address())]):
		return false
	case r.FromMe == 0 && !c.allowed[Normalize(r.Handle)]:
		return false
	case strings.TrimSpace(text) == "" || strings.HasPrefix(text, Marker):
		return false
	}
	return true
}

// Send delivers a message to a chat id like "imsg:+15551234567".
func (c *Channel) Send(ctx context.Context, chatID, text string) error {
	if c.Sender == nil {
		if err := c.setup(); err != nil {
			return err
		}
	}
	return c.send(ctx, strings.TrimPrefix(chatID, "imsg:"), text)
}

func (c *Channel) send(ctx context.Context, to, text string) error {
	for _, part := range channel.Split(channel.Plain(text), 4000) {
		if err := c.Sender(ctx, to, Marker+part); err != nil {
			return err
		}
	}
	return nil
}

func (c *Channel) maxID(ctx context.Context) (int64, error) {
	var out []struct {
		ID *int64 `json:"id"`
	}
	if err := c.query(ctx, "SELECT MAX(ROWID) AS id FROM message;", &out); err != nil {
		return 0, err
	}
	if len(out) == 0 || out[0].ID == nil {
		return 0, nil
	}
	return *out[0].ID, nil
}

func (c *Channel) since(ctx context.Context, last int64) ([]row, error) {
	q := fmt.Sprintf(`SELECT m.ROWID AS id, COALESCE(m.text,'') AS text, COALESCE(hex(m.attributedBody),'') AS body,
  m.is_from_me AS from_me, COALESCE(h.id,'') AS handle, COALESCE(ch.chat_identifier,'') AS chat, COALESCE(ch.style,0) AS style,
  COALESCE(m.cache_roomnames,'') AS room
FROM message m
LEFT JOIN handle h ON m.handle_id = h.ROWID
LEFT JOIN chat_message_join cmj ON cmj.message_id = m.ROWID
LEFT JOIN chat ch ON ch.ROWID = cmj.chat_id
WHERE m.ROWID > %d ORDER BY m.ROWID LIMIT 200;`, last)
	var rows []row
	return rows, c.query(ctx, q, &rows)
}

func (c *Channel) query(ctx context.Context, q string, out any) error {
	// Wait for Messages if it is writing, instead of failing with "database is locked".
	cmd := exec.CommandContext(ctx, "/usr/bin/sqlite3", "-readonly", "-json", "-cmd", ".timeout 5000", c.DB, q)
	b, err := cmd.Output()
	if err != nil {
		msg := err.Error()
		if ee, ok := err.(*exec.ExitError); ok {
			msg = strings.TrimSpace(string(ee.Stderr))
		}
		if strings.Contains(msg, "authorization denied") || strings.Contains(msg, "unable to open") {
			return fmt.Errorf("cannot read %s: give Full Disk Access to the app that runs UndoClaw (System Settings, Privacy & Security, Full Disk Access): %s", c.DB, msg)
		}
		return fmt.Errorf("sqlite3: %s", msg)
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return nil // no rows
	}
	return json.Unmarshal(b, out)
}

const sendScript = `on run argv
	set target to item 1 of argv
	set msg to item 2 of argv
	tell application "Messages"
		set svc to 1st account whose service type = iMessage
		send msg to participant target of svc
	end tell
end run`

// appleScriptSend sends through the Messages app. The script is fixed; the
// recipient and text arrive as arguments, so nothing in a message can
// change what the script does.
func appleScriptSend(ctx context.Context, to, text string) error {
	cmd := exec.CommandContext(ctx, "/usr/bin/osascript", "-", to, text)
	cmd.Stdin = strings.NewReader(sendScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("osascript: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Normalize makes handles comparable: Apple IDs lower case, phone numbers
// reduced to + and digits.
func Normalize(h string) string {
	h = strings.TrimSpace(h)
	if strings.Contains(h, "@") {
		return strings.ToLower(h)
	}
	var b strings.Builder
	for _, r := range h {
		if r == '+' || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// DecodeBody pulls the text out of the attributedBody column. Newer macOS
// versions leave message.text empty and store the text there, inside an
// archived NSAttributedString. The string follows the class name
// "NSString", five bytes of header, and a length: one byte, or 0x81
// followed by two bytes little endian, or 0x82 followed by three.
func DecodeBody(hexBody string) string {
	b, err := hex.DecodeString(hexBody)
	if err != nil || len(b) == 0 {
		return ""
	}
	_, rest, ok := strings.Cut(string(b), "NSString")
	if !ok || len(rest) < 6 {
		return ""
	}
	p := []byte(rest[5:])
	var n, start int
	switch p[0] {
	case 0x81:
		if len(p) < 3 {
			return ""
		}
		n, start = int(p[1])|int(p[2])<<8, 3
	case 0x82:
		if len(p) < 4 {
			return ""
		}
		n, start = int(p[1])|int(p[2])<<8|int(p[3])<<16, 4
	default:
		n, start = int(p[0]), 1
	}
	if start+n > len(p) {
		return ""
	}
	return string(p[start : start+n])
}
