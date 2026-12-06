---
name: agent-kernel-setup
description: Check and fix agent-kernel setup for the user. Use when they ask to set up, install, check or fix agent-kernel, when the only agent-kernel tool is check_setup, when the agent-kernel tools are missing or fail to start, when a submit is refused with "not submitted", or when a lane fails with "worker not logged in".
---

# Set up agent-kernel

The plugin sets itself up. Its MCP server is a launcher script that finds an `ak` binary or builds one from the plugin's own source with Go, then serves the full tool set. Your job is to find what's missing, tell the user in plain words, and fix what you can. Don't hand the user a list of commands to run; run them yourself. Ask before you install anything, clone anything, stop a process or run the live login check.

## 1. Ask the kernel

Call `check_setup`. Relay every FAIL and warn line with its fix, in a sentence each, then act on them.

- **Only `check_setup` exists, and it says the build is under way:** the first build downloads Go modules and can take a minute or two. Tell the user, wait about a minute, and call `check_setup` again. When the build is done the server tells the client its tool list changed, and the full tool set appears (Claude Code and Copilot CLI both pick it up mid-session). With bash older than 4 that happens at the next `check_setup` call instead. If the tools still don't show, ask the user to restart the session.
- **Full tools, but `check_setup` warns about the `ak` build** (a background build failed, or the plugin's source changed and there's no Go or no writable directory to rebuild it): the session runs an `ak` built from older plugin source. Follow the fix it gives (read the build log it names and fix the cause as for a failed build below, or get Go as in the next item), then ask the user to restart the session.
- **No go command:** check with `go version`. If Go 1.26 or newer is missing, tell the user it's needed to build `ak` (and to rebuild it when the plugin's source changes), and offer to install it with their package manager (`brew install go`, or the tarball from https://go.dev/dl). Install only with their yes. Then call `check_setup` again; it builds `ak` by itself. If Go is installed but off the PATH the front end started with (asdf, mise, a fresh install), have the user add `export AK_GO=<path to go>` to the shell profile that starts the front end and restart it.
- **The build failed:** `check_setup` shows the end of the build log. An old Go (`go.mod requires go >= 1.26`) means upgrading Go, or pointing `AK_GO` at a newer one and restarting the front end. A network error while downloading modules means retrying once the network is back. Calling `check_setup` again retries the build.
- **It can't find its own source:** the plugin was installed in a way that left no checkout of agent-kernel next to it. Ask the user before you clone `https://github.com/venkata91/agent-kernel`, then ask them to set `AK_SRC` to the clone in the shell that starts the front end and restart it.

## 2. Check the tools workers need

Once the full tool set is there, `check_setup` covers these too. Before that, or to confirm a fix, check from the shell:

| Check | Needed for | Fix |
|---|---|---|
| `git --version` | everything | install git |
| `tmux -V` | everything: each worker runs in a tmux session | install tmux (`brew install tmux`, `apt install tmux`) |
| `claude --version` | everything: workers are Claude Code | install Claude Code |
| `gh auth status` | PR lanes, and reports on a PR | install the GitHub CLI and have the user run `gh auth login` (it's interactive). Push and local lanes and other reports work without it |
| `go version` | building `ak` | Go 1.26 or newer |

Install a missing tool with the user's package manager once they say yes.

If `check_setup` says the Claude Code version is outside the verified range, workers are refused at launch. Offer two ways out: install the verified version that `check_setup` names, or have the user add `export AK_ALLOW_UNVERIFIED=1` to the shell profile that starts the front end and restart it. A supervisor that is already running keeps its old setting until it is restarted.

A submit that would start the supervisor is refused while a check it needs fails; nothing is queued. Fix the listed problems and submit again.

Before delivery the kernel runs each repo's test and lint commands with the supervisor's PATH. A detected stack whose tool isn't on that PATH (say `npm` or `ruff`) is skipped, and `repo_checks` with only `repo` says so. Install the tool or save the commands with `repo_checks`. `delivery: no-mistakes` also needs the `no-mistakes` command on PATH and `no-mistakes init` run in the repo; a submit says which is missing.

## 3. Worker login

Workers are Claude Code sessions that log in with the supervisor's environment: the `ANTHROPIC_*`, `CLAUDE_CODE_USE_*`, cloud provider and proxy variables, or Claude Code's stored login. The supervisor the plugin starts gets the front end's environment.

- **No login anywhere:** ask the user to run `claude /login`, or to export their key or proxy variables in the shell that starts the front end, then restart the front end.
- **maigent-claude:** if `check_setup` warns that `maigent-claude` is on PATH but workers start claude directly, ask the user whether workers should log in through it. If yes, they add `export AK_CLAUDE=maigent-claude` to the shell profile that starts the front end and restart it. If the check then says Claude Code has no answer on record for the key, ask them to run `maigent-claude` once in a terminal and answer its API key question.
- **The login needs a variable outside that set** (a proxy port, say): the user exports `AK_PASS_ENV=<names>` (comma separated, `PREFIX_*` allowed) where the front end starts.
- **A supervisor is already running without the login:** `check_setup` names its pid. It keeps the environment it started with. Stopping it stops nothing else (workers keep running and the next supervisor adopts them), but ask the user before you `kill <pid>`. The next agent-kernel call that lists or changes lanes starts a new one.

`check_setup` with `live: true` sends Claude one tiny prompt to prove the login works. That costs one small model call, so ask before you run it.

Never print or write the values of these variables. Names are fine.

## Without the plugin

To register the server by hand (another MCP client, say), build `ak` from a checkout and register `ak mcp-captain`:

```sh
( cd <checkout> && CGO_ENABLED=0 go build -o ~/.local/bin/ak ./cmd/ak )
claude mcp add -s user agent-kernel -- ak mcp-captain
copilot mcp add agent-kernel -- ak mcp-captain
```

`ak doctor` runs the same checks as `check_setup` from a shell. State lives in `~/.agent-kernel` unless `AK_HOME` says otherwise.
