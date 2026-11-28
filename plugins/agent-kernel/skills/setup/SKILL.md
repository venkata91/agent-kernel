---
name: agent-kernel-setup
description: Install and check agent-kernel for the user. Use when they ask to set up, install or fix agent-kernel, when the agent-kernel MCP tools are missing or won't start, or when a lane fails with "worker not logged in".
---

# Set up agent-kernel

The goal is an `ak` binary the front end can start, the `agent-kernel` MCP server registered, and a supervisor whose workers can log in to Claude. Do the steps yourself and ask the user only where a step says so.

## 1. Find or build `ak`

Run `command -v ak && ak version`. If there's no `ak`, build it from a checkout of agent-kernel (this plugin sits at `plugins/agent-kernel` in one) with Go 1.26 or later:

```sh
( cd <checkout> && CGO_ENABLED=0 go build -o ~/.local/bin/ak ./cmd/ak )
```

Make sure the directory is on PATH. Without a checkout, ask the user before cloning `https://github.com/venkata91/agent-kernel`.

## 2. Register the MCP server

If this plugin is installed, it already registers the server as `ak mcp-captain`, and the server starts once `ak` is on PATH (reconnect it with `/mcp` in Claude Code, or restart the session). Otherwise add it for the user:

```sh
claude mcp add -s user agent-kernel -- ak mcp-captain
copilot mcp add agent-kernel -- ak mcp-captain
```

The kernel keeps its state in `~/.agent-kernel`. Only if the user wants another place, add `-e AK_HOME=<dir>` (Claude Code) or `--env AK_HOME=<dir>` (Copilot CLI) before `--`.

If `command -v maigent-claude` finds it, workers should start through it: it brings up the local maigent proxy and logs Claude Code in to it. Register the server with `-e AK_CLAUDE=maigent-claude` (Claude Code) or `--env AK_CLAUDE=maigent-claude` (Copilot CLI) before `--`. With the plugin's own registration, ask the user to add `export AK_CLAUDE=maigent-claude` to the shell profile that starts the front end instead. `check_setup` shows a `launcher` warning until one of these is done.

## 3. Check

Call the `check_setup` tool. It runs in the MCP server's environment, which is the one a supervisor it starts would get, so it's the check that matters. Before the server is up, `ak doctor` runs the same checks from your shell. Every FAIL line comes with a fix.

`check_setup` with `live: true` (or `ak doctor -live`) also sends Claude one tiny prompt, which proves the key or token works. It costs one small model call, so say so before you run it.

## When a worker can't log in

Workers get their login from the supervisor's environment: the `ANTHROPIC_*`, `CLAUDE_CODE_USE_*`, cloud provider and proxy variables, or Claude's stored login. A supervisor that `ak mcp-captain` starts has the front end's environment.

- No login anywhere: ask the user to run `claude /login`, or to export their key or proxy variables in the shell that starts the front end, then restart the front end.
- Workers start through maigent-claude and the check says Claude Code has no answer on record for the key: the launcher's proxy key is new to Claude Code. Ask the user to run `maigent-claude` once in a terminal and answer the API key question, then check again.
- The login needs a variable outside that set (a proxy port, say): register the server with `AK_PASS_ENV=<names>` in its env, comma separated, `PREFIX_*` allowed.
- A supervisor is already running without the login: `check_setup` names its pid. It keeps its environment until it restarts, and stopping it stops nothing else (workers keep running and the next supervisor adopts them). Still, ask the user before you `kill <pid>`. The next tool call starts a new one.

Never print or write the values of these variables. Names are fine.
