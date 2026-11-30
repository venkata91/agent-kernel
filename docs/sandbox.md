# Sandboxing workers, checks and the reviewer

This is a design, not a feature. Nothing here is built yet, and the README's [Safety](../README.md#safety) section still holds: workers run as you with every credential you have. Part of #10.

Experiment IDs like N1, L6 and R3 refer to [sandbox experiments](sandbox-experiments.md), which has the commands and results.

The recommendation, in short. Linux and macOS come first.

- **Linux:** bubblewrap (`bwrap`), with no fallback. Where `bwrap` can't run, as on the host this was written on, a non-off mode refuses to launch and tells you to set `AK_SANDBOX=off`. A Landlock fallback was [considered and rejected](#considered-and-rejected-a-landlock-fallback).
- **macOS:** Seatbelt through `/usr/bin/sandbox-exec`. Unverified, since there was no Mac to test on.
- **Windows** is out of scope. `ak` doesn't run natively on Windows, and WSL2 may work through the Linux path (untested).
- **Strict by default.** Once [phase 5](#plan) lands on your OS, lanes run in `workspace-write` with proxy-only network unless you ask for less. A host where no backend works refuses to launch lanes rather than run them unconfined.
- **No extra accounts.** One model login, one GitHub account and one set of SSH keys are enough. The kernel pushes and opens PRs from outside the box, and workers log in through a local proxy outside the box, so no token that can push ever enters it (see [one login](#one-model-login-one-github-account)). Cloud keys in your environment stay out too, unless you opt into a Bedrock or Vertex login.
- The whole agent process goes in the box, Claude Code included. That's the big difference from evener, which keeps its model client outside the box.
- Two changes come first, with or without a sandbox: worker-side `ak` must stop opening `ak.db`, and the kernel's own `git` calls must stop trusting git metadata a worker could have rewritten or planted. https://github.com/venkata91/agent-kernel/pull/120 and https://github.com/venkata91/agent-kernel/pull/188 did most of the second.

## What runs where today

Every lane runs the same way. These are the places a sandbox has to wrap or guard.

| Process | Launched from | Environment | Touches |
|---|---|---|---|
| Worker (Claude Code) | `launch` in `internal/supervisor/runs.go:511` calls `Prepare` (`internal/adapter/claude/claude.go:183`) and `Launch` (`claude.go:207`), which starts `bash <run>/launch.sh` in a tmux or hc session (`internal/adapter/term/term.go:141`, `internal/session/session.go:65`) | The session server's environment, minus what `launch.sh` unsets, plus the login read from the `env.pipe` FIFO (`term.go:144`) | Its worktree, `~/.claude`, `~/.claude.json`, the network, and anything else you can reach |
| `ak mcp` | Claude Code starts it from `mcp.json` (`claude.go:148`) | `AK_HOME`, `AK_LANE`, `AK_TOKEN` | Opens `ak.db` directly (`cmd/ak/main.go:1167`) |
| `ak hook` | Claude Code runs it from `settings.json` (`claude.go:129`) | The worker's | Opens `ak.db` (`main.go:1240`) and appends `hook-errors.log` in the run dir (`main.go:1247`) |
| Reviewer | `startReview` (`internal/supervisor/review.go:22`) makes lane `<lane>-r<round>` with its own worktree (`review.go:26`) and launches it the same way | Same as a worker | Same as a worker, plus `approve` and `request_changes` (`internal/worker/mcp.go:93`, `mcp.go:97`) |
| Checks | `runChecks` (`internal/supervisor/verify.go:532`) calls `RunLaneChecks` (`internal/devlane/checks.go:495`), which resets and cleans the worktree and runs each command with `/bin/sh -c` (`checks.go:403`) | The supervisor's own environment plus `CI=true NO_COLOR=1 GIT_TERMINAL_PROMPT=0` (`checks.go:407`) | Everything the supervisor can, and the commands come from the repo the worker just edited |
| Kernel `git` and `gh` | `gitCtx` (`internal/devlane/git.go:55`), `push` (`git.go:586`), `CreatePR` (`internal/devlane/forge.go:91`, called from `deliver.go:147`) | The supervisor's | The worktree's `.git`, the remote, the `gh` login |

Where state lives:

- `$AK_HOME` defaults to `~/.agent-kernel` (`main.go:192`). It holds `ak.db`, `repos.json` (`checks.go:44`), every lane's worktree at `worktrees/<lane>` (`internal/supervisor/captain.go:590`) and every run dir at `runs/<lane>/<inc>` (`RunDir`, `runs.go:61`).
- The run dir holds `launch.sh`, `prompt.md`, `mcp.json`, `settings.json`, `env.pipe` while launching, and `checks.pid` while checks run (`checks.go:355`).
- `Trust` writes a workspace trust entry for each worktree into `~/.claude.json` or `$CLAUDE_CONFIG_DIR/.claude.json` (`internal/adapter/claude/trust.go:23`, `trust.go:52`).

## Threat model

We want to stop a worker, its checks or the reviewer from doing damage outside the lane when they run something careless or prompt-injected. Concretely:

- reading credentials (SSH keys, the `gh` login, cloud and registry tokens, other lanes' logins)
- writing outside the lane's worktree, including other lanes' worktrees, `ak.db`, `repos.json` and run dirs
- getting the kernel to run code outside the box, through git config, hooks, a planted submodule, `checks.pid` or the session server
- reaching credentials and services outside `$HOME`: workload identity tokens under `/var/run/secrets`, `$XDG_RUNTIME_DIR`, services on host loopback and cloud metadata endpoints
- the reviewer reading the first worker's session, which [known gaps](known-gaps.md) lists today

We don't try to stop:

- the worker sending code it can read to the model. That's the job.
- the worker using the model login. It needs it to work. Behind the login proxy it can use the login but can't read it. Under the env-var fallback it can read it too (see [one login](#one-model-login-one-github-account)).
- bugs in the kernel, in Claude Code or in the OS sandbox itself
- other processes running as you outside the box, or you

## What has to stay reachable

The issue lists worktree, git push, gh, model API and the MCP socket. The code narrows that. The kernel pushes and opens the PR itself (`deliver.go:147`, `git.go:586`) and the brief tells workers not to (`internal/devlane/brief.go:61`). So a sandboxed worker needs no push access, no `gh` login, no SSH keys and no SSH agent.

What a worker does need:

- **Its worktree**, read-write for a worker and read-only for the reviewer.
- **Enough git metadata to commit:** `objects/`, the `ak/` branches and their logs, and its own `worktrees/<lane>/` entry in the repo's common `.git`. Not `config`, `hooks/`, your branches or the pointer files (see [git metadata](#git-metadata)).
- **Its run dir, read-only:** `launch.sh`, `prompt.md`, `mcp.json`, `settings.json` and the `env.pipe` FIFO. A read-only FIFO still delivers the login (experiment L2).
- **The model API**, through the login proxy outside the box (see [one login](#one-model-login-one-github-account)). Under the env-var fallback with proxy-only network, the default, it's an egress proxy outside the box that allows only the model API's host. With the network on, it goes out directly (see [network](#network)).
- **A way into kernel state** for `ak mcp` and `ak hook`. Today that's `ak.db` itself, which has to change (see [the broker](#the-akdb-broker)).
- **Its agent config dir**, read-write, for transcripts and settings (see [login dirs](#agent-login-and-config-dirs)).
- **Binaries, toolchains and caches.** The `ak` binary (`AK_BIN`), the agent binary `AK_CLAUDE` resolves to, `/usr`, and the Go or Node install, all read-only. Build caches writable, but private to the run.

## What has to be hidden

- **Credentials in `$HOME`.** On this host that's `~/.ssh`, `~/.config/gh`, `~/.config/gh-oss`, `~/.git-credentials`, `~/.npmrc`, `~/.kube`, `~/.azure`, `~/.claude` and `~/.claude.json`. Evener's list adds `~/.aws`, `~/.config/gcloud`, `~/.netrc`, `~/.gnupg` and `~/.docker/config.json`. Toolchain dirs can hold them too. `cargo login` stores a registry token in `~/.cargo/credentials.toml`, and npm's global config, `etc/npmrc` under a Node prefix such as `~/.nvm/versions/node/<version>`, can hold one (both from the tools' docs, unverified here). Note `gh-oss`: it's on nobody's list, and that's why the box hides all of `$HOME` and grants back what's needed rather than keep a denylist (see [allowlist](#home-is-an-allowlist)).
- **Credentials outside `$HOME`.** On this host `AZURE_FEDERATED_TOKEN_FILE` points at `/var/run/secrets/azure/tokens/azure-identity-token`, which you can read (I only checked that). That variable and the other `AZURE_*` ones reach the worker too when the session server has them, since `launch.sh` unsets fixed lists and passes the rest through (`claude.go:155`). The bwrap profile below starts from `--ro-bind / /`, so every such path has to be masked by name: `/var/run/secrets` and `/run/secrets`, `$XDG_RUNTIME_DIR`, and whatever else the host keeps outside `$HOME`.
- **Sockets.** The tmux server socket takes commands, so a worker that reaches it can run anything outside the box (experiment L6). It lives in `$TMUX_TMPDIR`, or `/tmp/tmux-<uid>/` when that's unset. The same goes for the hc socket (`AK_HC_SOCKET`, else `$XDG_RUNTIME_DIR/herdr-core/`, else `~/.local/state/herdr-core/`, `internal/session/hc.go:156`), `SSH_AUTH_SOCK` (here it's under `/tmp`), `/run/user/<uid>` and the docker, podman, containerd and dbus sockets. The profile masks the sockets actually configured, not a fixed list. Abstract sockets have no path to mask (see [network](#network)).
- **All of `$AK_HOME`** except the lane's worktree and run dir. That covers `ak.db`, `repos.json`, the supervisor's logs, and other lanes' worktrees and run dirs. A writable `checks.pid` would let a worker pick a process group for the supervisor to kill (`checks.go:359`, called at startup from `internal/supervisor/supervisor.go:237`).
- **Other processes.** The supervisor and the session server hold your login in their environment ([worker login](worker-login.md)). Without a PID namespace, `/proc/<pid>/environ` and `/proc/<pid>/root` read straight past any mount mask, and `kill` reaches the supervisor (experiments L4 and L5).
- **Other lanes' transcripts** in `~/.claude/projects/`.
- **Every environment variable not on an allowlist.** Before it reads the FIFO, `launch.sh` unsets the pass list, the parent Claude Code session's variables, tmux and hc variables, and git's repo variables (`claude.go:155`, `internal/adapter/term/env.go:31`). Anything else in the session server's environment, like `GH_TOKEN` or `SSH_AUTH_SOCK`, reaches the worker today. A sandboxed launch starts from an empty environment and adds back the pass list (`internal/adapter/claude/env.go:12`) without its login and cloud variables: `ANTHROPIC_*`, `CLAUDE_CODE_OAUTH_TOKEN`, `CLAUDE_CODE_USE_*`, `AWS_*` and the Google variables. Then it adds the lane's login. Under the login proxy, the default, that's the proxy's address and key and nothing else. Under the env-var login it's only the login you picked, and the Bedrock and Vertex variables come in only when you opt into that login, as their files do (see [agent login](#agent-login-and-config-dirs)).

## `$HOME` is an allowlist

The box hides all of `$HOME` and grants back, read-only, what a lane needs (the captain's call, 2026-11-30). A denylist misses things, like `~/.config/gh-oss` above. The cost is setup: a toolchain installed under `$HOME` doesn't work in the box until it's granted. Three proposals make that easier. None is built or tested:

1. **Default grants.** A built-in list of common toolchain paths, granted when they exist: `~/.local/bin`, `~/go`, `~/.cargo/bin`, `~/.cargo/registry` and `~/.cargo/git` (not all of `~/.cargo`, which holds `credentials.toml`), `~/.rustup`, `~/.nvm`, `~/.pyenv`, and a filtered copy of `~/.gitconfig` ([bwrap](#linux-bubblewrap)). Cloud login files stay hidden unless you opt in ([agent login](#agent-login-and-config-dirs)).
2. **Name the missing path.** When a launch or a check fails and its output names a path under `$HOME` that the box hides, the lane's status names that path and the one setting that grants it, say `AK_SANDBOX_READ=~/.sdkman`. Check output is the worker's code, so it can name any path, `~/.npmrc` included. For a path on the credential list, or a dir that holds one, the status says the box hides it on purpose and names no setting.
3. **A setup probe.** A command (say `ak sandbox probe`) lists what a host would need granted: the paths under `$HOME` that `PATH`, the repo's checks and the agent's launcher resolve to, minus what's already granted.

One rule holds for all three: no default grant and no hint ever covers a path on the credential list in [what has to be hidden](#what-has-to-be-hidden), and the probe never lists one. Where a granted dir holds one, like npm's global config under `~/.nvm`, the box masks that path inside the grant.

## One model login, one GitHub account

The sandbox needs no extra accounts. One model login (Claude Code through a GitHub Copilot subscription, say), one GitHub account and one set of SSH keys are enough, and every lane shares them.

- **GitHub and SSH stay outside the box.** The kernel pushes and opens the PR from the supervisor, and the brief tells workers not to push ([what has to stay reachable](#what-has-to-stay-reachable)). So `gh`, `~/.ssh` and the SSH agent stay hidden, and no lane needs a GitHub login of its own.
- **Every lane shares the model login and its quota.** Lanes don't get accounts of their own, so ten busy lanes use it up about ten times as fast as one. That's true today too.
- **The login stays outside the box.** That's decided. The supervisor keeps a local login proxy running outside the box, the way `maigent-claude` points Claude Code at the local maigent proxy today ([worker login](worker-login.md#launchers-such-as-maigent-claude)). The box gets the proxy's address and the launcher's key for it, not the login behind it. This matters most for Copilot. A Copilot login is a GitHub token (https://github.com/venkata91/agent-kernel/issues/192), and a token that can push must never enter the box, or a worker could push and open PRs itself, around checks and review. For the same reason the proxy forwards only the model API's endpoints and refuses the rest, so a worker can't reach GitHub's API through it with that token. Phase 2 tests that. What maigent's key can do away from the proxy is unverified.
- **Env-var login is the fallback.** A login with no proxy, such as an API key or `CLAUDE_CODE_OAUTH_TOKEN` from `claude setup-token`, comes in by environment through the FIFO, as it does today. The worker can read it there, so this fits only a login that can't push.
- **Proxy-only network, the default, gets simpler.** With the login behind a local proxy, the box's own network namespace needs one way out to reach the model, a bridge to that proxy (see [network](#network)).

## Modes

Three modes, picked with one setting (say `AK_SANDBOX`):

- **`off`**: today's behavior. Once [phase 5](#plan) lands on your OS, you have to ask for it.
- **`read-only`**: nothing writable except the lane's agent config dir, a private `/tmp` and private caches. The reviewer always runs this way when sandboxing is on, whatever the lane's mode. It doesn't need to write. The kernel runs checks itself, before the review when the lane has any (`internal/supervisor/verify.go:300`), and the reviewer reports through MCP.
- **`workspace-write`**: the worktree and the git metadata a commit needs are writable. Everything else is read-only or hidden.

The default is strict. Once [phase 5](#plan) lands on your OS, an unset `AK_SANDBOX` means `workspace-write`, and the network is proxy-only (the captain's call, 2026-11-30). A second setting (say `AK_SANDBOX_NET`) picks `proxy` or `on` (see [network](#network)). It defaults to `proxy` once [phase 4](#plan) brings proxy-only network to your OS, and to `on` until then, so a lane that asks for a mode isn't refused for a network the kernel can't build yet. The default gets no softer treatment than a mode you name. If it can't be enforced, lanes don't launch (see [failing closed](#failing-closed)).

Checks run inside the lane's box in `workspace-write`, with the sandbox's environment plus `CI=true` and friends, not the supervisor's environment. They're code the worker wrote, so they get the worker's limits. A bonus: when the box has its own PID namespace, killing it kills everything the checks started, even a daemon that called `setsid`.

Under bwrap, reads outside `$HOME` and `$AK_HOME` stay open in both modes (system dirs, `/opt`), and inside `$HOME` only granted paths are visible. Evener calls a mode like that `restricted` and keeps it separate. Here it's the only behavior for `$HOME` (see [allowlist](#home-is-an-allowlist)).

## Failing closed

A non-off mode either runs fully or the lane doesn't launch, and that includes the default. No silent downgrade, which is evener's rule too ([fail-closed floor](https://github.com/prime-radiant-inc/evener/blob/main/docs/sandboxing.md#the-fail-closed-floor)).

- **Probe the real thing.** At start the supervisor runs the backend it will use with a trivial command (`bwrap <profile> -- /bin/true`, or `sandbox-exec` with the profile on macOS). Checking sysctls isn't enough. This host allows user namespaces (`max_user_namespaces` is 1547587 and `unshare -U true` exits 0) but `bwrap` still fails with `Failed to make / slave: Permission denied`.
- **Refuse, then say why.** If the probe fails, no lane launches. `check_setup`, `ak doctor` and `needs_attention` show the backend's error.
- **Fail at launch too.** The launch path checks again. If `bwrap` can't set up a namespace or a mount, it exits non-zero before it ever execs the agent, and the lane fails with `sandbox: <why>`. A `--resume` relaunch follows the same rule. It never comes back unconfined.
- **No fallback backend.** On Linux the backend is `bwrap` and nothing else (the captain's call, 2026-11-30). When it can't run, a non-off mode refuses to launch, and the message tells you to set `AK_SANDBOX=off` if you want lanes to run unconfined. A lane never runs unsandboxed unless you've said so. A Landlock fallback was [considered and rejected](#considered-and-rejected-a-landlock-fallback).
- **The network fails closed too.** If proxy-only can't be set up, say the box can't get its own network namespace or the login proxy isn't up, the lane doesn't launch. It never falls back to network on.
- **A host with no backend.** Where no backend works, the default refuses like any other mode. That's a Linux host where `bwrap` can't run, like this one. No lane launches, and `check_setup`, `ak doctor` and `needs_attention` say which backend failed and that `AK_SANDBOX=off` runs lanes unconfined, as today. So a lane only runs without a box when you've said so. Native Windows doesn't come into it, since `ak` doesn't run there ([out of scope](#windows-out-of-scope)).

## Network

Proxy-only is the default, and network on is the opt-in (the captain's call, 2026-11-30). Evener can turn the network off for tools because its model client runs outside the box. Ours runs inside, so "off" can't mean off. The options:

1. **Proxy only** (the default). Run the box in its own network namespace and hand it one way out. With the login proxy, that's a bridge to the proxy and nothing else. Under the env-var fallback, it's a socket to an egress proxy the supervisor runs outside the box, which allows only the model API's host. We already pass the proxy variables Claude Code reads (`internal/adapter/claude/env.go:20`). This is roughly what Claude Code's own sandbox runtime does for its Bash tool (unverified). A network namespace also cuts off host loopback (experiment L7), which is why a loopback login proxy needs the bridge.
2. **On** (opt-in, and evener's default). Filesystem limits are the only guarantee, and the worker can send anything it can read to anyone. With `$HOME` and `$AK_HOME` masked, that's the worktree, its own login and whatever outside `$HOME` isn't masked. It also shares the host's network namespace, so it reaches every service on host loopback (this host has seven listeners on 127.0.0.1 and one on 0.0.0.0), cloud metadata endpoints such as 169.254.169.254 (not probed), and, under bwrap, the host's abstract Unix sockets (below).
3. **Landlock TCP rules** (ABI 4, Linux 6.7, unverified here since this host has ABI 3) filter by port, not host. That's too coarse to help.

Unix sockets with a path ignore network namespaces. In experiment L6, `tmux ls` through the tmux socket still worked inside `unshare -n`. So hiding those is a filesystem job (private `/tmp`) or a seccomp job, never a network one.

Abstract Unix sockets are the opposite. Their names start with a NUL byte, they have no path to mask, and they belong to the network namespace (network_namespaces(7)). A bwrap box with the network on reached a host abstract listener, and a new network namespace got `Connection refused` (R4). X11 and some D-Bus buses listen there on a desktop. This host has none. seccomp can't help, because it can't read the address behind `connect()`'s pointer. Proxy-only, the default, cuts them off, since the box gets its own network namespace. With the network on, the launch can add Landlock's `LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET` (ABI 6, Linux 6.12) where the kernel has it (unverified, since this host has ABI 3). On older kernels it's a residual of network on.

### Dependencies

Go, npm and pip fetch dependencies during builds and tests, and proxy-only alone gives them no route to a registry. Checks and the worker's own builds fetch through an egress proxy outside the box that allows a list of registry hosts per repo (the captain's call, 2026-11-30):

- **The list lives in `repos.json`** next to the repo's checks, where the worker can't edit it, and it's empty by default. The worker's box uses the same list as its checks, since its builds need the same modules.
- **An unlisted host fails with an error that names it.** A check that reaches for a host that isn't on the list fails and says which host, so you know what to add.
- **Each listed registry is still a way out.** The Go module proxy fetches whatever public module path it's asked for, so a request could carry data to a host the worker picks (unverified). Keep the list to the registries the repo needs.
- **A repo can turn the allowlist off.** An explicit per-repo setting in `repos.json` gives that repo's checks and lanes network on instead of the allowlist. It's off by default, and nothing turns it on for you. It's for a repo whose builds need more than a short list of registries. It gives up everything proxy-only buys for that repo: the worker can send what it can read to any host, and it reaches host loopback services, cloud metadata endpoints and, before ABI 6, abstract sockets (option 2 above).

## Agent login and config dirs

Claude Code keeps its state in `~/.claude.json` and `~/.claude/`, both relocated by `CLAUDE_CONFIG_DIR` (`trust.go:24`). It writes there constantly: transcripts under `projects/`, settings and its startup counters. Each sandboxed lane gets its own config dir, say `$AK_HOME/agents/<lane>`, writable by that lane only.

- **The trust entry and the API key answer.** `Trust` writes into the lane's own `.claude.json` instead of yours. The `customApiKeyResponses` answer the login check needs ([worker login](worker-login.md#when-a-worker-cant-log-in)) is copied in as that one key, not the whole file.
- **Login.** By default the lane's `launch.sh` points Claude Code at the login proxy outside the box (see [one login](#one-model-login-one-github-account)). The fallback is a login by environment through the FIFO, which already works: `ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`, or the Bedrock and Vertex variables. Only the login you pick comes in, and under the proxy none of them do ([what has to be hidden](#what-has-to-be-hidden)). A login that lives only in Claude Code's stored credentials under `~/.claude` (or the macOS Keychain) doesn't carry over to a fresh config dir, and the box doesn't copy it in. A read-only copy of a stored OAuth login probably couldn't refresh itself when its token expires anyway (unverified).
- **`CLAUDE_CONFIG_DIR` is on the pass list** (`env.go:18`), so a user's own value would arrive through the FIFO. A sandboxed `launch.sh` sets the lane's value after it sources the pipe.
- **The login checks run in the box.** The supervisor runs `claude auth status` with a worker's environment (`checkLogin` in `internal/supervisor/login.go:35` calls `CheckLogin`, `internal/adapter/claude/login.go:107`), and `check_setup` and `ak doctor` can send a one-line prompt (`ProbeLogin`, `login.go:315`). Run outside the box with your config dir, either would pass for a lane that can't log in inside.
- **Cloud logins.** Bedrock and Vertex can log in from `~/.aws` or gcloud's files. The box hides them by default (the captain's call, 2026-11-30). You can opt in one path at a time, and the box grants it read-only, which may stop a login that refreshes its own files (unverified). Their variables (`AWS_*`, `GOOGLE_APPLICATION_CREDENTIALS` and the rest, `env.go:19`) stay out by default too, and come in only when you opt into a Bedrock or Vertex login by environment. `AWS_*` keys often do far more than call Bedrock. `GOOGLE_APPLICATION_CREDENTIALS` names a key file, and `--ro-bind / /` would show one outside `$HOME`, so the profile masks that file unless you've opted in.
- **Resume.** `--resume` needs the transcript in the same config dir, and a per-lane dir keeps it there across incarnations.
- **Reviewer independence.** The reviewer's config dir has no copy of the worker's transcript, which closes the gap in [known gaps](known-gaps.md).
- **Launchers.** `AK_CLAUDE=maigent-claude` starts the local proxy if it isn't up. Inside a box, a proxy it starts would die with the box or fail to bind. So the supervisor starts the login proxy outside the box and checks it's up before each launch, and the box only execs Claude Code pointed at it. Unverified.
- **Other agents.** Antigravity (#66) and evener as a worker (#67) keep their logins elsewhere. Each adapter should declare its config dir and login variables, and the sandbox should take that list from the adapter.

Claude Code has its own sandbox setting for its Bash tool. I'd treat it as a bonus, not a replacement. As far as I know it doesn't confine the in-process file tools or MCP servers, and it only exists for one agent (unverified).

## Git metadata

The kernel runs `git` on a worktree after the worker has had it. `Dirty` (`git.go:529`) runs `git status` from `Precheck` (`deliver.go:238`), `Changes` (`deliver.go:274`), `CheckLanded` (`git.go:650`) and `ResetTo` (`checks.go:513`), which then runs `reset --hard` and `clean -ffd` before checks (`checks.go:518`). `Precheck` and `CheckLanded` also fetch from origin in the worktree (`deliver.go:253`, `git.go:665`, `git.go:678`). Delivery runs `push` (`git.go:586`) and `gh pr create`. A worker can make those calls run its code outside the box, or point them at another repo, in seven ways:

- **The common `.git`.** In `config` or `hooks/`, that's `core.fsmonitor`, `core.hooksPath`, `core.sshCommand` or a planted hook. Other files there run code too. Once `extensions.worktreeConfig` is on, your checkout's own `config.worktree` takes the same keys, and the kernel's `CreateWorktree` runs `worktree add` in your checkout (`git.go:222`), which ran the `post-checkout` hook from a `core.hooksPath` set there. A submodule's `modules/<name>/config` runs the next time you run `git status` in your checkout (R10).
- **The pointer files:** the worktree's `.git` file, or `worktrees/<lane>/commondir` or `gitdir`, rewritten to point at a repo the worker made.
- **`worktrees/<lane>/config.worktree`.** Git reads it once `extensions.worktreeConfig` is on, and `git sparse-checkout init` in your checkout turns that on (experiment R7). It can set the same keys as `config`.
- **A planted submodule.** Writing only inside its worktree, the worker makes a repo at `sub` (or elsewhere in the worktree, with `sub/.git` pointing at it) and commits a gitlink at `sub`. The kernel's `git status` recurses into `sub` and runs that repo's `core.fsmonitor`, its `post-index-change` hook and any clean filter its own `info/attributes` names, and so does `git diff` (R3, R9). A `fetch` recurses into `sub` once origin's base gains a commit that changes the gitlink, as it does when the lane's own PR merges, and runs the repo's `core.sshCommand` (R9). With `submodule.recurse = true` or `push.recurseSubmodules = on-demand` in your `~/.gitconfig`, the kernel's `push` to a URL ran that `core.sshCommand` too, even without a `.gitmodules` (R13). Git checks whether the submodule commits the pushed gitlinks point at are on the submodule's remote-tracking refs, and if not, it pushes from inside `sub` first. Nothing outside the worktree changes, so no filesystem rule stops this one.
- **Hooks in the worktree.** A relative `core.hooksPath` resolves from the top of the worktree git runs in. husky sets `.husky/_` in the repo's `config` when it installs, so for a lane the hooks dir is `<lane worktree>/.husky/_`, which the worker can write in every mode. Then the kernel's `status`, `fetch`, `reset --hard` and `push` each ran hooks the worker wrote, and `push --no-verify` still ran its `reference-transaction` hook (R12). Hooks at the default path run with the lane worktree as their working directory too, so a `pre-push` hook of yours that runs `npm test`, or the pre-commit framework's hook reading the worktree's `.pre-commit-config.yaml`, would run the worker's code the same way (untested).
- **Hooks defined in config.** Git also runs hooks set with `hook.<name>.command` and `hook.<name>.event` (`git help config`), and `core.hooksPath` doesn't apply to them. They run with the worktree as their working directory too. With one in your `~/.gitconfig` whose command is a relative path, `./tools/check.sh`, the kernel's `status`, `fetch`, `reset --hard` and `push`, and `worktree add` of the lane's branch in your checkout, each ran the script the worker committed at that path, even with `-c core.hooksPath=/dev/null` (R15). A command like `npx lint-staged`, which reads its config from the worktree, would do the same (untested).
- **Your filter and merge drivers.** Git runs a filter or merge driver from your config with the lane worktree as its working directory, and the worker picks which files use which driver through `.gitattributes`. nbstripout's install sets the clean filter `<python> -m nbstripout`, and `python -m` imports `nbstripout.py` from the working directory first. npm-merge-driver's install sets `npx npm-merge-driver merge %A %O %B %P`, and npx looks in the worktree's `node_modules/.bin` first. With the hook and recursion settings below, `Dirty`'s `status` ran an `nbstripout.py` the worker committed once it touched a notebook, and `contains()`'s `merge-tree --write-tree` (`git.go:780`) ran its `node_modules/.bin/npm-merge-driver` once both sides had changed `package-lock.json`. A smudge filter of the same shape ran the worker's module when a review lane's `worktree add` checked out its head (R20). A `diff.<driver>.textconv` or `diff.external` would do the same for `git diff` (untested).

How the box handles the metadata:

- **Under bwrap**, bind the common `.git` read-only, then bind back writable only what a commit needs: `objects/`, `refs/heads/ak/`, `logs/refs/heads/ak/` and `worktrees/<lane>/`. Then bind `worktrees/<lane>/{commondir,gitdir,config.worktree}` and the worktree's `.git` file read-only again. That leaves `config`, `hooks/`, `modules/`, your checkout's `config.worktree`, `HEAD` and `index`, and your own branches read-only. A commit worked with the same paths writable in a Landlock box (R6). bwrap can't bind a path that doesn't exist, so the kernel creates `refs/heads/ak/`, `logs/refs/heads/ak/` and an empty `worktrees/<lane>/config.worktree` before launch. Evener binds config and hooks read-only the same way and pre-creates missing files so there's something to bind over ([residuals](https://github.com/prime-radiant-inc/evener/blob/main/docs/sandboxing.md#known-residuals)). Untested, since bwrap can't run here.
- **What the narrow grants break.** I tested these grants in a Landlock box (the [rejected fallback](#considered-and-rejected-a-landlock-fallback)). bwrap's binds make the same paths writable, so the results should carry over (untested under bwrap). Git printed `Unable to create '.../packed-refs.lock': Permission denied` during the commit (git 2.56.0). The commit landed, but a branch delete or `pack-refs` would fail. `git stash` failed (`refs/stash` sits in the common `refs/`), so did `git branch` outside `ak/`, and `git fetch` exited 0 but printed `cannot lock ref 'refs/remotes/origin/HEAD'` (R14), since `refs/remotes/` isn't granted either, so remote-tracking refs can't move. `git config` and `git remote add` failed with `could not lock config file .../.git/config: Permission denied`, and so did `git submodule update --init` when your checkout hadn't registered the submodule. When it had, the update worked and cloned into `worktrees/<lane>/modules/<name>`, which the box can write (R17). Agents reach for `stash` and `fetch` often, so the worker brief should say so. Per-directory ref grants don't work with the reftable ref backend, which keeps every ref in one store.
- **`pack-refs` outside the box.** The box grants `refs/heads/ak/` by path. `git pack-refs --all --prune` packs every loose ref and removes the directories it empties, `refs/heads/ak/` included. That's routine. Your own `git gc` runs it, and so does `git maintenance run --auto`, which a `commit` or `fetch` starts in the background. In my runs the auto run packed refs once the repo had 16 loose refs and no `packed-refs` file: 12 branches of yours, `main`, the lane's branch and two remote-tracking refs. With 15 it didn't. The kernel's own `fetch` started it, and so did your commits (R16). `-c maintenance.auto=false` on kernel calls stops the kernel's share but not yours. In a Landlock box, after `pack-refs` ran outside it, the box's next commit failed with `fatal: cannot lock ref 'HEAD'` and the branch stayed where it was. Recreating `refs/heads/ak/` didn't help the running box, since the new directory has a new inode, but a new box committed fine (R14). A bwrap bind would still point at the deleted directory too (untested). So a running worker can lose the ability to commit in an ordinary repo. A repo per lane closes this, since the box then owns its whole ref store. Without one, the kernel has to spot the failed commit, recreate the directories and relaunch the lane. A placeholder file such as `refs/heads/ak/.keep` keeps the directory through `pack-refs`, but `git fsck` then exits 8 with `badRefName` (R16), so it isn't a fix.
- **Shared objects.** The box leaves the repo's `objects/` writable, and git doesn't check a loose object's hash when it reads one. A worker can swap the content behind a blob on `main` and keep its name. Then `git show`, a checkout, or the next lane's `CreateWorktree` gets the worker's content, and only `git fsck` notices (R5). When you build that, or an unboxed lane's checks run it, it runs outside any box. A worker can also delete objects, `objects/pack/*` included, and lose every commit of yours that isn't pushed (untested). The fix is a repo per lane that borrows the main object store read-only (`git clone --shared`, which writes `objects/info/alternates`). The box then writes only its own objects and refs, and the kernel fetches the lane's branch back. A fetch checks what it receives: fetching from the tampered repo failed, while a local `git clone`, which hardlinks objects, copied the swapped blob (R8). git-clone(1) warns that a `--shared` clone breaks if the source prunes objects the clone still needs, so the kernel has to keep those reachable. Until then this is a residual.
- **Shared refs.** With all of `refs/` writable, a worker could move your own branches. For a local lane, `CheckLanded` trusts the local `refs/heads/<base>` before it fetches (`git.go:661`), so a worker that fast-forwards `<base>` to its own head gets its lane reported landed and cleaned up, and your base branch carries commits nobody reviewed. The narrower grants above leave only other lanes' `ak/` branches exposed, and a repo per lane closes that too. A moved `ak/` branch can't run code outside the box. The other lane's delivery reads its head afresh and runs checks and review again on any head they haven't passed (`Precheck`, `verify.go:300`), and since https://github.com/venkata91/agent-kernel/pull/94 `push` sends that checked head rather than the worktree's `HEAD` (`git.go:586`). So a moved branch still gets verified before it ships.
- **So the kernel checks too.** It already pins origin's URLs at submit and won't deliver if they moved (`OriginMoved`, `git.go:286`). That covers one key in `config`, not `core.hooksPath`, `core.fsmonitor` or a planted hook. The checks below cost little, work under every backend and protect `off` mode from a worker that does this by accident. Most are on main. https://github.com/venkata91/agent-kernel/pull/120 turned off hooks, recursion and auto maintenance, and https://github.com/venkata91/agent-kernel/pull/188 turned off filters and merge drivers. The three git-lfs rules below (the whole-value match, `PATH` and the `lfs.url` pin) and the pointer checks aren't built yet.
  - Every kernel `git` call passes `-c core.fsmonitor=false -c core.hooksPath=/dev/null -c maintenance.auto=false -c fetch.recurseSubmodules=false -c push.recurseSubmodules=no -c submodule.recurse=false`, plus `-c hook.<event>.enabled=false` for `reference-transaction`, `post-index-change`, `post-checkout`, `pre-push` and `pre-auto-gc`. That's `safeFlags` (`git.go:46`), which `gitEnvCtx` adds to every call. The fetch setting held even against `fetchRecurseSubmodules = true` in `.gitmodules` (R9). With `core.hooksPath=/dev/null`, `status`, `fetch`, `reset --hard` and `push` ran no hook from a relative `core.hooksPath` (R12). That setting doesn't reach hooks defined in config, and `hook.<event>.enabled=false` doesn't reach hook files, so it takes both. With only one, `push` still ran the other kind's `pre-push` hook, and with both it ran none (R15). The first four events are the ones the kernel's calls ran in R12 and R15. A call the kernel adds later, such as `commit`, may fire others, and those go on the list too. The event switches need git 2.55. Git 2.54.0 was the first release to run hooks defined in config (its release notes), and it has no `hook.<event>.enabled`. Under the ten settings the design had then, the kernel's `status`, `fetch`, `reset --hard` and `push` each ran the worker's script there (R19). So on 2.54, or a git whose version it can't read (`HooksOffByName`, `internal/gitenv/gitenv.go:64`), `configOff` (`git.go:95`) lists the hook names in config with `git config -z --get-regexp`, in the same directory with the same settings, and turns each one off with `hook.<name>.enabled=false`. Turning names off stopped all four calls on 2.54 and 2.56 (R19). It passes them through `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_<n>` and `GIT_CONFIG_VALUE_<n>`, not `-c`, since a name can hold `=` and `-c` splits at the first one. On 2.54, `-c 'hook.a=b.enabled=false'` set `hook.a` instead and the hook named `a=b` still ran, while the same key through `GIT_CONFIG_COUNT` stopped it (R23). `TestHooksOffByName` (`internal/devlane/submodule_test.go:139`) tests this. A git without config hooks ignores all of these, since git ignores `-c` keys it doesn't know. `maintenance.auto=false` keeps the kernel's `fetch` from starting the `pack-refs` above (R16), and from running a `pre-auto-gc` hook. Without it, a config `pre-auto-gc` hook ran in the kernel's `fetch` on 2.54 and 2.56, and with it nothing ran (R24). Either push setting alone stopped `push` from recursing under your `submodule.recurse = true` or `push.recurseSubmodules = on-demand`, since a `-c` value overrides `~/.gitconfig`, and the pair covers both (R13). `gitEnvCtx` isn't the only way the kernel reaches git: `LinkedWorktree` runs `git rev-parse` itself (`internal/adapter/term/term.go:219`), and `gh pr create` runs its own `git` in the worktree. Neither runs a hook or recurses today.
  - The same listing finds your filters and merge drivers, and `configOff` overrides each one through `GIT_CONFIG_COUNT` too, since a driver name can hold `=` as well (R23). For a filter, an empty `clean`, `smudge` and `process` with `required=false` make git pass content through untouched without running anything. `status` then ran nothing and exited 0, and a review lane's `worktree add` ran nothing and wrote the committed bytes (R20). For a merge driver, `git merge-file %A %O %B` runs git's own 3-way merge, and `merge-tree --write-tree` gave the same tree as with no driver (R20). `contains()` may then see a conflict in a lockfile that npm-merge-driver would have merged and say the lane hasn't landed, which errs on the safe side. #188 did this for https://github.com/venkata91/agent-kernel/issues/166, with `TestDriversRunNothing` (`internal/devlane/drivers_test.go:17`) as its test. Diff drivers stay on, since the kernel runs no `git diff`. Once it does, the listing needs `diff\..+\.(textconv|command)` and `diff\.external` too (untested).
  - git-lfs's own filter stays on. Overriding it too breaks LFS repos: a new lane got LFS pointers instead of files, `Dirty` read a file that was only touched as modified, and `ResetTo` wrote the pointer over the real file (R21). So `configOff` leaves a filter alone when every value it has starts with `git-lfs `, and `TestLFSFilterStays` (`drivers_test.go:92`) checks that a review lane gets its LFS files. R21 tested a stricter rule, which matches each whole value against what `git lfs install` writes: `git-lfs clean -- %f`, `git-lfs smudge -- %f` and `git-lfs filter-process`, or the `--skip` forms from `--skip-smudge`. Under it the lane got its files, `Dirty` stayed clean after a touch, `ResetTo` restored the file, and the worker's `nbstripout.py` still didn't run (R21). The prefix match also keeps a value like `git-lfs smudge -- %f | <another command>`, and that second command runs in the worktree like any other filter (untested). Two more rules keep git-lfs away from what the worker picks. Neither is on main, and [known gaps](known-gaps.md) lists both:
    - Git finds `git-lfs` through `PATH`, from the lane worktree. With `.` first in `PATH`, `Dirty` ran a `git-lfs` the worker had committed at the top of its worktree, and with only absolute entries it didn't (R21). So the kernel should drop relative and empty `PATH` entries for its `git` calls (`env`, `git.go:27`).
    - git-lfs reads the worktree's `.lfsconfig`, which the worker writes. It ignores the keys there that name a program. git-lfs 3.6.1 warned `These unsafe '.lfsconfig' keys were ignored` for `lfs.standalonetransferagent`, `lfs.customtransfer.<name>.path` and `remote.origin.lfspushurl`, and `git lfs help config` lists the keys it allows. But it follows `lfs.url` and `lfs.pushurl`. The kernel's `reset --hard` sent a batch request to the worker's server and asked your credential helper for that host. A review lane's `worktree add` and the kernel's own `git lfs push` asked for it too (R21, R22). That's a way out around proxy-only network, from outside the box, and a credential helper that answers for any host would hand your login to the worker's server (untested). Git config beats `.lfsconfig` (`git lfs help config`), so the kernel should pin both keys through `GIT_CONFIG_COUNT`. With `lfs.url` pinned, `reset --hard` never contacted the worker's server and asked the helper only about the pinned host. With both pinned, `git lfs push` uploaded to origin and nowhere else (R22). The value to pin is the endpoint git-lfs finds in your own checkout, which `git lfs env` prints (untested).
  - Through `gitCtx`, the hooks settings also reach `worktree add` in your checkout (`git.go:219`, `git.go:222`, `git.go:339`, `git.go:342`), so your `post-checkout` hooks don't run there. They mustn't. A review lane's `EnsureWorktree` checks out the worker's head (`StartAt: head` at `internal/supervisor/review.go:27`, then `git.go:342`), and under husky's relative `core.hooksPath` that `worktree add` ran `post-index-change` and `reference-transaction` hooks the worker had committed (R18). `git.go:219` and `git.go:339` check out an existing `ak/` branch, which the worker wrote too. Only `git.go:222`, a new lane from `origin/<base>`, checks out a tree the worker didn't write. The two tests that used a hook to make git fail now use a fake `git` on `PATH`. Hooks you rely on need a replacement too. git-lfs uploads a branch's LFS objects from its `pre-push` hook (`git lfs help pre-push`), so the kernel runs `git lfs push` itself before its own push (`pushLFS`, `git.go:602`). It won't push a commit that uses LFS when git-lfs is set up in config but isn't on its `PATH`. The repo's other hooks could run as checks in the box (untested).
  - Every `status` or `diff` on a lane worktree also passes `--ignore-submodules=dirty`, and today that's only `Dirty` (`git.go:534`). A `-c` setting can't do that part: a committed `.gitmodules` entry with `ignore = none` overrode `-c diff.ignoreSubmodules=all` (R9). With `=dirty`, git only compares the submodule's `HEAD` with the gitlink and never checks the submodule's files, so the planted code didn't run (R9). An uncommitted change inside a submodule then doesn't count as dirty, which is fine, since delivery ships commits. A submodule `HEAD` that moved past the gitlink still does, and `=all` would hide it. With an empty `~/.gitconfig`, `reset --hard`, `clean -ffd`, `push` and `worktree remove --force` ran nothing (R9). Your `~/.gitconfig` changes that for `push` (R13), but not for `reset --hard`: under `submodule.recurse = true` it still ran nothing, since the planted submodule isn't active without `submodule.<name>.url` in the repo's `config`, which the box can't write. #120 did this, with `TestPlantedSubmoduleRunsNothing` (`submodule_test.go:16`) as its test, and closed https://github.com/venkata91/agent-kernel/issues/100.
  - Before each `git` call on a lane worktree, the kernel checks that the worktree's `.git` file and `worktrees/<lane>/{commondir,gitdir}` still say what `CreateWorktree` wrote (`git.go:214`), and that `config.worktree` is missing or sets only sparse-checkout keys. If not, it refuses the lane. The `-c` settings don't cover `config.worktree`, since it can also set `core.hooksPath` or `core.sshCommand`. Setting `GIT_DIR`, `GIT_COMMON_DIR` and `GIT_WORK_TREE` on these calls instead would make git skip the pointer files, with no gap between check and use (untested). `config.worktree` still needs the check.

## The ak.db broker

`ak mcp` and `ak hook` run inside the worker's process tree and open `ak.db` themselves, guarded only by `AK_TOKEN`. In a box that hides `$AK_HOME` they can't work. Even without a box, any worker can open `ak.db` and write any lane's rows (README [Safety](../README.md#safety)).

So the supervisor serves a per-run endpoint, and `ak mcp` and `ak hook` become thin relays that send the token and the request. The supervisor maps the token to the lane and does the writes. `hook-errors.log` moves to the supervisor side too, since the run dir becomes read-only.

The transport is a Unix socket in the run dir. It's the only pathname socket we mean to expose, though any socket the masks miss stays reachable too. Abstract sockets are a separate problem (see [network](#network)).

## Per OS

### Linux: bubblewrap

`bwrap` (0.12.0 on this host) sets up mounts inside an unprivileged user namespace, so it needs a kernel and policy that allow both. The profile for a `workspace-write` lane, in the order bwrap applies it:

```
bwrap --unshare-user --unshare-pid --unshare-ipc --unshare-uts --unshare-cgroup-try
      --disable-userns --die-with-parent
      --unshare-net                                    # proxy-only, the default. Left out for network on
      --ro-bind / / --dev /dev --proc /proc --tmpfs /tmp --tmpfs /run/user/$UID
      --tmpfs /run/secrets                             # and every other secret dir outside $HOME that exists
      --tmpfs $HOME                                    # then grant back, read-only:
      --ro-bind $RUN/gitconfig $HOME/.gitconfig        # a filtered copy, then each toolchain under $HOME
      --tmpfs $AK_HOME
      --bind    $AK_HOME/worktrees/$LANE  $AK_HOME/worktrees/$LANE   # --ro-bind for the reviewer
      --ro-bind $RUN $RUN
      --bind    $AK_HOME/agents/$LANE     $AK_HOME/agents/$LANE
      --ro-bind $COMMON $COMMON                        # then bind back what a commit needs:
      --bind    $COMMON/objects $COMMON/objects
      --bind    $COMMON/refs/heads/ak $COMMON/refs/heads/ak
      --bind    $COMMON/logs/refs/heads/ak $COMMON/logs/refs/heads/ak
      --bind    $COMMON/worktrees/$LANE $COMMON/worktrees/$LANE
      --ro-bind $COMMON/worktrees/$LANE/commondir ...  --ro-bind .../gitdir ...  --ro-bind .../config.worktree ...
      --ro-bind $AK_HOME/worktrees/$LANE/.git $AK_HOME/worktrees/$LANE/.git
      --ro-bind /dev/null /run/docker.sock ...         # each daemon socket that exists
      --clearenv --setenv PATH ... --setenv HOME $HOME --setenv CLAUDE_CONFIG_DIR $AK_HOME/agents/$LANE
      --chdir $AK_HOME/worktrees/$LANE
      -- bash $RUN/launch.sh
```

`$RUN` is the run dir, `$AK_HOME/runs/$LANE/$INC`, and `$COMMON` is the repo's common `.git`. When the repo lives under `$HOME`, that bind brings back only its `.git`, not your checkout.

Things to get right:

- **A private `/proc` in a new PID namespace.** It hides other processes' environments, roots and command lines. Today the prompt goes to Claude Code as an argument (`claude.go:175`), so any process that can read `/proc/<pid>/cmdline` can read every worker's prompt (experiment L10).
- **`--disable-userns`.** The bwrap manual adds it so the box can't rearrange its filesystem namespace, and it cuts the kernel attack surface a nested user namespace opens. It isn't what keeps the masks in place: mounts a less privileged namespace inherits are locked and can't be unmounted (mount_namespaces(7)).
- **Paths outside `$HOME`.** `--ro-bind / /` shows everything that isn't masked. That means `/run/secrets` (`/var/run` links to `/run` here), `$XDG_RUNTIME_DIR` and the configured tmux or hc socket dir. As far as I know `--tmpfs` fails on a path that doesn't exist under `--ro-bind / /` (untested), so the profile builder masks only dirs that exist, as it does for daemon sockets.
- **`.gitconfig`.** It can hold credentials (`http.extraHeader`, a token inside a `url.*.insteadOf`), and git also reads `~/.config/git/config`. So the launch writes a filtered copy into the run dir with only safe keys like `user.name` and `user.email`.
- **Abstract sockets.** With the network on, the box shares the host's (see [network](#network)). Add `LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET` inside the box where the kernel has ABI 6.
- **Caches.** `bwrap` 0.11 and later can serve a shared cache as a private overlay (`--overlay-src` and `--tmp-overlay`), so reads hit the real cache and writes stay private. Otherwise give each run its own `GOCACHE`, `npm_config_cache` and so on. `TMPDIR` has to be writable, or `go build` can't even make its work dir.
- **The terminal.** `--new-session` stops a `TIOCSTI` keystroke injection into the pane but detaches the controlling terminal, which may break resizing in Claude Code's interface. Kernels from 6.2 have `dev.tty.legacy_tiocsti`, which is 0 here and blocks `TIOCSTI` anyway. So require `legacy_tiocsti=0` or test the interface under `--new-session`. Unverified.
- **Stopping the lane.** The pane's PID becomes `bwrap`'s. `Exit` sends SIGHUP and then SIGTERM and SIGKILL to the process group (`internal/adapter/term/term.go:84`), and `--die-with-parent` plus the PID namespace take everything inside down with it. Whether SIGHUP reaches Claude Code in time for it to save its session needs a live test.

None of this ran here. `bwrap` can't mount on this host (experiments N1, N2, N4 and N5), so the profile above comes from the bwrap manual and evener's design, not from a test.

### macOS: Seatbelt (unverified)

`ak` builds for macOS (`GOOS=darwin go build ./cmd/ak` exits 0). The backend is Seatbelt, through `/usr/bin/sandbox-exec` with a generated profile. Apple marks `sandbox-exec` deprecated. As far as I know, Bazel's macOS sandbox and Claude Code's sandbox runtime still use it, but I haven't checked. Evener hard-codes the path so `PATH` can't swap it.

A profile would allow by default, deny `file-write*` except the worktree, the git dirs, the lane's config dir and a private temp dir, deny `file-read*` under `$HOME` except granted paths, and deny `network-outbound` to Unix sockets outside granted paths. All of it is unverified:

- Paths must be canonical: `/tmp` is `/private/tmp`, `/var` is `/private/var`, and `TMPDIR` lives under `/var/folders`. Evener resolves symlinks and firmlinks for every rule.
- There are no namespaces. SBPL has `signal` and `process-info*` operations that can be limited to the sandbox's own processes, which should stop `kill` of outside processes and reads of their environments. That's from memory and needs testing.
- Claude Code keeps its stored OAuth login in the Keychain (unverified). The box doesn't need it, since the login proxy runs outside the box, so the profile can block the Keychain. Under the env-var fallback the login comes by environment, as on Linux.
- When rules overlap, the last match wins (also from memory). Test that before trusting a profile.

### Windows: out of scope

Linux and macOS come first. `ak` doesn't build for Windows: `GOOS=windows go build ./cmd/ak` fails with `internal/proc/proc.go:62:17: undefined: syscall.Kill`, and the session backends are tmux and hc. So `ak` doesn't run natively on Windows at all. WSL2 may work through the Linux path (untested). Two of its defaults would need care: Windows drives automount under `/mnt` and stay readable under `--ro-bind / /`, and interop may let a process in the box start a Windows `.exe` outside it (documented WSL behavior, untested).

## Considered and rejected: a Landlock fallback

Containers often block mounts, and this one does. It runs under the `cri-containerd.apparmor.d` AppArmor profile, and `bwrap` can't mount here (I'm guessing that profile is why, but couldn't read it to check). So I tried a fallback that needs no mounts: a small helper inside `ak` that unshares user and PID namespaces, applies a Landlock ruleset (ABI 3, Linux 6.2 or later), sets `no_new_privs` and a seccomp filter that blocks new Unix sockets, datagram `socketpair()`s, io_uring and i386 and x32 calls, and then execs the agent. It worked here. Credential dirs and `ak.db` couldn't be read, writes outside the worktree failed, outside processes' environments were denied, and the box had no way left to a host Unix socket (experiments L1 to L10, R1, R2 and R11).

The captain decided against it (2026-11-30). The reasons it doesn't fit:

- **It refuses proxy-only.** Without a way to make Unix sockets, its broker would run over loopback TCP, which a box in its own network namespace can't reach. Proxy-only is the default.
- **It shows file existence and process command lines.** Landlock doesn't control `stat`, so `test -e ~/.ssh` still succeeds. And without mounts `/proc` can't be remounted, so other processes' command lines stay readable, prompts included (L10).
- **It needs the loopback broker.** That's a second transport for `ak.db` that only this backend would use, open to any local process that has the run token.

It had other limits too. Landlock has no read-only hole inside a writable tree, so `commondir`, `gitdir`, `config.worktree` and the worktree's `.git` file stayed writable, and the seccomp rules covered x86_64 only. Whether Claude Code runs under the filter was never tested. The launcher and its results stay in [sandbox experiments](sandbox-experiments.md), and several [git metadata](#git-metadata) findings came from it.

## Evener, for comparison

[Evener](https://github.com/prime-radiant-inc/evener) has the most complete design I found ([sandboxing](https://github.com/prime-radiant-inc/evener/blob/main/docs/sandboxing.md), [security](https://github.com/prime-radiant-inc/evener/blob/main/docs/security.md)). I read its docs and didn't run its code. What we take from it:

- the modes, `off`, `read-only` and `workspace-write`
- failing closed, with a real user namespace probe
- the credential and socket denylist
- read-only git config and hooks with writable objects and refs. We narrow the refs further, to the `ak/` branches.
- an environment floor. Evener drops `SSH_AUTH_SOCK`, `DOCKER_HOST`, `AWS_*`, `GOOGLE_*` and names containing `KEY`, `SECRET` or `TOKEN`. We start from empty and add back the pass list without its login and cloud variables. `AWS_*` and the Google variables (`env.go:19`) come in only when you opt into a Bedrock or Vertex login by environment (see [what has to be hidden](#what-has-to-be-hidden)).
- a private `/tmp` on Linux, since `bwrap` can't block a connect to a visible socket
- private cache overlays

What we do differently:

- **The box holds the agent.** Evener confines tools and keeps its daemon, and so its model connection, outside. Claude Code's file tools run in-process and we can't confine them separately, so all of Claude Code goes in. That's why network "off" becomes "proxy only" here.
- **Its state dir stays readable.** Evener masks its config root but not its state root (`${XDG_STATE_HOME:-~/.local/state}/evener`, holding OAuth records, the hub token and secrets in `run/`) in `read-only` and `workspace-write`. Its security doc says so. Our state dir is `$AK_HOME`, and it holds `ak.db`, other lanes' worktrees and run dirs, and `repos.json`, the file that decides which commands checks run ([checks and review](checks-and-review.md)). Leaving it readable would undo most of the box, and leaving it writable would let a worker approve its own work. So `$AK_HOME` is masked whole, and the lane gets its own pieces back.
- **`$HOME` is an allowlist.** Evener's denylist didn't cover two credential dirs on this host (`~/.config/gh-oss`, `~/.azure`).
- **Its residuals apply to us too:** a hardlink already in the worktree that points at a secret outside it stays readable, files `bwrap` pins into existence stay on disk, and the daemon socket list is never complete.

## Plan

Each phase ships on its own and leaves `off` working as it does today. Until phase 5, `off` stays the default.

1. **Groundwork, no sandbox yet.**
   - Done on main: every kernel `git` call turns off hooks, recursion and auto maintenance, with hooks defined in config turned off by name on 2.54 (https://github.com/venkata91/agent-kernel/pull/120). Filters and merge drivers are overridden except git-lfs's (#188). `Dirty` passes `--ignore-submodules=dirty`, the kernel runs `git lfs push` itself, and `push` sends the head that was checked (https://github.com/venkata91/agent-kernel/pull/94).
   - The `ak.db` broker. `ak mcp` and `ak hook` relay to the supervisor, and nothing worker-side opens `ak.db`.
   - The git-lfs rules: drop relative and empty `PATH` entries from kernel `git` calls, pin `lfs.url` and `lfs.pushurl` to the endpoint `git lfs env` prints in your checkout, and match the git-lfs exemption on the whole values `git lfs install` writes. The tests plant a worker's `git-lfs` and `.lfsconfig`, as R21 and R22 did.
   - The kernel checks a worktree's `.git` file, `commondir`, `gitdir` and `config.worktree` before its own `git` calls.
   - An adapter interface for config dirs, login variables and the login proxy.
2. **Linux bwrap, network on.**
   - `AK_SANDBOX` with `off`, `read-only` and `workspace-write`, and the reviewer always `read-only`. `AK_SANDBOX_NET` defaults to `on` until phase 4, since proxy-only isn't built yet.
   - The login proxy outside the box. The supervisor starts it and checks it's up before each launch, and `launch.sh` points Claude Code at it. It forwards only the model API's endpoints, and a test checks that it refuses the rest. Env-var login stays as the fallback.
   - Checks in the lane's box.
   - The empty-environment launch. Under the login proxy it passes the proxy's address and key and drops the pass list's login and cloud variables. The Bedrock and Vertex variables come in only when you opt into that login by environment. A test checks that a worker sees no `AWS_*` or Google variable unless you did.
   - Per-lane config dirs and the fail-closed probe, with `ak doctor` and `check_setup` reporting the backend.
   - The `$HOME` allowlist with the default grants, the hint that names a hidden path, and the setup probe, none of which ever covers a path on the credential list ([allowlist](#home-is-an-allowlist)).
   - Masks for secrets and sockets outside `$HOME`, the opt-in per path for cloud login files, the filtered `.gitconfig`, a read-only common `.git` with only what a commit needs bound writable, and Landlock's abstract socket scope where the kernel has ABI 6.
   - A repo per lane that borrows the main object store. If that waits, shared `objects/` gets written up as a residual, and the kernel recovers from `pack-refs` removing `refs/heads/ak/` by recreating it and relaunching the lane, since auto maintenance does that in ordinary use.
   - Unit tests for the profile builder (its argument list), and live tests that skip when the probe fails, as they would on this host.
   - Update the README's Safety section and [known gaps](known-gaps.md).
3. **macOS Seatbelt.** Needs a Mac to build and test on.
4. **Proxy-only network.** Each box gets its own network namespace and one way out: a bridge to the login proxy, or under the env-var fallback a per-lane egress proxy outside the box that allows only the model API, bridged in over the broker's channel. On macOS, the profile allows outbound traffic only to the proxy's port (unverified). Checks and builds fetch dependencies through the per-repo registry allowlist, with the per-repo opt-out to network on (see [dependencies](#dependencies)).
5. **Strict by default.** On each OS, once its backend and proxy-only network are both in, an unset `AK_SANDBOX` means `workspace-write` with proxy-only network. Where no backend works, lanes refuse until you set `AK_SANDBOX=off`. On Linux that includes a host like this one, where `bwrap` can't mount. Update the README's Safety section to match.

## Open questions

None are left open. Decided by the captain, 2026-11-30:

- Workers log in through a local proxy outside the box, with env-var login as the fallback (see [one login](#one-model-login-one-github-account)).
- Once [phase 5](#plan) lands on your OS, the default is `workspace-write` with proxy-only network, and network on is the opt-in (see [modes](#modes) and [network](#network)). A host where no backend works refuses to launch lanes until you set `AK_SANDBOX=off`.
- Bedrock and Vertex credential files (`~/.aws`, gcloud's) are hidden by default, with an explicit opt-in per path (see [agent login](#agent-login-and-config-dirs)).
- On Linux the backend is `bwrap`, with no Landlock fallback. When `bwrap` can't run, a non-off mode refuses to launch and says to set `AK_SANDBOX=off` (see [considered and rejected](#considered-and-rejected-a-landlock-fallback)).
- `$HOME` is an allowlist, with three proposals to make setup easier (see [allowlist](#home-is-an-allowlist)).
- Checks and builds fetch dependencies through a per-repo registry allowlist on an egress proxy outside the box, empty by default. A repo can opt out to network on (see [dependencies](#dependencies)).
- Windows is out of scope.
