package telegram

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

func TestOnlyAllowedUsersReachTheHandler(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	served := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/botTOKEN/") {
			t.Errorf("path %s", r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			mu.Lock()
			first := !served
			served = true
			mu.Unlock()
			if first {
				io.WriteString(w, `{"ok":true,"result":[
					{"update_id":1,"message":{"text":"hi from owner","from":{"id":42},"chat":{"id":42}}},
					{"update_id":2,"message":{"text":"rm -rf ~","from":{"id":666},"chat":{"id":666}}}]}`)
				return
			}
			time.Sleep(50 * time.Millisecond)
			io.WriteString(w, `{"ok":true,"result":[]}`)
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var m map[string]any
			json.Unmarshal(b, &m)
			mu.Lock()
			sent = append(sent, m["text"].(string))
			mu.Unlock()
			io.WriteString(w, `{"ok":true,"result":{}}`)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	var got []string
	bot := &Bot{Token: "TOKEN", Allowed: map[int64]bool{42: true}, API: srv.URL, Log: log.New(io.Discard, "", 0)}
	bot.Run(ctx, func(_ context.Context, chat, text string, send func(string)) {
		got = append(got, chat+": "+text)
		send("echo " + text)
	})
	if len(got) != 1 || got[0] != "tg:42: hi from owner" {
		t.Fatalf("handler got %v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 1 || sent[0] != "echo hi from owner" {
		t.Fatalf("sent %v", sent)
	}
}

func TestSplitKeepsLongRepliesUnderTheLimit(t *testing.T) {
	s := strings.Repeat("line of text é\n", 1000)
	parts := split(s, 4000)
	if strings.Join(parts, "") != s {
		t.Fatal("split lost text")
	}
	for _, p := range parts {
		if len(p) > 4000 {
			t.Fatalf("part too long: %d", len(p))
		}
	}
}
