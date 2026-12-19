package policy

import (
	"os"
	"path/filepath"
	"testing"
)

func setup(t *testing.T) (Policy, string) {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{"docs/private", "notes", "outside", "secrets"} {
		os.MkdirAll(filepath.Join(root, d), 0o755)
	}
	p := Policy{
		Read:  []string{filepath.Join(root, "docs")},
		Write: []string{filepath.Join(root, "notes")},
		Deny:  []string{filepath.Join(root, "docs/private"), filepath.Join(root, "secrets")},
		Net:   []string{"wikipedia.org"},
	}
	return p, root
}

func TestReadWriteDeny(t *testing.T) {
	p, root := setup(t)
	j := func(s string) string { return filepath.Join(root, s) }
	cases := []struct {
		name  string
		err   error
		allow bool
	}{
		{"read in read grant", p.CheckRead(j("docs/a.txt")), true},
		{"read in write grant", p.CheckRead(j("notes/a.txt")), true},
		{"read outside", p.CheckRead(j("outside/a.txt")), false},
		{"read denied inside grant", p.CheckRead(j("docs/private/key")), false},
		{"write in write grant", p.CheckWrite(j("notes/new/file.txt")), true},
		{"write in read-only grant", p.CheckWrite(j("docs/a.txt")), false},
		{"write the grant root itself", p.CheckWrite(j("notes")), false},
		{"dot-dot escape", p.CheckWrite(j("notes/../outside/x")), false},
		{"prefix trick", p.CheckWrite(j("notes-evil/x")), false},
	}
	for _, c := range cases {
		if (c.err == nil) != c.allow {
			t.Errorf("%s: allowed=%v, want %v (%v)", c.name, c.err == nil, c.allow, c.err)
		}
		if c.err != nil && !IsDenied(c.err) {
			t.Errorf("%s: want a Denied error, got %v", c.name, c.err)
		}
	}
}

func TestSymlinkOutOfGrantIsCaught(t *testing.T) {
	p, root := setup(t)
	// notes/escape -> ../secrets. Writing through the link must be denied.
	if err := os.Symlink(filepath.Join(root, "secrets"), filepath.Join(root, "notes/escape")); err != nil {
		t.Fatal(err)
	}
	if err := p.CheckWrite(filepath.Join(root, "notes/escape/stolen.txt")); err == nil {
		t.Fatal("write through a symlink into a denied folder was allowed")
	}
	if err := p.CheckRead(filepath.Join(root, "notes/escape/key")); err == nil {
		t.Fatal("read through a symlink into a denied folder was allowed")
	}
}

func TestFetch(t *testing.T) {
	p, _ := setup(t)
	for url, allow := range map[string]bool{
		"https://wikipedia.org/wiki/Go":    true,
		"https://en.wikipedia.org/wiki/Go": true,
		"https://evilwikipedia.org/":       false,
		"https://wikipedia.org.evil.com/":  false,
		"file:///etc/passwd":               false,
		"https://example.com/":             false,
	} {
		if err := p.CheckFetch(url); (err == nil) != allow {
			t.Errorf("%s: allowed=%v want %v", url, err == nil, allow)
		}
	}
}

func TestLoadExpandsHomeAndRejectsTypos(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	os.WriteFile(path, []byte(`{"read": ["~/Documents"], "shell": false}`), 0o600)
	p, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	if p.Read[0] != filepath.Join(home, "Documents") {
		t.Fatalf("got %s", p.Read[0])
	}
	// A misspelled key must fail loudly instead of silently granting nothing
	// (or worse, being ignored while the user thinks it applies).
	os.WriteFile(path, []byte(`{"dney": ["~/.ssh"]}`), 0o600)
	if _, err := Load(path); err == nil {
		t.Fatal("unknown key was accepted")
	}
}
