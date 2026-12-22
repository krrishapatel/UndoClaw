package discord

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDirectMessagesFromAllowedUserOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var mu sync.Mutex
	var posted []string
	polls := 0
	limited := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bot TOKEN" {
			t.Errorf("auth header %q", r.Header.Get("Authorization"))
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "POST" && r.URL.Path == "/users/@me/channels":
			io.WriteString(w, `{"id":"dm1"}`)
		case r.Method == "GET" && r.URL.Query().Get("after") == "":
			io.WriteString(w, `[{"id":"100","content":"old","author":{"id":"42"}}]`)
		case r.Method == "GET":
			polls++
			if polls == 1 && !limited {
				limited = true
				w.WriteHeader(429)
				io.WriteString(w, `{"retry_after":0.05}`)
				return
			}
			if r.URL.Query().Get("after") != "100" {
				cancel() // the next poll: the messages below have been handled
				io.WriteString(w, `[]`)
				return
			}
			// newest first, like Discord
			io.WriteString(w, `[{"id":"103","content":"bot echo","author":{"id":"9","bot":true}},
				{"id":"102","content":"from someone else","author":{"id":"666"}},
				{"id":"101","content":"undo 2","author":{"id":"42"}}]`)
		case r.Method == "POST" && r.URL.Path == "/channels/dm1/messages":
			var m map[string]string
			json.NewDecoder(r.Body).Decode(&m)
			posted = append(posted, m["content"])
			io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	}))
	defer srv.Close()
	b := &Bot{Token: "TOKEN", Allowed: []string{"42"}, API: srv.URL, Poll: 30 * time.Millisecond, Log: log.New(io.Discard, "", 0)}
	var got []string
	b.Run(ctx, func(_ context.Context, chat, text string, send func(string)) {
		got = append(got, chat+" "+text)
		send(strings.Repeat("x", 2500)) // longer than Discord's limit: split
	})
	if len(got) != 1 || got[0] != "discord:42 undo 2" {
		t.Fatalf("got %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posted) != 2 || len(posted[0]) > 2000 {
		t.Fatalf("posted %d parts", len(posted))
	}
}
