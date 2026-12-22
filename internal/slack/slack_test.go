package slack

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestDirectMessagesFromAllowedMemberOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var mu sync.Mutex
	var posted []string
	served := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer xoxb-TOKEN" {
			t.Errorf("auth header %q", r.Header.Get("Authorization"))
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/conversations.open":
			io.WriteString(w, `{"ok":true,"channel":{"id":"D1"}}`)
		case "/conversations.history":
			if r.URL.Query().Get("channel") != "D1" {
				t.Errorf("channel %q", r.URL.Query().Get("channel"))
			}
			if r.URL.Query().Get("oldest") == "" {
				io.WriteString(w, `{"ok":true,"messages":[{"ts":"1000.0001","text":"old","user":"U1"}]}`)
				return
			}
			if served {
				cancel() // the next poll: the messages below have been handled
				io.WriteString(w, `{"ok":true,"messages":[]}`)
				return
			}
			served = true
			io.WriteString(w, `{"ok":true,"messages":[
				{"ts":"1000.0005","text":"bot reply","bot_id":"B1"},
				{"ts":"1000.0004","text":"joined","user":"U1","subtype":"channel_join"},
				{"ts":"1000.0003","text":"is 2 &lt; 3?","user":"U1"},
				{"ts":"1000.0002","text":"hi from a stranger","user":"U666"}]}`)
		case "/chat.postMessage":
			var m map[string]string
			json.NewDecoder(r.Body).Decode(&m)
			posted = append(posted, m["channel"]+": "+m["text"])
			io.WriteString(w, `{"ok":true}`)
		default:
			io.WriteString(w, `{"ok":false,"error":"unknown_method"}`)
		}
	}))
	defer srv.Close()
	b := &Bot{Token: "xoxb-TOKEN", Allowed: []string{"U1"}, API: srv.URL, Poll: 30 * time.Millisecond, Log: log.New(io.Discard, "", 0)}
	var got []string
	b.Run(ctx, func(_ context.Context, chat, text string, send func(string)) {
		got = append(got, chat+" "+text)
		send("yes")
	})
	if len(got) != 1 || got[0] != "slack:U1 is 2 < 3?" {
		t.Fatalf("got %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posted) != 1 || posted[0] != "D1: yes" {
		t.Fatalf("posted %q", posted)
	}
}
