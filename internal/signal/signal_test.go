package signal

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A fake signal-cli: "receive" prints canned messages once, "send" records
// its arguments and standard input.
func fakeCLI(t *testing.T) (cli, sentLog, again string) {
	dir := t.TempDir()
	sentLog = filepath.Join(dir, "sent")
	once := filepath.Join(dir, "once")
	again = filepath.Join(dir, "again") // appears on the second receive
	cli = filepath.Join(dir, "signal-cli")
	script := `#!/bin/sh
case "$*" in
*receive*)
  if [ ! -e ` + once + ` ]; then
    touch ` + once + `
    echo '{"envelope":{"sourceNumber":"+15551234567","dataMessage":{"message":"history"}}}'
    echo '{"envelope":{"sourceNumber":"+15551234567","dataMessage":{"message":"group hi","groupInfo":{"groupId":"g"}}}}'
    echo '{"envelope":{"sourceNumber":"+15550000000","dataMessage":{"message":"stranger"}}}'
    echo '{"envelope":{"sourceNumber":"+15551234567","receiptMessage":{}}}'
  else
    touch ` + again + `
    sleep 1
  fi ;;
*send*)
  echo "ARGS: $*" >> ` + sentLog + `
  echo "TEXT: $(cat)" >> ` + sentLog + ` ;;
esac
`
	os.WriteFile(cli, []byte(script), 0o755)
	return cli, sentLog, again
}

func TestOneToOneFromAllowedNumbersOnly(t *testing.T) {
	cli, sent, again := fakeCLI(t)
	c := &Client{Account: "+15550001111", Allowed: []string{"+15551234567"}, CLI: cli, Retry: 50 * time.Millisecond, Log: log.New(testWriter{t}, "", 0)}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { // a second receive means the first batch has been handled
		for ctx.Err() == nil {
			if _, err := os.Stat(again); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	var got []string
	c.Run(ctx, func(_ context.Context, chat, text string, send func(string)) {
		got = append(got, chat+" "+text)
		send("--help; rm -rf ~") // looks like options; must arrive as plain text
	})
	if len(got) != 1 || got[0] != "signal:+15551234567 history" {
		t.Fatalf("got %q", got)
	}
	b, _ := os.ReadFile(sent)
	if !strings.Contains(string(b), "ARGS: -a +15550001111 send --message-from-stdin -- +15551234567") ||
		!strings.Contains(string(b), "TEXT: --help; rm -rf ~") {
		t.Fatalf("send log:\n%s", b)
	}
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) { w.t.Log(string(p)); return len(p), nil }
