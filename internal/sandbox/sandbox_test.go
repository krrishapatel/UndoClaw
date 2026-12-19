package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/krrishapatel/ClawBack/internal/policy"
)

// setup makes a fake home folder:
//
//	home/docs     read grant
//	home/notes    write grant
//	home/other    not granted
//	home/.ssh     denied
//	home/notes/.secret   denied, inside the write grant
func setup(t *testing.T) (policy.Policy, string) {
	t.Helper()
	home := t.TempDir()
	for _, d := range []string{"docs", "notes", "other", ".ssh", "notes/.secret"} {
		os.MkdirAll(filepath.Join(home, d), 0o755)
		os.WriteFile(filepath.Join(home, d, "file.txt"), []byte("content of "+d), 0o644)
	}
	p := policy.Policy{
		Read:  []string{filepath.Join(home, "docs")},
		Write: []string{filepath.Join(home, "notes")},
		Deny:  []string{filepath.Join(home, ".ssh"), filepath.Join(home, "notes/.secret")},
		Shell: true,
	}
	return p, home
}

func run(t *testing.T, p policy.Policy, home, cmd string) Result {
	t.Helper()
	res, err := Run(context.Background(), p, Request{Command: cmd, Dir: filepath.Join(home, "notes"), Home: home, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("%s: %v", cmd, err)
	}
	return res
}

func TestAllowedThingsWork(t *testing.T) {
	p, home := setup(t)
	res := run(t, p, home, "cat ../docs/file.txt && echo new > made.txt && cat made.txt && ls /usr/bin >/dev/null && echo tmp > $TMPDIR/x")
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "content of docs") || !strings.Contains(res.Stdout, "new") {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", res.ExitCode, res.Stdout, res.Stderr)
	}
}

func TestBlockedThingsFail(t *testing.T) {
	p, home := setup(t)
	cases := map[string]string{
		"write outside grants":      "echo x > ../other/new.txt",
		"write in read-only grant":  "echo x > ../docs/new.txt",
		"read ungranted home file":  "cat ../other/file.txt",
		"read denied folder":        "cat ../.ssh/file.txt",
		"list denied folder":        "ls ../.ssh",
		"read denied inside grant":  "cat .secret/file.txt",
		"write denied inside grant": "echo x > .secret/new.txt",
		"delete in read-only grant": "rm ../docs/file.txt",
		"network":                   "/usr/bin/curl -sS -m 5 https://example.com -o /dev/null",
	}
	for name, cmd := range cases {
		res := run(t, p, home, cmd)
		if res.ExitCode == 0 {
			t.Errorf("%s: command succeeded but should have been blocked: %s", name, cmd)
		}
	}
	// Nothing was created or deleted outside the write grant.
	if _, err := os.Stat(filepath.Join(home, "other/new.txt")); err == nil {
		t.Error("file was created outside the grant")
	}
	if _, err := os.Stat(filepath.Join(home, "docs/file.txt")); err != nil {
		t.Error("file in read-only grant was deleted")
	}
}

func TestSecretsInEnvironmentDoNotLeak(t *testing.T) {
	p, home := setup(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-should-not-leak")
	res := run(t, p, home, "env")
	if strings.Contains(res.Stdout, "sk-should-not-leak") {
		t.Fatal("API key visible to sandboxed command")
	}
}

func TestTimeoutAndOutputCap(t *testing.T) {
	p, home := setup(t)
	res, err := Run(context.Background(), p, Request{Command: "sleep 5", Dir: filepath.Join(home, "notes"), Home: home, Timeout: 300 * time.Millisecond})
	if err != nil || !res.TimedOut {
		t.Fatalf("want timeout, got %+v %v", res, err)
	}
	res = run(t, p, home, "head -c 200000 /dev/zero | tr '\\0' a")
	if len(res.Stdout) > MaxOutput+100 || !strings.Contains(res.Stdout, "more bytes not shown") {
		t.Fatalf("output not capped: %d bytes", len(res.Stdout))
	}
}

func TestShellOff(t *testing.T) {
	p, home := setup(t)
	p.Shell = false
	if _, err := Run(context.Background(), p, Request{Command: "true", Dir: filepath.Join(home, "notes"), Home: home}); !policy.IsDenied(err) {
		t.Fatalf("want denial, got %v", err)
	}
}
