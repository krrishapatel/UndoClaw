// Command undoclaw is a personal assistant you text, where every action is
// limited to what it was allowed to touch and can be undone.
//
//	undoclaw init            create ~/.undoclaw with default settings
//	undoclaw chat            talk to it in this terminal
//	undoclaw serve           answer messages on the chat apps that are set up
//	undoclaw history [n]     list recent changes
//	undoclaw undo [n]        undo the last n changes
package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/agent"
	"github.com/krrishapatel/UndoClaw/internal/channel"
	"github.com/krrishapatel/UndoClaw/internal/cost"
	"github.com/krrishapatel/UndoClaw/internal/discord"
	"github.com/krrishapatel/UndoClaw/internal/gateway"
	"github.com/krrishapatel/UndoClaw/internal/imessage"
	"github.com/krrishapatel/UndoClaw/internal/journal"
	"github.com/krrishapatel/UndoClaw/internal/mcp"
	"github.com/krrishapatel/UndoClaw/internal/policy"
	"github.com/krrishapatel/UndoClaw/internal/schedule"
	signalapp "github.com/krrishapatel/UndoClaw/internal/signal"
	"github.com/krrishapatel/UndoClaw/internal/slack"
	"github.com/krrishapatel/UndoClaw/internal/snapshot"
	"github.com/krrishapatel/UndoClaw/internal/telegram"
	"github.com/krrishapatel/UndoClaw/internal/tools"
	"github.com/krrishapatel/UndoClaw/internal/workspace"
)

const usage = `usage:
  undoclaw init            create ~/.undoclaw with default settings
  undoclaw chat            talk to the assistant in this terminal
  undoclaw serve           answer messages on every chat app that is set up
  undoclaw history [n]     list recent changes
  undoclaw undo [n]        undo the last n changes (default 1)
  undoclaw cost            what the assistant has cost so far
  undoclaw mcp             list the tools each configured tool server offers

Set UNDOCLAW_HOME to use a workspace other than ~/.undoclaw.`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "undoclaw:", err)
		os.Exit(1)
	}
}

func run(cmd string, args []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := os.Getenv("UNDOCLAW_HOME")
	if dir == "" {
		dir = filepath.Join(home, ".undoclaw")
	}
	switch cmd {
	case "init":
		w, err := workspace.Init(dir, home)
		if err != nil {
			return err
		}
		fmt.Printf("Workspace ready at %s\nEdit %s to choose what the assistant may touch.\n", w.Dir, w.Policy())
		return nil
	case "history", "undo", "cost":
		app, err := load(dir, home, false)
		if err != nil {
			return err
		}
		line := cmd
		if len(args) > 0 {
			if _, err := strconv.Atoi(args[0]); err != nil {
				return fmt.Errorf("%s takes a number", cmd)
			}
			line += " " + args[0]
		}
		done := make(chan struct{})
		app.gw.Handle(context.Background(), "cli", line, func(s string) { fmt.Println(s); close(done) })
		<-done
		return nil
	case "chat":
		app, err := load(dir, home, true)
		if err != nil {
			return err
		}
		defer app.close()
		return chat(app)
	case "serve":
		app, err := load(dir, home, true)
		if err != nil {
			return err
		}
		defer app.close()
		return serve(app)
	case "mcp":
		return listServers(dir)
	}
	fmt.Fprintln(os.Stderr, usage)
	os.Exit(2)
	return nil
}

type app struct {
	ws      workspace.Workspace
	gw      *gateway.Gateway
	servers []*mcp.Client
}

func (a *app) close() {
	for _, c := range a.servers {
		c.Close()
	}
}

// load opens the workspace and wires the pieces together. The model is only
// built when needed, so undo and history work with no network or API key.
func load(dir, home string, needModel bool) (*app, error) {
	if _, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("no workspace at %s; run undoclaw init first", dir)
	}
	w := workspace.Workspace{Dir: dir}
	pol, err := policy.Load(w.Policy())
	if err != nil {
		return nil, err
	}
	cfg, err := w.LoadConfig()
	if err != nil {
		return nil, err
	}
	j, err := journal.Open(w.Journal())
	if err != nil {
		return nil, err
	}
	store := snapshot.Store{Dir: w.Snapshots()}
	env := &tools.Env{Policy: pol, Workspace: dir, Home: home, Now: time.Now}
	x := tools.NewExecutor(env, j, store, nil, tools.All()...)
	x.Session = time.Now().Format("20060102-150405")
	var model agent.Model
	var servers []*mcp.Client
	if needModel {
		if model, err = newModel(cfg); err != nil {
			return nil, err
		}
		if servers, err = startServers(cfg, x); err != nil {
			return nil, err
		}
	}
	a := &agent.Agent{
		Model:  model,
		Exec:   x,
		System: func() string { return w.SystemPrompt(pol, time.Now()) },
	}
	gw := gateway.New(a, j, store)
	gw.Ledger = &cost.Ledger{Path: w.Usage()}
	return &app{ws: w, gw: gw, servers: servers}, nil
}

// chat is the terminal channel: read a line, hand it to the gateway, print
// what comes back.
func chat(a *app) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	send := func(s string) { fmt.Printf("\n%s\n> ", s) }
	fmt.Println("UndoClaw. Type /help for commands, Ctrl-D to quit.")
	fmt.Print("> ")
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		line := strings.TrimSpace(in.Text())
		if line == "" {
			fmt.Print("> ")
			continue
		}
		a.gw.Handle(ctx, "cli", line, send)
	}
	// Input ended (Ctrl-D or a piped file): let a running turn finish.
	for a.gw.Busy() && ctx.Err() == nil {
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Println()
	return in.Err()
}

// serve runs every chat app that is set up. Tokens come from the
// environment so they never sit in a file the assistant can read.
func serve(a *app) error {
	cfg, err := a.ws.LoadConfig()
	if err != nil {
		return err
	}
	chans, notes := channels(cfg)
	for _, n := range notes {
		fmt.Println(n)
	}
	if len(chans) == 0 {
		return fmt.Errorf("no chat app is set up; see the Setup section of the README (config file: %s)", a.ws.Config())
	}
	set, err := channel.NewSet(chans...)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	handle := func(ctx context.Context, chat, text string, send func(string)) { a.gw.Handle(ctx, chat, text, send) }
	if len(cfg.Schedule) > 0 {
		if err := schedule.Validate(cfg.Schedule); err != nil {
			return err
		}
		running := map[string]bool{}
		for _, n := range set.Names() {
			running[n] = true
		}
		for _, t := range cfg.Schedule {
			if p, _, _ := strings.Cut(t.To, ":"); !running[p] {
				return fmt.Errorf("schedule: %s sends to %s, but that chat app is not set up", t.Name, t.To)
			}
		}
		r := &schedule.Runner{Tasks: cfg.Schedule, Handle: handle, Send: set.Send}
		go r.Run(ctx)
		fmt.Printf("%d scheduled task(s).\n", len(cfg.Schedule))
	}
	fmt.Printf("UndoClaw is listening on %s. Ctrl-C to stop.\n", strings.Join(set.Names(), ", "))
	err = set.Run(ctx, handle)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// channels builds each chat app whose allow list and token are set, and
// explains what is missing for the ones half set up.
func channels(cfg workspace.Config) ([]channel.Channel, []string) {
	var out []channel.Channel
	var notes []string
	need := func(app, env string) (string, bool) {
		v := os.Getenv(env)
		if v == "" {
			notes = append(notes, fmt.Sprintf("%s: allow list is set but %s is not; skipping", app, env))
		}
		return v, v != ""
	}
	if len(cfg.TelegramAllowedUsers) > 0 {
		if tok, ok := need("Telegram", "TELEGRAM_BOT_TOKEN"); ok {
			allowed := map[int64]bool{}
			for _, id := range cfg.TelegramAllowedUsers {
				allowed[id] = true
			}
			out = append(out, &telegram.Bot{Token: tok, Allowed: allowed})
		}
	}
	if len(cfg.IMessageAllowed) > 0 {
		out = append(out, &imessage.Channel{Allowed: cfg.IMessageAllowed, Self: cfg.IMessageSelf, Debug: os.Getenv("UNDOCLAW_DEBUG") != ""})
	}
	if len(cfg.DiscordAllowedUsers) > 0 {
		if tok, ok := need("Discord", "DISCORD_BOT_TOKEN"); ok {
			out = append(out, &discord.Bot{Token: tok, Allowed: cfg.DiscordAllowedUsers})
		}
	}
	if len(cfg.SignalAllowed) > 0 {
		out = append(out, &signalapp.Client{Account: cfg.SignalAccount, Allowed: cfg.SignalAllowed})
	}
	if len(cfg.SlackAllowedUsers) > 0 {
		if tok, ok := need("Slack", "SLACK_BOT_TOKEN"); ok {
			out = append(out, &slack.Bot{Token: tok, Allowed: cfg.SlackAllowedUsers})
		}
	}
	return out, notes
}

// startServers launches each configured tool server and adds its tools.
func startServers(cfg workspace.Config, x *tools.Executor) ([]*mcp.Client, error) {
	var names []string
	for n := range cfg.MCPServers {
		names = append(names, n)
	}
	sort.Strings(names)
	var started []*mcp.Client
	fail := func(err error) ([]*mcp.Client, error) {
		for _, c := range started {
			c.Close()
		}
		return nil, err
	}
	for _, n := range names {
		srv := cfg.MCPServers[n]
		c, err := mcp.Start(context.Background(), n, srv)
		if err != nil {
			return fail(err)
		}
		started = append(started, c)
		ts, err := mcp.Tools(context.Background(), c, srv.ReadOnly)
		if err != nil {
			return fail(fmt.Errorf("mcp %s: %w", n, err))
		}
		for _, t := range ts {
			if _, clash := x.Tools[t.Name()]; clash {
				return fail(fmt.Errorf("mcp %s: tool name %s is taken", n, t.Name()))
			}
			x.Tools[t.Name()] = t
		}
	}
	return started, nil
}

// listServers prints each server's tools, and which ones the server itself
// says only read, to help fill in read_only in config.json.
func listServers(dir string) error {
	w := workspace.Workspace{Dir: dir}
	cfg, err := w.LoadConfig()
	if err != nil {
		return err
	}
	if len(cfg.MCPServers) == 0 {
		fmt.Printf("No tool servers in %s.\n", w.Config())
		return nil
	}
	for name, srv := range cfg.MCPServers {
		c, err := mcp.Start(context.Background(), name, srv)
		if err != nil {
			return err
		}
		infos, err := c.List(context.Background())
		c.Close()
		if err != nil {
			return err
		}
		ro := map[string]bool{}
		for _, r := range srv.ReadOnly {
			ro[r] = true
		}
		fmt.Printf("%s:\n", name)
		for _, i := range infos {
			mark := "asks first (cannot be undone)"
			if ro[i.Name] {
				mark = "read only (you listed it)"
			} else if i.Annotations.ReadOnlyHint != nil && *i.Annotations.ReadOnlyHint {
				mark = "asks first; the server says it only reads, add it to read_only if you agree"
			}
			fmt.Printf("  %-30s %s\n", i.Name, mark)
		}
	}
	return nil
}
