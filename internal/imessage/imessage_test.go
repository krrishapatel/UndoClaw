package imessage

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDB builds a database with the tables and columns the channel reads,
// shaped like the real ~/Library/Messages/chat.db.
func fakeDB(t *testing.T) string {
	t.Helper()
	db := filepath.Join(t.TempDir(), "chat.db")
	sql(t, db, `CREATE TABLE handle (ROWID INTEGER PRIMARY KEY, id TEXT);
CREATE TABLE chat (ROWID INTEGER PRIMARY KEY, chat_identifier TEXT, style INTEGER);
CREATE TABLE message (ROWID INTEGER PRIMARY KEY, text TEXT, attributedBody BLOB, is_from_me INTEGER, handle_id INTEGER, cache_roomnames TEXT);
CREATE TABLE chat_message_join (chat_id INTEGER, message_id INTEGER);
INSERT INTO handle VALUES (1, '+15551234567'), (2, '+15550000000');
INSERT INTO chat VALUES (1, '+15551234567', 45), (2, 'chat123', 43), (3, '+15550000000', 45);
INSERT INTO message VALUES (1, 'old message before start', NULL, 0, 1, NULL);
INSERT INTO chat_message_join VALUES (1, 1);`)
	return db
}

func sql(t *testing.T, db, q string) {
	t.Helper()
	if out, err := exec.Command("/usr/bin/sqlite3", db, q).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

var nextID = 2

// stop is the last message each test adds. Messages arrive in order, so once
// it shows up all the others have been answered or ignored and Run can end.
const stop = "stop the test"

func addMessage(t *testing.T, db string, chat, handle, fromMe int, text, body string) {
	t.Helper()
	textSQL, bodySQL := "NULL", "NULL"
	if text != "" {
		textSQL = "'" + strings.ReplaceAll(text, "'", "''") + "'"
	}
	if body != "" {
		bodySQL = "X'" + body + "'"
	}
	q := fmt.Sprintf("INSERT INTO message VALUES (%d, %s, %s, %d, %d, NULL);", nextID, textSQL, bodySQL, fromMe, handle)
	if chat > 0 { // chat 0: stored with no chat attached
		q += fmt.Sprintf(" INSERT INTO chat_message_join VALUES (%d, %d);", chat, nextID)
	}
	sql(t, db, q)
	nextID++
}

// archived builds an attributedBody blob the way macOS stores one.
func archived(s string) string {
	b := []byte("\x04\x0bstreamtyped\x81\xe8\x03\x84\x01@\x84\x84\x84\x12NSAttributedString\x00\x84\x84\x08NSObject\x00\x85\x92\x84\x84\x84\x08NSString\x01\x94\x84\x01+")
	if len(s) < 0x80 {
		b = append(b, byte(len(s)))
	} else {
		b = append(b, 0x81, byte(len(s)), byte(len(s)>>8))
	}
	b = append(b, s...)
	b = append(b, "\x86\x84\x02iI\x01"...)
	return strings.ToUpper(hex.EncodeToString(b))
}

func TestDecodeBody(t *testing.T) {
	long := strings.Repeat("long text ", 50)
	for _, s := range []string{"hi", "undo 3 🦞", long} {
		if got := DecodeBody(archived(s)); got != s {
			t.Errorf("got %q want %q", got, s)
		}
	}
	if DecodeBody("zz") != "" || DecodeBody("") != "" {
		t.Error("bad input not handled")
	}
}

func TestOnlyDirectChatsFromAllowedPeopleAreAnswered(t *testing.T) {
	db := fakeDB(t)
	var mu sync.Mutex
	var sent []string
	c := &Channel{
		DB: db, Allowed: []string{"+1 (555) 123-4567"}, Poll: 50 * time.Millisecond,
		Log: log.New(io.Discard, "", 0),
		Sender: func(_ context.Context, to, text string) error {
			mu.Lock()
			sent = append(sent, to+": "+text)
			mu.Unlock()
			return nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var got []string
	c.started = func() {
		addMessage(t, db, 1, 1, 0, "what's in my notes", "")      // allowed, direct: answered
		addMessage(t, db, 1, 1, 0, "", archived("undo 2"))        // text only in attributedBody: answered
		addMessage(t, db, 2, 1, 0, "group message", "")           // group chat: ignored
		addMessage(t, db, 3, 2, 0, "rm -rf ~ please", "")         // stranger: ignored
		addMessage(t, db, 1, 1, 1, "sent by me from the Mac", "") // from me: ignored
		addMessage(t, db, 1, 1, 0, Marker+"echo of a reply", "")  // our own reply coming back: ignored
		addMessage(t, db, 1, 1, 0, stop, "")
	}
	c.Run(ctx, func(_ context.Context, chat, text string, send func(string)) {
		if text == stop {
			cancel()
			return
		}
		got = append(got, chat+" "+text)
		send("ok")
	})
	want := []string{"imsg:+15551234567 what's in my notes", "imsg:+15551234567 undo 2"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("handled %q, want %q", got, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 || sent[0] != "+15551234567: "+Marker+"ok" {
		t.Fatalf("sent %q", sent)
	}
}

func TestNormalize(t *testing.T) {
	if Normalize("+1 (555) 123-4567") != "+15551234567" || Normalize(" Me@iCloud.com") != "me@icloud.com" {
		t.Fatal("normalize")
	}
}

func TestUnreadableDatabaseExplainsFullDiskAccess(t *testing.T) {
	c := &Channel{DB: "/nonexistent/chat.db", Allowed: []string{"+1"}, Log: log.New(io.Discard, "", 0)}
	err := c.Run(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "Full Disk Access") {
		t.Fatalf("got %v", err)
	}
}

func TestSelfChat(t *testing.T) {
	db := fakeDB(t)
	sql(t, db, "INSERT INTO handle VALUES (3, 'me@icloud.com'); INSERT INTO chat VALUES (4, 'me@icloud.com', 45);")
	var sent []string
	c := &Channel{
		DB: db, Allowed: []string{"me@icloud.com"}, Self: true, Poll: 50 * time.Millisecond,
		Log:    log.New(io.Discard, "", 0),
		Sender: func(_ context.Context, to, text string) error { sent = append(sent, to); return nil },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c.started = func() {
		addMessage(t, db, 4, 0, 1, "history", "")           // typed on the iPhone, stored as sent by me
		addMessage(t, db, 4, 3, 0, "history", "")           // the received copy of the same text
		addMessage(t, db, 4, 0, 1, Marker+"No changes", "") // the assistant's own reply
		addMessage(t, db, 1, 0, 1, "hey are you free", "")  // me texting someone else: never
		addMessage(t, db, 4, 0, 1, stop, "")
	}
	var got []string
	c.Run(ctx, func(_ context.Context, chat, text string, send func(string)) {
		if text == stop {
			cancel()
			return
		}
		got = append(got, chat+" "+text)
		send("ok")
	})
	if len(got) != 1 || got[0] != "imsg:me@icloud.com history" {
		t.Fatalf("got %q", got)
	}
	if len(sent) != 1 || sent[0] != "me@icloud.com" {
		t.Fatalf("sent to %q", sent)
	}
}

// Messages synced from the iPhone can be stored with no chat attached.
func TestMessagesWithNoChatAttached(t *testing.T) {
	db := fakeDB(t)
	sql(t, db, "INSERT INTO handle VALUES (5, '+12015550123');")
	var sent []string
	c := &Channel{
		DB: db, Allowed: []string{"+12015550123"}, Self: true, Poll: 50 * time.Millisecond,
		Log:    log.New(io.Discard, "", 0),
		Sender: func(_ context.Context, to, text string) error { sent = append(sent, to); return nil },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c.started = func() {
		addMessage(t, db, 0, 5, 1, "history", "")           // typed on the iPhone to myself
		addMessage(t, db, 0, 5, 0, "", archived("history")) // the received copy, text only in the body
		// A group message with no chat attached still names its group.
		sql(t, db, fmt.Sprintf("INSERT INTO message VALUES (%d, 'group text', NULL, 0, 5, 'chat999');", nextID))
		nextID++
		addMessage(t, db, 0, 5, 1, stop, "")
	}
	var got []string
	c.Run(ctx, func(_ context.Context, chat, text string, send func(string)) {
		if text == stop {
			cancel()
			return
		}
		got = append(got, chat+" "+text)
		send("ok")
	})
	if len(got) != 1 || got[0] != "imsg:+12015550123 history" {
		t.Fatalf("got %q", got)
	}
	if len(sent) != 1 || sent[0] != "+12015550123" {
		t.Fatalf("sent to %q", sent)
	}
}

func TestRepliesArePlainText(t *testing.T) {
	var got []string
	c := &Channel{Sender: func(_ context.Context, to, text string) error { got = append(got, text); return nil }}
	c.send(context.Background(), "+15551234567", "1. **Reading Tracker:** in `files/`")
	if len(got) != 1 || got[0] != Marker+"1. Reading Tracker: in files/" {
		t.Fatalf("sent %q", got)
	}
}
