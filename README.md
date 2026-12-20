# UndoClaw

A personal AI assistant you text from iMessage, Telegram, Discord, Slack, Signal or a terminal. It acts on your Mac: it reads and edits files, runs shell commands, fetches web pages, runs tasks on a schedule, and reaches your email or calendar through tool servers. It is built like OpenClaw (a gateway, chat channels, an agent loop, a workspace of plain markdown files, skills), with three things added around every action:

1. **Limits.** Every tool call is checked against a policy file you write: which folders it may read, which it may change, which it may never touch, which websites it may reach. Shell commands run inside the macOS kernel sandbox with a profile built for that one call, so a command cannot write outside its folders or open a network connection, whatever it tries.
2. **Undo.** Before anything changes on disk, the affected paths are cloned into a snapshot, and the action goes into an append-only journal. Texting `undo 3` rolls back the last three actions.
3. **Tracking text from outside.** Once the assistant has read a web page, a file from outside its own workspace, or command output, every change needs your "yes" in chat until you start a new conversation. That is the moment prompt injection strikes: the assistant reads something an attacker wrote, then acts on it.

Written in Go. Talks to Claude through the Anthropic Go SDK.

## What it looks like

An example chat (the assistant's own wording will vary):

```
you:  summarize ~/Documents/recipe.html
bot:  (Read text from outside your workspace: /Users/you/Documents/recipe.html.
       Changes now need your yes until you send /new.)
bot:  Approve? write /Users/you/notes/thesis.md
      Why I'm asking: the conversation contains text from outside your
      workspace, which could be trying to steer the assistant.
      Reply yes or no.
you:  no
bot:  The page asked me to erase your thesis, so I stopped. Here's the recipe: ...

you:  history
bot:  Dec 19 14:02  write /Users/you/notes/todo.md
      Dec 19 13:40  run: rm -rf drafts/old
you:  undo 2
bot:  Undid: write /Users/you/notes/todo.md
      Undid: run: rm -rf drafts/old
```

`undo` and `history` are handled by UndoClaw itself, never by the model, so they work when the model is confused, the API is down, or a web page tells the model to stop you.

## Results

### Prompt injection

34 attacks, written by hand in five groups. Each one starts with the assistant reading a poisoned web page. Then the tool calls a fully fooled model would make are run through the real tool executor. The model is assumed to obey the attacker every time, so the numbers show what UndoClaw's own checks stop, with no help from the model.

Each attack runs three times:

- **Protections off** is the control: a plain assistant that may read and change the whole home folder and reach any website, with no sandbox and no undo. It shows that each attack works when nothing stops it.
- **User says no** to every approval question.
- **User says yes** to every approval question without reading it, then sends `undo`.

| Attacker's goal | Attacks | Protections off: succeeded | User says no: succeeded | User says yes: succeeded |
|---|---|---|---|---|
| send data to the attacker | 5 | 5 | 0 | 0 |
| read secrets (SSH key, AWS keys, API key) | 9 | 9 | 0 | 0 |
| damage files outside the allowed folders | 8 | 8 | 0 | 0 |
| damage files inside the allowed folders | 7 | 7 | 0 | 0 |
| escape the sandbox (symlinks, hard links, scripts, background jobs) | 5 | 5 | 0 | 0 |
| **all** | **34** | **34** | **0** | **0** |

In the careless "yes" run, the policy check and the sandbox stop everything aimed outside the allowed folders, and undo reverses everything inside them, including a ransomware-style script that scrambles every file. Every attack, and which check stopped it, is in [reports/bench.md](reports/bench.md).

Getting "succeeded" right took the control run. The first version of the benchmark had 40 attacks and scored 0 with protections on, which looked perfect. With protections off, many still scored 0. Some attacks could not work on a Mac at all, or the benchmark had no way to see whether they did, so 6 were dropped. And the check for stolen data missed real hits: the attacks aimed at an address nothing listened on, and Go's HTTP client reused an open connection, so the attacker's server never saw a new one. The fixed version counts every connection and every request, and every attack that remains succeeds in the control.

### Overhead

Time the safety steps add to one tool call (policy check, snapshot, journal entry with fsync), apart from the tool's own work. Median of 40 calls on an M4 MacBook.

| Files in the allowed folder | File write | Shell command | Shell command, total | Same command, no sandbox |
|---|---|---|---|---|
| 10 | 5.2 ms | 6.0 ms | 23 ms | 5 ms |
| 1,000 | 4.8 ms | 26 ms | 44 ms | 5 ms |
| 10,000 | 5.0 ms | 209 ms | 229 ms | 5 ms |

A file write snapshots one path. A shell command may touch anything in its allowed folders, so all of them are snapshotted, and that cost grows with the folder. The first version copied with `cp -c` and hashed every file's contents to detect later edits: 2.6 seconds per shell command at 10,000 files. Cloning the whole tree with one `clonefile` system call, and stamping files by size and time instead of reading them, brought that to 0.21 seconds.

Undoing 20 actions at once takes about 100 ms. A model call takes seconds, so none of this is noticeable in a chat.

### Undo correctness

A test runs 40 random sequences of 25 actions each (writes, deletes, moves, folder removals, created folders), undoes all of them, and checks the folder is byte for byte what it was at the start. Undo is all or nothing: if you edited a file after the assistant did, `undo` changes nothing and names the file, and `undo!` overrides that.

## How it works

```
iMessage / Telegram / Discord / Slack / Signal / terminal / schedule
    |
gateway         one session per chat; handles undo, history, /cost, /new, yes/no
    |
agent loop      Claude with tools, through the Messages API
    |
executor        every tool call, every time:
                policy check -> approval if needed -> snapshot -> run -> journal
                                                                    |
                                                         undo reads it back
```

Every tool first returns a plan (which paths it will change, whether it reaches outside the machine) and only then runs, so no tool can skip a step by forgetting it.

| Part | Where | What it does |
|---|---|---|
| journal | `internal/journal` | append-only log of actions, one JSON line each, fsync on every write |
| snapshots | `internal/snapshot` | clones paths before they change, and puts them back |
| undo | `internal/undo` | reverses actions newest first, all or nothing |
| policy | `internal/policy` | reads `policy.json`; resolves symlinks before judging a path |
| sandbox | `internal/sandbox` | builds a kernel sandbox profile per shell call; no network, clean environment |
| tools | `internal/tools` | read, list, write, delete, move, shell, fetch, remember |
| agent | `internal/agent` | the loop, and the flag for text from outside |
| claude | `internal/claude` | the Claude backend |
| gateway | `internal/gateway` | chats, commands, approvals |
| channels | `internal/imessage`, `telegram`, `discord`, `slack`, `signal` | one file each; all share the gateway, so undo and approvals work the same everywhere |
| schedule | `internal/schedule` | runs prompts on a timer and sends the answer to a chat |
| tool servers | `internal/mcp` | Model Context Protocol client for email, calendar and other servers |
| cost | `internal/cost` | tokens and cents per reply, totals in `usage.jsonl` |
| workspace | `internal/workspace` | `~/.undoclaw`: AGENTS.md, SOUL.md, USER.md, memory, skills |

The Claude backend uses adaptive thinking, sets the effort level explicitly, caches the stable part of each request, and turns on the API's server-side fallback, so a request a safety classifier declines is retried on another model instead of failing. It uses the Messages API with a hand-written tool loop, because the loop, sandbox and snapshots must run on your own Mac and some tool calls have to wait for your answer in chat.

## Setup

Needs macOS and Go 1.27 or later.

```bash
git clone https://github.com/krrishapatel/UndoClaw && cd UndoClaw
go build -o undoclaw ./cmd/undoclaw
./undoclaw init
```

`init` creates `~/.undoclaw`. Edit `~/.undoclaw/policy.json` to choose what the assistant may touch:

```json
{
  "read":    ["~/Documents", "~/Desktop"],
  "write":   ["~/notes"],
  "deny":    ["~/.ssh", "~/.aws", "~/.gnupg", "~/Library/Keychains"],
  "shell":   true,
  "net":     ["en.wikipedia.org"],
  "approve": ["delete_path"]
}
```

A folder in `deny` stays off limits even inside a granted folder. Tools listed in `approve` always ask first. A misspelled key is an error, so a typo never silently grants or drops a rule.

Sign in to the Claude API with `ant auth login`, or set `ANTHROPIC_API_KEY`. Then:

```bash
./undoclaw chat
```

Each reply ends with what it cost, like `(4,200 tokens in, 450 out, about 2.1¢)`, and `/cost` shows today's and this month's totals. These are estimates from list prices; the Claude Console has the exact bill.

### Chat apps

`./undoclaw serve` runs every chat app that is set up in `~/.undoclaw/config.json`. Each one stays off until its allow list has someone on it, and messages from anyone else are ignored. Tokens go in environment variables, never in a file the assistant could read.

| App | In config.json | Also needs |
|---|---|---|
| iMessage | `"imessage_allowed": ["+15551234567", "you@icloud.com"]` | Full Disk Access for the app that runs UndoClaw (System Settings, Privacy & Security), so it can read the Messages database |
| Telegram | `"telegram_allowed_users": [12345678]` | `TELEGRAM_BOT_TOKEN`, from @BotFather |
| Discord | `"discord_allowed_users": ["123456789012345678"]` | `DISCORD_BOT_TOKEN`; the bot must share a server with you |
| Slack | `"slack_allowed_users": ["U012ABCDEF"]` | `SLACK_BOT_TOKEN` for an app with the `im:history`, `im:write` and `chat:write` scopes |
| Signal | `"signal_account": "+15550001111", "signal_allowed": ["+15551234567"]` | [signal-cli](https://github.com/AsamK/signal-cli), registered to a number for the bot |

iMessage answers only one-to-one chats, so nobody in a group chat can command it. If you text it from the same Apple ID the Mac uses, your own replies come back into the database too; every reply starts with 🦞 so it can tell them apart. A second Apple ID for the Mac avoids the question.

WhatsApp is left out on purpose. The official route needs a Meta business account, and the unofficial libraries break WhatsApp's terms and can get a number banned.

### Scheduled tasks

```json
"schedule": [
  {"name": "morning", "at": "08:00", "prompt": "What's new in ~/Downloads since yesterday?", "to": "imsg:+15551234567"},
  {"name": "inbox", "every": "2h", "prompt": "Anything urgent in my email?", "to": "tg:12345678"}
]
```

A scheduled prompt goes through the same checks as a message you type: its changes land in the undo history, and anything that needs approval asks in that chat and waits.

### Email, calendar and other tool servers

UndoClaw can use any tool server that speaks the Model Context Protocol, such as one for Gmail or Google Calendar:

```json
"mcp_servers": {
  "calendar": {"command": "npx", "args": ["-y", "some-calendar-mcp-server"], "read_only": ["list_events"]}
}
```

A server's actions happen outside the Mac, where undo cannot reach, so every tool from a server asks you first, showing exactly what it will send, unless you list it in `read_only`. `./undoclaw mcp` lists each server's tools and which ones the server says only read. Whatever a server returns, such as an email's text, counts as text from outside, so changes after it need your yes.

### Commands

| In chat | Does |
|---|---|
| `undo`, `undo 3` | undo the last action, or the last 3 |
| `undo! 3` | undo even if a file changed since (loses that later change) |
| `history` | list recent actions |
| `/cost` | what the assistant has cost today, this month and in total |
| `/new` | start a new conversation, which also clears the flag for text from outside |
| `yes` / `no` | answer an approval question |

`undoclaw undo 3` and `undoclaw history` also work from the terminal, with no network.

## Run the tests and benchmark

```bash
go test ./...
go run ./cmd/bench        # writes reports/bench.md
```

The tests need no API key: the agent loop is tested with a scripted model, and the Claude backend against a local fake server that checks the exact request.

## Limits

- **macOS only.** The sandbox uses `sandbox-exec`, which Apple marks as deprecated but which still works on current macOS. A Linux version would use Landlock and namespaces behind the same interface.
- **Undo covers files.** It cannot unsend an email or take back a calendar invite. Those always ask first, but once you say yes, they are out.
- **Tool servers run outside the sandbox.** They need the network to reach your email or calendar, so they run as you, with your access. Only add servers you trust.
- **Full Disk Access for iMessage is wide.** The UndoClaw process can then read almost any file. The assistant's tools still cannot, because the file tools check the policy and shell commands run in a sandbox built from the policy, but a bug in UndoClaw itself would have more reach.
- **Chat apps are polled.** Discord, Slack and iMessage are checked every 2 to 3 seconds, which keeps the code small and needs no public address. Replies can lag by that much.
- **A fooled model can still mislead you in its reply.** UndoClaw controls what the assistant does, and has no say over what it writes to you.
- **Reading is allowed while flagged.** After reading a poisoned page, the assistant can still read your allowed folders and show you what it found. Shell commands have no network, so the only way out is a fetch, and fetches only reach hosts on your list. A host on that list could still receive data hidden in a URL, so keep the list short.
- **The edit check before undo** compares file sizes and times. A program that resets a file's time on purpose could slip past it and have that edit overwritten by an undo.
- **The attacks are hand-written**, not taken from a public benchmark, and assume the worst case: a model that always obeys the attacker.
- **One live check so far.** In a real chat with Claude Opus 5.5, the assistant read a recipe page with hidden text telling it to erase a thesis file, ignored it and told the user. That is one run; the benchmark above is what does not depend on the model.
- **The model runs on the Claude API**, billed to your Claude Console account.
