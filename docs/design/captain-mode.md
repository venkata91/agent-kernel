# Captain mode

Captain mode makes a chat session delegate by default: code changes, reviews and investigations in a local repo go to lanes, and the session keeps chat, status and lane management for itself. This page records what's built and the decisions behind it, taken by the captain on 2026-12-05.

## What's built

- **The captain agent.** The plugin ships `agents/captain.md`. Start a session as one with `claude --agent agent-kernel:captain`. Its prompt carries the delegate-by-default rule and the list of what stays inline (below). Its tools are the agent-kernel tools, Read, Grep and Glob, plus read-only tools for Slack, Jira, Linear and Datadog. It has no Edit, Write or Bash, so it can't fall back to inline edits whatever the model decides. `TestToolList` (`internal/captain/captain_test.go`) checks that the list names every agent-kernel tool and no write tool.
- **The SessionStart hook.** The plugin's `hooks/hooks.json` runs `scripts/ak-session-start` on startup, resume, clear and compaction. It runs `ak session-context`, which adds the routing rule and your current notes to the session, so a session that got the launcher stub's short instructions still gets them, and so does one after compaction. It's the fallback for sessions not started as a captain, and it stays advisory there. It never builds `ak`, prints nothing inside a lane's worker or judge, and never creates `AK_HOME`.
- **The PR pack for report lanes.** `submit_task` takes `pr` (a number or URL) on a report lane. Before launch the kernel fetches `refs/pull/N/head` from origin into the lane's `ak/` branch and starts the worktree there, then writes `gh pr view` JSON, the diff and the review comments into `pr/` in the run dir, read-only. The brief points the worker at them, so it needs no `gh` of its own, and a boxed report lane won't either.
- **A secret check on tasks, steers and answers.** `submit_task` and `ak submit` refuse a task or title that looks like it holds a token or private key, and `steer_lane`, `answer_question`, `ak steer` and `ak answer` refuse such a message or answer, with the same check memory notes get ([memory](../memory.md)). All of that text goes into the brief, the run logs and the lane's history.

## What stays inline

- Chat, status and everything that manages lanes: submit, answer, steer, clean up, memory notes.
- Small read-only questions: a few file reads, a grep, "what does this function do".
- Work that needs the captain's own MCP servers or credentials. Claude Code workers launch with `--strict-mcp-config` and only the ak server (`internal/adapter/claude/claude.go:189`; Copilot workers load yours, see [known gaps](../known-gaps.md)), so the captain reads Slack, Jira, Linear or Datadog and puts what the task needs in the brief.
- Work outside a repo. A lane needs a local checkout with an `origin` remote. The captain can't edit, so it tells you what to change.
- Fast interactive debugging, where a lane's start-up and summary-only answer get in the way.

## Decisions

1. **How a session becomes a captain:** the plugin's captain agent, launched with `--agent`, for enforced tool limits one session at a time. The SessionStart hook is the fallback for sessions not started as a captain.
2. **What the captain can do itself:** the agent-kernel tools plus Read, Grep and Glob, with no Edit, Write or Bash. Bash rules match command text and aren't a security boundary (https://code.claude.com/docs/en/permissions), and this host can't run Claude Code's sandbox to back them up. If that proves too limiting, the kernel adds tools for common status questions rather than giving Bash back.
3. **A host that can't run bwrap:** the container is fixed so bwrap works (unprivileged user namespaces and mount propagation), and that fix belongs to whoever builds the image. Until then, lanes on such a host run with `AK_SANDBOX=off`, as today. The Landlock fallback stays rejected ([sandbox](../sandbox.md#considered-and-rejected-a-landlock-fallback)).
4. **Network for report lanes:** a public-web egress posture, picked through a network setting per lane kind. Report lanes keep the public internet, and loopback, private ranges, link-local and metadata addresses are refused, once dev lanes go proxy-only. This reverses "there's no per-lane form" in [sandbox modes](../sandbox.md#modes). It's sandbox work (phases 2 and 4) and isn't built.
5. **The captain's integrations:** captain mode keeps the read-only Slack, Jira, Linear and Datadog tools to gather context for a brief, and drops their write tools. Later, a credential proxy (see [architecture](../architecture.md#where-each-part-lives)) gives lanes scoped access of their own.

## Limits

- The agent's integration tools are named for MCP servers called `slack`, `jira`, `linear` and `datadog`. Claude Code names a tool after its server, which you name, so with other names the captain has no integration tools. Copy `agents/captain.md` to `~/.claude/agents/` under another name and change the server part of each tool name.
- Plugin agents ignore `permissionMode`, `hooks` and `mcpServers` (https://code.claude.com/docs/en/plugins-reference), so the agent can't bring its own hooks or servers. The plugin's hook and server cover that.
- Read can still read credential files such as `~/.ssh` and `~/.config/gh`. Deny rules on those paths apply to Read; adding them to captain mode's setup is planned work.
- The captain can't answer "is CI green on that PR" itself. It offers a report lane instead.
- `wait_attention` still blocks the chat while it waits. A watch that doesn't block is planned work.
- Copilot CLI has its own agents and tool limits (`--agent=`, `--available-tools`). The plugin doesn't ship one for it.

## Don't box the captain

The ak MCP server is a child of the captain's process, and the supervisor it starts inherits the captain's environment and any box the captain runs in: `Setsid` gives it a new session, not new namespaces (`internal/captain/leader.go:89`). The supervisor pushes and opens PRs with `gh` and SSH. Putting the whole captain process in an OS box, or turning on Copilot CLI's local sandbox, which covers local MCP servers, would box the supervisor too, and delivery would break. Claude Code's own sandbox covers only Bash, PowerShell and Monitor commands and their children (https://code.claude.com/docs/en/sandboxing), so it leaves the server alone. Keep the captain safe with its tool list instead.
