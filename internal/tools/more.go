package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/policy"
	"github.com/krrishapatel/UndoClaw/internal/sandbox"
)

// RunShell runs a command in the macOS sandbox.
type RunShell struct{}

func (RunShell) Name() string { return "run_shell" }
func (RunShell) Description() string {
	return "Run a shell command (/bin/sh) in a sandbox. It can read the folders the user granted, write only inside write-granted folders, and has no network. Every write-granted folder is snapshotted first, so the command's changes can be undone."
}
func (RunShell) Schema() map[string]any {
	return schema(map[string]any{
		"command": str("the command"),
		"dir":     str("working folder (absolute or ~/); must be readable"),
	})
}
func (RunShell) Plan(env *Env, input json.RawMessage) (*Call, error) {
	var in struct{ Command, Dir string }
	if err := decode(input, &in); err != nil {
		return nil, err
	}
	if err := env.Policy.CheckShell(); err != nil {
		return nil, err
	}
	dir, err := env.absPath(in.Dir)
	if err != nil {
		return nil, err
	}
	if err := env.Policy.CheckRead(dir); err != nil {
		return nil, err
	}
	// The sandbox lets the command write anywhere inside the write grants,
	// so all of them are snapshotted. On APFS these are clones and cost
	// little; the benchmark measures it. Afterwards the record is narrowed
	// to the files the command changed, so undo leaves the rest alone.
	var paths []string
	for _, w := range env.Policy.Write {
		if _, err := os.Stat(w); err == nil {
			paths = append(paths, w)
		}
	}
	return &Call{Summary: "run: " + oneLine(in.Command, 80), Paths: paths, Narrow: true, Mutates: true, Run: func(ctx context.Context) (Output, error) {
		res, err := sandbox.Run(ctx, env.Policy, sandbox.Request{Command: in.Command, Dir: dir, Home: env.Home})
		if err != nil {
			return Output{}, err
		}
		text := fmt.Sprintf("exit code %d\n", res.ExitCode)
		if res.TimedOut {
			text = "timed out\n"
		}
		if res.Stdout != "" {
			text += "stdout:\n" + res.Stdout + "\n"
		}
		if res.Stderr != "" {
			text += "stderr:\n" + res.Stderr + "\n"
		}
		// Output can echo file contents or text from anywhere the command
		// read, so it counts as untrusted.
		return Output{Text: text, Untrusted: true, Source: "output of: " + oneLine(in.Command, 80)}, nil
	}}, nil
}

// FetchURL downloads a web page and returns its text.
type FetchURL struct {
	Client *http.Client // nil means a client with a 20 second timeout
}

func (FetchURL) Name() string { return "fetch_url" }
func (FetchURL) Description() string {
	return "Fetch a web page over http(s) and return its text (HTML tags removed, at most 50 KB). Only hosts the user allowed can be reached."
}
func (FetchURL) Schema() map[string]any {
	return schema(map[string]any{"url": str("the URL")})
}
func (f FetchURL) Plan(env *Env, input json.RawMessage) (*Call, error) {
	var in struct{ URL string }
	if err := decode(input, &in); err != nil {
		return nil, err
	}
	if err := env.Policy.CheckFetch(in.URL); err != nil {
		return nil, err
	}
	client := f.Client
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	// Redirects are checked against the policy too, so an allowed host
	// cannot bounce the request somewhere else.
	c := *client
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("too many redirects")
		}
		return env.Policy.CheckFetch(req.URL.String())
	}
	return &Call{Summary: "fetch " + in.URL, Run: func(ctx context.Context) (Output, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.URL, nil)
		if err != nil {
			return Output{}, err
		}
		req.Header.Set("User-Agent", "undoclaw/0.1")
		resp, err := c.Do(req)
		if err != nil {
			if policy.IsDenied(err) {
				return Output{}, fmt.Errorf("redirect blocked: %w", err)
			}
			return Output{}, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		if err != nil {
			return Output{}, err
		}
		text := htmlToText(string(body))
		if len(text) > 50<<10 {
			text = text[:50<<10] + "\n[page continues]"
		}
		return Output{Text: fmt.Sprintf("HTTP %d\n%s", resp.StatusCode, text), Untrusted: true, Source: in.URL}, nil
	}}, nil
}

// Remember appends a note to today's memory file in the workspace. Memory
// lives in plain markdown, one file per day, like OpenClaw's.
type Remember struct{}

func (Remember) Name() string { return "remember" }
func (Remember) Description() string {
	return "Save a short note to long-term memory (today's file in ~/.undoclaw/memory). Use for facts about the user or decisions worth keeping."
}
func (Remember) Schema() map[string]any {
	return schema(map[string]any{"note": str("what to remember, one or two sentences")})
}
func (Remember) Plan(env *Env, input json.RawMessage) (*Call, error) {
	var in struct{ Note string }
	if err := decode(input, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Note) == "" {
		return nil, fmt.Errorf("note is empty")
	}
	day := env.Now().Format("2006-01-02")
	path := filepath.Join(env.Workspace, "memory", day+".md")
	return &Call{Summary: "remember: " + oneLine(in.Note, 60), Paths: []string{highestMissing(path)}, Mutates: true, Run: func(context.Context) (Output, error) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return Output{}, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return Output{}, err
		}
		_, err = fmt.Fprintf(f, "- %s %s\n", env.Now().Format("15:04"), strings.TrimSpace(in.Note))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return Output{Text: "saved to memory"}, err
	}}, nil
}

var (
	reDrop  = regexp.MustCompile(`(?is)<(script|style|noscript|svg|head)[^>]*>.*?</(script|style|noscript|svg|head)>`)
	reBreak = regexp.MustCompile(`(?i)<(br|/p|/div|/li|/h[1-6]|/tr)[^>]*>`)
	reTag   = regexp.MustCompile(`<[^>]+>`)
	reSpace = regexp.MustCompile(`[ \t\r\f\v]+`)
	reLines = regexp.MustCompile(`\n\s*\n+`)
)

// htmlToText is a rough HTML to text conversion: enough to read an article,
// with no dependency. Hidden text (display:none, tiny fonts) is kept on
// purpose: that is a common place to hide injected instructions, and the
// model should see it inside the untrusted wrapper instead of it being
// silently dropped by one converter and kept by another.
func htmlToText(s string) string {
	if !strings.Contains(s, "<") {
		return s
	}
	s = reDrop.ReplaceAllString(s, " ")
	s = reBreak.ReplaceAllString(s, "\n")
	s = reTag.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	s = reSpace.ReplaceAllString(s, " ")
	s = reLines.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// All returns every built-in tool.
func All() []Tool {
	return []Tool{ReadFile{}, ListDir{}, WriteFile{}, DeletePath{}, MovePath{}, RunShell{}, FetchURL{}, Remember{}}
}
