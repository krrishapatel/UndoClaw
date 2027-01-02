// Package sandbox runs shell commands inside the macOS sandbox, with a
// profile built for each call from the policy.
//
// The profile is written in SBPL, the language behind Apple's sandbox
// (the same mechanism that confines App Store apps and Chrome's renderers).
// It is applied with sandbox-exec. Apple marks sandbox-exec as deprecated,
// but it still works on current macOS and nothing else offers per-process
// file rules without an entitlement.
//
// What a sandboxed command can do:
//   - read system files, and in the home folder only the granted folders
//   - write only inside the write grants and a private temp folder
//   - nothing at all in denied folders, even if they sit inside a grant
//   - no network: shell commands never get it; the fetch tool is the only
//     way out, and it checks hosts against the policy
//
// These rules are enforced by the kernel, so they hold even if the command
// is something the model was tricked into writing.
package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/policy"
)

// Request is one command to run.
type Request struct {
	Command string        // passed to /bin/sh -c
	Dir     string        // working folder; must be readable under the policy
	Timeout time.Duration // 0 means 60 seconds
	Home    string        // home folder to confine; empty means the real one (tests use a fake)
}

// Result is what came back.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
	TimedOut bool
	Elapsed  time.Duration
}

// MaxOutput caps how much of each stream is kept, so a runaway command
// cannot flood the conversation.
const MaxOutput = 64 << 10

// Profile builds the SBPL text for a policy. home is the user's home folder
// and tmp the private temp folder for this call.
func Profile(p policy.Policy, home, tmp string) (string, error) {
	resolve := func(paths []string) ([]string, error) {
		var out []string
		for _, s := range paths {
			r, err := policy.Resolve(s)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, nil
	}
	homeR, err := policy.Resolve(home)
	if err != nil {
		return "", err
	}
	reads, err := resolve(p.Read)
	if err != nil {
		return "", err
	}
	writes, err := resolve(p.Write)
	if err != nil {
		return "", err
	}
	denies, err := resolve(p.Deny)
	if err != nil {
		return "", err
	}
	tmpR, err := policy.Resolve(tmp)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	// In SBPL a later rule overrides an earlier one, so the order below goes
	// from broad to specific, and the deny list comes last.
	line("(version 1)")
	line("(allow default)")
	line("(deny network*)")
	line(";; home folder: nothing readable except the grants")
	line("(deny file-read-data (subpath %s))", quote(homeR))
	if len(reads)+len(writes) > 0 {
		line("(allow file-read-data %s)", subpaths(append(append([]string{}, reads...), writes...)))
	}
	line(";; writes: only the write grants, the call's temp folder, and /dev/null")
	line("(deny file-write*)")
	allowed := append(append([]string{}, writes...), tmpR)
	line("(allow file-write* %s (literal \"/dev/null\") (literal \"/dev/tty\"))", subpaths(allowed))
	if len(denies) > 0 {
		line(";; denied folders: no reads, no writes, no listing")
		// file-read-data is named on its own because an allow on that exact
		// operation (above) is not overridden by a deny on file-read*: the
		// narrower operation wins. Tests cover a denied folder inside a grant.
		line("(deny file-read* file-read-data file-write* %s)", subpaths(denies))
	}
	return b.String(), nil
}

// Run executes req.Command under a profile built from p.
func Run(ctx context.Context, p policy.Policy, req Request) (Result, error) {
	if err := p.CheckShell(); err != nil {
		return Result{}, err
	}
	if req.Dir == "" {
		return Result{}, errors.New("sandbox: working folder required")
	}
	if err := p.CheckRead(req.Dir); err != nil {
		return Result{}, err
	}
	home := req.Home
	if home == "" {
		var err error
		if home, err = os.UserHomeDir(); err != nil {
			return Result{}, err
		}
	}
	tmp, err := os.MkdirTemp("", "undoclaw-sh-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(tmp)
	profile, err := Profile(p, home, tmp)
	if err != nil {
		return Result{}, err
	}
	timeout := req.Timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", profile, "/bin/sh", "-c", req.Command)
	cmd.Dir = req.Dir
	// A small, fixed environment: no API keys or tokens from the parent
	// process leak into commands.
	cmd.Env = []string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin",
		"HOME=" + home,
		"TMPDIR=" + tmp,
		"LANG=en_US.UTF-8",
	}
	var stdout, stderr capped
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// The command gets its own process group, and the whole group is
	// killed when the command ends or times out. Otherwise a job it starts
	// in the background keeps running: it could change files after the
	// action was recorded, where undo cannot see it, and while it holds
	// the output open the call never returns, not even at the timeout.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	start := time.Now()
	err = cmd.Start()
	if err != nil {
		return Result{}, err
	}
	runErr := cmd.Wait()
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(runErr, exec.ErrWaitDelay) {
		// The command exited but a job it left behind held the output
		// open; that job was just killed with the rest of the group.
		runErr = nil
		if code := cmd.ProcessState.ExitCode(); code != 0 {
			runErr = &exec.ExitError{ProcessState: cmd.ProcessState}
		}
	}
	res := Result{Stdout: stdout.String(), Stderr: stderr.String(), Elapsed: time.Since(start)}
	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		res.ExitCode = -1
		return res, nil
	}
	var exit *exec.ExitError
	if errors.As(runErr, &exit) {
		res.ExitCode = exit.ExitCode()
		return res, nil
	}
	return res, runErr
}

// quote makes an SBPL string literal.
func quote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func subpaths(paths []string) string {
	parts := make([]string, len(paths))
	for i, p := range paths {
		parts[i] = "(subpath " + quote(filepath.Clean(p)) + ")"
	}
	return strings.Join(parts, " ")
}

// capped keeps the first MaxOutput bytes and notes how much was dropped.
type capped struct {
	buf     bytes.Buffer
	dropped int
}

func (c *capped) Write(p []byte) (int, error) {
	room := MaxOutput - c.buf.Len()
	if room > 0 {
		n := min(room, len(p))
		c.buf.Write(p[:n])
		c.dropped += len(p) - n
	} else {
		c.dropped += len(p)
	}
	return len(p), nil
}

func (c *capped) String() string {
	if c.dropped > 0 {
		return c.buf.String() + fmt.Sprintf("\n[%d more bytes not shown]", c.dropped)
	}
	return c.buf.String()
}
