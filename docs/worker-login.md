# Worker login

Workers log in to Claude the way you do, from environment variables or Claude Code's stored login. The supervisor passes each new worker the login variables from its own environment, and that's the only way they get there. With the plugin, the supervisor's environment is your assistant's.

The list is `ANTHROPIC_*`, `CLAUDE_CODE_USE_*` (Bedrock, Vertex, Foundry), `CLAUDE_CODE_OAUTH_TOKEN`, `CLAUDE_CONFIG_DIR`, the AWS and Google Cloud variables, and the proxy ones (`HTTPS_PROXY` and friends, `NODE_EXTRA_CA_CERTS`). `DefaultPassEnv` in `internal/adapter/claude/env.go` has all of it. `AK_PASS_ENV` adds more. At start the supervisor logs the names it will pass, never the values.

The values never touch disk. A tmux server or hc core keeps the environment of whoever started it, so the launch script first unsets every name on the list. Then it reads the login from a FIFO in the run dir (`env.pipe`, mode 0600) that the supervisor writes once the session opens it. Nothing else in the run dir holds a value, and neither do `ak.db`, the audit trail or the logs. That's all the protection there is: a worker can read its own login, and so can anything else running as you. The tmux server or hc core that a supervisor started also keeps that supervisor's environment, login included, for as long as it runs.

The supervisor resolves `AK_CLAUDE` (default `claude`) to an absolute path when it starts and refuses to start if it can't. Workers run with `DISABLE_AUTOUPDATER=1`.

Git's repository variables (what `git rev-parse --local-env-vars` lists, like `GIT_DIR`, `GIT_CONFIG_COUNT` and `GIT_CONFIG_PARAMETERS`) never reach the kernel's `git` and `gh` calls or a worker, and `AK_PASS_ENV` can't put them back. So git config passed in the environment is dropped too. Put it in a git config file instead.

## Launchers such as maigent-claude

`AK_CLAUDE` can name a launcher that sets things up and then runs `exec claude "$@"`. `maigent-claude` is one: it makes sure the local maigent proxy is up, points Claude Code at it and execs `claude`. With `AK_CLAUDE=maigent-claude`, workers log in through it and nothing has to be copied from your shell. The kernel skips the launcher's output when it reads `claude --version` and `claude auth status`. Each step execs, so the pid the kernel tracks is Claude Code's, and hooks and `--resume` relaunches work as with plain `claude`.

`check_setup` and `ak doctor` suggest `AK_CLAUDE=maigent-claude` when it's on PATH and `AK_CLAUDE` isn't set. If the launcher upgrades Claude Code after the version check, the kernel doesn't see it.

## When a worker can't log in

The lane fails at once with `worker not logged in: <why>` (or `worker's account can't be used: <why>` or `worker's model isn't available: <why>`, below), which `ak status`, `ak show`, `needs_attention` and the notify command all show. The kernel doesn't nudge or relaunch it. It catches this in five places:

- Before launching it runs `claude auth status` with the environment a worker would get, once per launch pass (every lane launched in one tick shares the result). No login, no launch.
- Claude Code asks once whether to use an `ANTHROPIC_API_KEY` it hasn't seen, and a worker can't answer. So before launch the kernel looks for an answer in `customApiKeyResponses` in `~/.claude.json` or `$CLAUDE_CONFIG_DIR/.claude.json` (undocumented by Claude Code, matched against 2.1.332). Through maigent-claude it checks the launcher's key instead. With no answer on record the launch is refused, and the fix is to run `claude` (or the launcher) once in a terminal and answer. For other launchers the kernel can't see the key, so a stuck worker is caught only by the launch grace check.
- A key the API rejects makes Claude Code send `StopFailure` with `authentication_failed`, which fails the lane. So do `oauth_org_not_allowed`, `account_on_hold`, `billing_error` (such as "Credit balance is too low") and `verification_required`, which Claude Code also stops on, with `worker's account can't be used: the harness reported "<what Claude Code said>"`. The message stays quoted because a worker can send this hook itself. Logging in again won't fix these: the user has to fix the account, as the message says. `model_not_found` fails it with `worker's model isn't available: the harness reported "<what Claude Code said>"`. The kernel never passes `--model`, so the model comes from Claude Code's user or project settings, `ANTHROPIC_MODEL` and related variables, or what the provider account allows. A fix in your Claude Code user settings takes effect when the lane is retried, but a project-settings fix reaches only worktrees that have it. A running supervisor keeps the environment it started with, so a variable fix needs a new supervisor started from the fixed environment. With the plugin that environment is your assistant's: restart the assistant from a shell with the fix, then stop the supervisor, as [setup](setup.md) describes. `cloud_credential_error` doesn't fail the lane; see below.
- A worker still at a login prompt when the 120-second launch grace check fires fails with what the screen said.
- Claude Code fires its hooks even when it only shows `Not logged in`, so a worker can look idle. The idle check reads the last 8 lines of the screen before it nudges, and a login error there fails the lane.

A Bedrock, Vertex or Foundry worker whose credentials don't load sees `API Error: Could not load AWS credentials · ...` (or Google Cloud, or Azure). Claude Code marks that error transient, so the lane doesn't fail: the worker is nudged like any idle one, in case the credentials come back. If that line is still in the last 8 lines of the screen when the nudges run out, the lane parks as stale with `worker's cloud credentials didn't load: ...`, and the captain is told to have the user refresh them, then `resume_lane`. A reviewer that parks this way fails the lane it reviews, and the captain is told to have them refreshed, then `retry_lane`.

`submit_task` won't queue a task when it would start a supervisor whose workers can't log in. With a supervisor already running it queues the task and warns about each failing check.
