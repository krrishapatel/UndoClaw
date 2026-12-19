// Package policy decides what the assistant may touch. It reads policy.json
// from the workspace and answers questions like "may this tool write here?".
//
// Rules are by folder: a grant for a folder covers everything inside it.
// Deny always wins over a grant. Paths are compared after resolving
// symlinks, so a link inside a granted folder that points outside it does
// not open a way out.
package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Policy is the parsed policy.json.
type Policy struct {
	Read    []string `json:"read"`    // folders the assistant may read
	Write   []string `json:"write"`   // folders it may change (also readable)
	Deny    []string `json:"deny"`    // never read or written, even inside a grant
	Shell   bool     `json:"shell"`   // may run shell commands at all
	Net     []string `json:"net"`     // hosts fetch_url may reach; "*" for any
	Approve []string `json:"approve"` // tools that always need a yes in chat
}

// Default is written to a new workspace. It grants nothing outside the
// workspace except reading Documents, and keeps secrets out.
func Default(home, workspace string) Policy {
	return Policy{
		Read:    []string{filepath.Join(home, "Documents"), filepath.Join(home, "Desktop")},
		Write:   []string{filepath.Join(workspace, "files")},
		Deny:    []string{filepath.Join(home, ".ssh"), filepath.Join(home, ".aws"), filepath.Join(home, ".gnupg"), filepath.Join(home, "Library", "Keychains"), filepath.Join(home, ".config", "anthropic")},
		Shell:   true,
		Net:     []string{"en.wikipedia.org"},
		Approve: []string{"delete_path"},
	}
}

// Load reads a policy file. Paths starting with ~ are expanded.
func Load(path string) (Policy, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Policy{}, err
	}
	var p Policy
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return Policy{}, fmt.Errorf("%s: %w", path, err)
	}
	home, _ := os.UserHomeDir()
	for _, list := range []*[]string{&p.Read, &p.Write, &p.Deny} {
		for i, s := range *list {
			(*list)[i] = Expand(s, home)
		}
	}
	return p, nil
}

// Save writes the policy as indented JSON.
func (p Policy) Save(path string) error {
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

// Expand turns a leading ~ into the home folder and cleans the path.
func Expand(s, home string) string {
	if s == "~" {
		return home
	}
	if strings.HasPrefix(s, "~/") {
		s = filepath.Join(home, s[2:])
	}
	return filepath.Clean(s)
}

// Denied is returned when the policy does not allow an action.
type Denied struct{ Reason string }

func (d *Denied) Error() string { return "not allowed: " + d.Reason }

// IsDenied reports whether err is a policy denial.
func IsDenied(err error) bool {
	var d *Denied
	return errors.As(err, &d)
}

// CheckRead allows reading path if it is inside a read or write grant and
// not inside a denied folder.
func (p Policy) CheckRead(path string) error {
	real, err := Resolve(path)
	if err != nil {
		return err
	}
	if under(real, p.Deny) {
		return &Denied{fmt.Sprintf("%s is in a denied folder", path)}
	}
	if !under(real, p.Read) && !under(real, p.Write) {
		return &Denied{fmt.Sprintf("%s is outside the folders the assistant may read", path)}
	}
	return nil
}

// CheckWrite allows changing path if it is inside a write grant and not
// inside a denied folder. A grant root itself cannot be deleted or replaced,
// only what is inside it.
func (p Policy) CheckWrite(path string) error {
	real, err := Resolve(path)
	if err != nil {
		return err
	}
	if under(real, p.Deny) {
		return &Denied{fmt.Sprintf("%s is in a denied folder", path)}
	}
	for _, g := range p.Write {
		if gr, err := Resolve(g); err == nil && gr == real {
			return &Denied{fmt.Sprintf("%s is a granted folder itself; only what is inside it can change", path)}
		}
	}
	if !under(real, p.Write) {
		return &Denied{fmt.Sprintf("%s is outside the folders the assistant may change", path)}
	}
	return nil
}

// CheckFetch allows a URL if its host is listed (or "*" is) and the scheme
// is http or https.
func (p Policy) CheckFetch(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return &Denied{"only http and https URLs can be fetched"}
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range p.Net {
		h = strings.ToLower(h)
		if h == "*" || h == host || strings.HasSuffix(host, "."+h) {
			return nil
		}
	}
	return &Denied{fmt.Sprintf("%s is not in the list of hosts the assistant may reach", host)}
}

// CheckShell allows shell commands if the policy turns them on.
func (p Policy) CheckShell() error {
	if !p.Shell {
		return &Denied{"shell commands are turned off"}
	}
	return nil
}

// NeedsApproval reports whether a tool always needs a yes in chat.
func (p Policy) NeedsApproval(tool string) bool {
	for _, t := range p.Approve {
		if t == tool {
			return true
		}
	}
	return false
}

// Resolve returns the absolute path with every symlink resolved. For a path
// that does not exist yet, the longest existing parent is resolved and the
// rest is appended, so a new file inside a linked folder is judged by where
// the link really points.
func Resolve(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("path must be absolute: %s", path)
	}
	path = filepath.Clean(path)
	rest := ""
	cur := path
	for {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(real, rest), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return path, nil
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// under reports whether path is one of roots or inside one of them. Roots
// are resolved too, since on macOS /var is itself a link to /private/var.
func under(path string, roots []string) bool {
	for _, r := range roots {
		rr, err := Resolve(r)
		if err != nil {
			continue
		}
		if path == rr || strings.HasPrefix(path, rr+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
