# Sandboxing workers, checks and the reviewer

This is a design, not a feature. Nothing here is built yet, and the README's [Safety](../README.md#safety) section still holds: workers run as you with every credential you have. Part of #10.

Experiment IDs like N1, L6 and R3 refer to [sandbox experiments](sandbox-experiments.md), which has the commands and results.

The recommendation, in short:

- **Linux:** bubblewrap (`bwrap`) as the main backend. Where `bwrap` can't mount, as on the host this was written on, fall back to Landlock plus user and PID namespaces plus a seccomp filter that blocks new Unix sockets. If neither works, a requested mode refuses to launch.
- **macOS:** Seatbelt through `/usr/bin/sandbox-exec`. Unverified, since there was no Mac to test on.
- **Windows:** `ak` doesn't build for Windows today, so the answer is WSL2, which takes the Linux path. Native AppContainer or restricted-token designs are sketched below and unverified.
- The whole agent process goes in the box, Claude Code included. That's the big difference from evener, which keeps its model client outside the box.
- Two changes come first, with or without a sandbox: worker-side `ak` must stop opening `ak.db`, and the kernel's own `git` calls must stop trusting git metadata a worker could have rewritten or planted.

## What runs where today

Every lane runs the same way. These are the places a sandbox has to wrap or guard.

| Process | Launched from | Environment | Touches |
|---|---|---|---|
| Worker (Claude Code) | `launch` in `internal/supervisor/runs.go:472` calls `Prepare` (`internal/adapter/claude/claude.go:234`) and `Launch` (`claude.go:272`), which starts `bash <run>/launch.sh` in a tmux or hc session (`internal/session/session.go:65`) | The session server's environment, minus what `launch.sh` unsets, plus the login read from the `env.pipe` FIFO (`claude.go:203`) | Its worktree, `~/.claude`, `~/.claude.json`, the network, and anything else you can reach |
| `ak mcp` | Claude Code starts it from `mcp.json` (`claude.go:179`) | `AK_HOME`, `AK_LANE`, `AK_TOKEN` | Opens `ak.db` directly (`cmd/ak/main.go:1147`) |
| `ak hook` | Claude Code runs it from `settings.json` (`claude.go:160`) | The worker's | Opens `ak.db` (`main.go:1221`) and appends `hook-errors.log` in the run dir (`main.go:1228`) |
| Reviewer | `startReview` (`internal/supervisor/review.go:21`) makes lane `<lane>-r<round>` with its own worktree (`review.go:25`) and launches it the same way | Same as a worker | Same as a worker, plus `approve` and `request_changes` (`internal/worker/mcp.go:97`) |
| Checks | `runChecks` (`internal/supervisor/verify.go:531`) calls `RunLaneChecks` (`internal/devlane/checks.go:471`), which resets and cleans the worktree and runs each command with `/bin/sh -c` (`checks.go:379`) | The supervisor's own environment plus `CI=true NO_COLOR=1 GIT_TERMINAL_PROMPT=0` (`checks.go:383`) | Everything the supervisor can, and the commands come from the repo the worker just edited |
| Kernel `git` and `gh` | `gitCtx` (`internal/devlane/git.go:36`), `push` (`git.go:327`), `CreatePR` (`internal/devlane/forge.go:82`, called from `deliver.go:140`) | The supervisor's | The worktree's `.git`, the remote, the `gh` login |

Where state lives:

- `$AK_HOME` defaults to `~/.agent-kernel` (`main.go:184`). It holds `ak.db`, `repos.json` (`checks.go:44`), every lane's worktree at `worktrees/<lane>` (`internal/supervisor/captain.go:544`) and every run dir at `runs/<lane>/<inc>` (`RunDir`, `runs.go:60`).
- The run dir holds `launch.sh`, `prompt.md`, `mcp.json`, `settings.json`, `env.pipe` while launching, and `checks.pid` while checks run (`checks.go:331`).
- `Trust` writes a workspace trust entry for each worktree into `~/.claude.json` or `$CLAUDE_CONFIG_DIR/.claude.json` (`internal/adapter/claude/trust.go:30`, `trust.go:48`).

## Threat model

We want to stop a worker, its checks or the reviewer from doing damage outside the lane when they run something careless or prompt-injected. Concretely:

- reading credentials (SSH keys, the `gh` login, cloud and registry tokens, other lanes' logins)
- writing outside the lane's worktree, including other lanes' worktrees, `ak.db`, `repos.json` and run dirs
- getting the kernel to run code outside the box, through git config, hooks, a planted submodule, `checks.pid` or the session server
- reaching credentials and services outside `$HOME`: workload identity tokens under `/var/run/secrets`, `$XDG_RUNTIME_DIR`, services on host loopback and cloud metadata endpoints
- the reviewer reading the first worker's session, which [known gaps](known-gaps.md) lists today

We don't try to stop:

- the worker sending code it can read to the model. That's the job.
- the worker using its own model login. It needs it to work, so the box can't hide it.
- bugs in the kernel, in Claude Code or in the OS sandbox itself
- other processes running as you outside the box, or you

## What has to stay reachable

The issue lists worktree, git push, gh, model API and the MCP socket. The code narrows that. The kernel pushes and opens the PR itself (`deliver.go:140`, `git.go:327`) and the brief tells workers not to (`internal/devlane/brief.go:61`). So a sandboxed worker needs no push access, no `gh` login, no SSH keys and no SSH agent.

What a worker does need:

- **Its worktree**, read-write for a worker and read-only for the reviewer.
- **Enough git metadata to commit:** `objects/`, `refs/`, `logs/` and its own `worktrees/<lane>/` entry in the repo's common `.git`. Not `config`, `hooks/` or the pointer files (see [git metadata](#git-metadata)).
- **Its run dir, read-only:** `launch.sh`, `prompt.md`, `mcp.json`, `settings.json` and the `env.pipe` FIFO. A read-only FIFO still delivers the login (experiment L2).
- **The model API**, which means the network, or a loopback proxy such as maigent (see [worker login](worker-login.md#launchers-such-as-maigent-claude)).
- **A way into kernel state** for `ak mcp` and `ak hook`. Today that's `ak.db` itself, which has to change (see [the broker](#the-akdb-broker)).
- **Its agent config dir**, read-write, for transcripts and settings (see [login dirs](#agent-login-and-config-dirs)).
- **Binaries, toolchains and caches.** The `ak` binary (`AK_BIN`), the agent binary `AK_CLAUDE` resolves to, `/usr`, and the Go or Node install, all read-only. Build caches writable, but private to the run.

## What has to be hidden

- **Credentials in `$HOME`.** On this host that's `~/.ssh`, `~/.config/gh`, `~/.config/gh-oss`, `~/.git-credentials`, `~/.npmrc`, `~/.kube`, `~/.azure`, `~/.claude` and `~/.claude.json`. Evener's list adds `~/.aws`, `~/.config/gcloud`, `~/.netrc`, `~/.gnupg` and `~/.docker/config.json`. Note `gh-oss`: it's on nobody's list, and that's why I'd hide all of `$HOME` and grant back what's needed rather than keep a denylist.
- **Credentials outside `$HOME`.** On this host `AZURE_FEDERATED_TOKEN_FILE` points at `/var/run/secrets/azure/tokens/azure-identity-token`, which you can read (I only checked that). That variable and the other `AZURE_*` ones reach the worker too when the session server has them, since `launch.sh` unsets fixed lists and passes the rest through (`claude.go:213`). The bwrap profile below starts from `--ro-bind / /`, so every such path has to be masked by name: `/var/run/secrets` and `/run/secrets`, `$XDG_RUNTIME_DIR`, and whatever else the host keeps outside `$HOME`.
- **Sockets.** The tmux server socket takes commands, so a worker that reaches it can run anything outside the box (experiment L6). It lives in `$TMUX_TMPDIR`, or `/tmp/tmux-<uid>/` when that's unset. The same goes for the hc socket (`AK_HC_SOCKET`, else `$XDG_RUNTIME_DIR/herdr-core/`, else `~/.local/state/herdr-core/`, `internal/session/hc.go:156`), `SSH_AUTH_SOCK` (here it's under `/tmp`), `/run/user/<uid>` and the docker, podman, containerd and dbus sockets. The profile masks the sockets actually configured, not a fixed list. Abstract sockets have no path to mask (see [network](#network)).
- **All of `$AK_HOME`** except the lane's worktree and run dir. That covers `ak.db`, `repos.json`, the supervisor's logs, and other lanes' worktrees and run dirs. A writable `checks.pid` would let a worker pick a process group for the supervisor to kill (`checks.go:335`, called at startup from `internal/supervisor/supervisor.go:212`).
- **Other processes.** The supervisor and the session server hold your login in their environment ([worker login](worker-login.md)). Without a PID namespace, `/proc/<pid>/environ` and `/proc/<pid>/root` read straight past any mount mask, and `kill` reaches the supervisor (experiments L4 and L5).
- **Other lanes' transcripts** in `~/.claude/projects/`.
- **Every environment variable not on an allowlist.** Before it reads the FIFO, `launch.sh` unsets the pass list, the parent Claude Code session's variables, tmux and hc variables, and git's repo variables (`claude.go:213`). Anything else in the session server's environment, like `GH_TOKEN` or `SSH_AUTH_SOCK`, reaches the worker today. A sandboxed launch starts from an empty environment and adds the pass list back.

## Modes

Three modes, picked with one setting (say `AK_SANDBOX`):

- **`off`**: today's behavior, and the default until the backend has had real use.
- **`read-only`**: nothing writable except the lane's agent config dir, a private `/tmp` and private caches. The reviewer always runs this way when sandboxing is on, whatever the lane's mode. It doesn't need to write. The kernel runs checks itself, before the review when the lane has any (`internal/supervisor/verify.go:299`), and the reviewer reports through MCP.
- **`workspace-write`**: the worktree and the git metadata a commit needs are writable. Everything else is read-only or hidden.

Checks run inside the lane's box in `workspace-write`, with the sandbox's environment plus `CI=true` and friends, not the supervisor's environment. They're code the worker wrote, so they get the worker's limits. A bonus: when the box has its own PID namespace, killing it kills everything the checks started, even a daemon that called `setsid`.

Under bwrap, reads outside `$HOME` and `$AK_HOME` stay open in both modes (system dirs, `/opt`), and inside `$HOME` only granted paths are visible. Evener calls a mode like that `restricted` and keeps it separate. I'd make it the only behavior for `$HOME`. It also matches the Landlock fallback, where every readable path is a grant.

## Failing closed

A non-off mode either runs fully or the lane doesn't launch. No silent downgrade, which is evener's rule too ([fail-closed floor](https://github.com/prime-radiant-inc/evener/blob/main/docs/sandboxing.md#the-fail-closed-floor)).

- **Probe the real thing.** At start the supervisor runs the backend it will use with a trivial command (`bwrap <profile> -- /bin/true`, or the Landlock helper with `/bin/true`). Checking sysctls isn't enough. This host allows user namespaces (`max_user_namespaces` is 1547587 and `unshare -U true` exits 0) but `bwrap` still fails with `Failed to make / slave: Permission denied`.
- **Refuse, then say why.** If the probe fails, no lane launches. `check_setup`, `ak doctor` and `needs_attention` show the backend's error.
- **Fail at launch too.** The launch path checks again. If the Landlock helper can't apply a rule or the seccomp filter, it exits non-zero before it ever execs the agent, and the lane fails with `sandbox: <why>`. A `--resume` relaunch follows the same rule. It never comes back unconfined.
- **Backend choice.** `auto` tries `bwrap`, then the Landlock stack. Naming a backend uses only that one. Whether `auto` may pick Landlock is an [open question](#open-questions).
- **Windows** (native) and any host with no backend refuse every mode but `off`.

## Network

Evener can turn the network off for tools because its model client runs outside the box. Ours runs inside, so "off" can't mean off. The options:

1. **On** (default, like evener). Filesystem limits are the only guarantee, and the worker can send anything it can read to anyone. With `$HOME` and `$AK_HOME` masked, that's the worktree, its own login and whatever outside `$HOME` isn't masked. It also shares the host's network namespace, so it reaches every service on host loopback (this host has seven listeners on 127.0.0.1 and one on 0.0.0.0), cloud metadata endpoints such as 169.254.169.254 (not probed), and, under bwrap, the host's abstract Unix sockets (below).
2. **Proxy only.** Run the box in its own network namespace and hand it one way out: a socket to an egress proxy the supervisor runs outside the box, which allows only the model API's host (or the local maigent proxy). We already pass the proxy variables Claude Code reads (`internal/adapter/claude/env.go:27`). This is roughly what Claude Code's own sandbox runtime does for its Bash tool (unverified). A network namespace also cuts off host loopback (experiment L7), so a loopback model proxy needs the same bridge.
3. **Landlock TCP rules** (ABI 4, Linux 6.7, unverified here since this host has ABI 3) filter by port, not host. That's too coarse to help.

Checks are the awkward part. Go, npm and pip fetch dependencies during tests. I'd give checks the lane's network setting and let the open question below decide the default.

Unix sockets with a path ignore network namespaces. In experiment L6, `tmux ls` through the tmux socket still worked inside `unshare -n`. So hiding those is a filesystem job (private `/tmp`) or a seccomp job, never a network one.

Abstract Unix sockets are the opposite. Their names start with a NUL byte, they have no path to mask, and they belong to the network namespace (network_namespaces(7)). A bwrap box with the network on reached a host abstract listener, and a new network namespace got `Connection refused` (R4). X11 and some D-Bus buses listen there on a desktop. This host has none. seccomp can't help, because it can't read the address behind `connect()`'s pointer. The Landlock fallback is covered, since its filter blocks every new Unix socket. Under bwrap, the launch can add Landlock's `LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET` (ABI 6, Linux 6.12) where the kernel has it (unverified, since this host has ABI 3). On older kernels it's a residual of network on.

## Agent login and config dirs

Claude Code keeps its state in `~/.claude.json` and `~/.claude/`, both relocated by `CLAUDE_CONFIG_DIR` (`trust.go:30`). It writes there constantly: transcripts under `projects/`, settings and its startup counters. Each sandboxed lane gets its own config dir, say `$AK_HOME/agents/<lane>`, writable by that lane only.

- **The trust entry and the API key answer.** `Trust` writes into the lane's own `.claude.json` instead of yours. The `customApiKeyResponses` answer the login check needs ([worker login](worker-login.md#when-a-worker-cant-log-in)) is copied in as that one key, not the whole file.
- **Login.** The login has to arrive by environment through the FIFO, which already works: `ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`, or the Bedrock and Vertex variables. A login that lives only in Claude Code's stored credentials under `~/.claude` (or the macOS Keychain) doesn't carry over to a fresh config dir. That's an [open question](#open-questions).
- **`CLAUDE_CONFIG_DIR` is on the pass list** (`env.go:25`), so a user's own value would arrive through the FIFO. A sandboxed `launch.sh` sets the lane's value after it sources the pipe.
- **The login checks run in the box.** The supervisor runs `claude auth status` with a worker's environment (`checkLogin` in `internal/supervisor/login.go:35` calls `CheckLogin`, `internal/adapter/claude/login.go:73`), and `check_setup` and `ak doctor` can send a one-line prompt (`ProbeLogin`, `login.go:224`). Run outside the box with your config dir, either would pass for a lane that can't log in inside.
- **Cloud file logins.** Bedrock and Vertex can log in from `~/.aws` or gcloud's files, which the box hides. Same open question.
- **Resume.** `--resume` needs the transcript in the same config dir, and a per-lane dir keeps it there across incarnations.
- **Reviewer independence.** The reviewer's config dir has no copy of the worker's transcript, which closes the gap in [known gaps](known-gaps.md).
- **Launchers.** `AK_CLAUDE=maigent-claude` starts the local proxy if it isn't up. Inside a box, a proxy it starts would die with the box or fail to bind. The supervisor should make sure the proxy is up and let the box only exec Claude Code. Unverified.
- **Other agents.** Antigravity (#66) and evener as a worker (#67) keep their logins elsewhere. Each adapter should declare its config dir and login variables, and the sandbox should take that list from the adapter.

Claude Code has its own sandbox setting for its Bash tool. I'd treat it as a bonus, not a replacement. As far as I know it doesn't confine the in-process file tools or MCP servers, and it only exists for one agent (unverified).

## Git metadata

The kernel runs `git` on a worktree after the worker has had it: `Dirty` (`git.go:283`), `reset --hard` and `clean -ffd` before checks (`checks.go:494`), `push` with its pre-push hook (`git.go:321`), and `gh pr create`. If the worker can write the common `config`, `hooks/`, the worktree's `.git` file, or `worktrees/<lane>/commondir` or `gitdir`, it can make those calls run its code outside the box (`core.fsmonitor`, `core.hooksPath`, `core.sshCommand`, a planted hook) or point them at another repo.

- **Under bwrap**, bind the common `.git` writable and put read-only binds over `config`, `hooks/`, `worktrees/<lane>/{commondir,gitdir,config.worktree}` and the worktree's `.git` file. Evener does the same, and pre-creates missing files so there's something to bind over ([residuals](https://github.com/prime-radiant-inc/evener/blob/main/docs/sandboxing.md#known-residuals)).
- **Under Landlock**, rules only add access. There's no read-only hole inside a writable tree. Granting `objects/`, `refs/`, `logs/` and `worktrees/<lane>/` instead of the whole `.git` keeps `config` and `hooks/` read-only, and a commit still works (experiment L9). But `commondir` and the worktree's `.git` file stay writable, and git printed `Unable to create '.../packed-refs.lock': Permission denied` during that commit (git 2.56.0). The commit landed, but a branch delete or `pack-refs` would fail.
- **Shared refs stay a residual.** Lanes on one repo share `objects/`, `refs/` and `packed-refs`, so a boxed worker can still move another lane's `ak/` branch. It can't run code outside the box that way. The other lane's delivery reads its head afresh and runs checks and review again on any head they haven't passed (`deliver.go:209`, `verify.go:299`), so a moved branch still gets verified before it ships.
- **So the kernel checks too.** It already pins origin's URLs at submit and won't deliver if they moved (`OriginMoved`, `internal/devlane/git.go:176`). That covers one key in `config`, not `core.hooksPath`, `core.fsmonitor` or a planted hook. Before each `git` call on a lane worktree, also check that the worktree's `.git` file and `worktrees/<lane>/{commondir,gitdir}` still say what `CreateWorktree` wrote (`git.go:104`), and refuse the lane if not. This costs little, works under every backend, and protects `off` mode from a worker that rewrites them by accident.

## The ak.db broker

`ak mcp` and `ak hook` run inside the worker's process tree and open `ak.db` themselves, guarded only by `AK_TOKEN`. In a box that hides `$AK_HOME` they can't work. Even without a box, any worker can open `ak.db` and write any lane's rows (README [Safety](../README.md#safety)).

So the supervisor serves a per-run endpoint, and `ak mcp` and `ak hook` become thin relays that send the token and the request. The supervisor maps the token to the lane and does the writes. `hook-errors.log` moves to the supervisor side too, since the run dir becomes read-only.

The transport depends on the backend:

- **Under bwrap**, a Unix socket in the run dir. Everything else is masked, so this is the only socket the worker can see.
- **Under the Landlock fallback**, the seccomp filter blocks new Unix sockets (that's what keeps the tmux socket out of reach), so use loopback TCP authenticated with the run token. That only works with the network on, so the fallback refuses proxy-only mode at first.

## Per OS

### Linux: bubblewrap

`bwrap` (0.12.0 on this host) sets up mounts inside an unprivileged user namespace, so it needs a kernel and policy that allow both. The profile for a `workspace-write` lane, in the order bwrap applies it:

```
bwrap --unshare-user --unshare-pid --unshare-ipc --unshare-uts --unshare-cgroup-try
      --disable-userns --die-with-parent
      [--unshare-net]                                  # proxy-only mode
      --ro-bind / / --dev /dev --proc /proc --tmpfs /tmp --tmpfs /run/user/$UID
      --tmpfs $HOME                                    # then grant back, read-only:
      --ro-bind $HOME/.gitconfig $HOME/.gitconfig      # and each toolchain under $HOME
      --tmpfs $AK_HOME
      --bind    $AK_HOME/worktrees/$LANE  $AK_HOME/worktrees/$LANE   # --ro-bind for the reviewer
      --ro-bind $AK_HOME/runs/$LANE/$INC  $AK_HOME/runs/$LANE/$INC
      --bind    $AK_HOME/agents/$LANE     $AK_HOME/agents/$LANE
      --bind    $COMMON $COMMON
      --ro-bind $COMMON/config $COMMON/config --ro-bind $COMMON/hooks $COMMON/hooks
      --ro-bind $COMMON/worktrees $COMMON/worktrees
      --bind    $COMMON/worktrees/$LANE $COMMON/worktrees/$LANE
      --ro-bind $COMMON/worktrees/$LANE/commondir ...  --ro-bind .../gitdir ...
      --ro-bind $AK_HOME/worktrees/$LANE/.git $AK_HOME/worktrees/$LANE/.git
      --ro-bind /dev/null /run/docker.sock ...         # each daemon socket that exists
      --clearenv --setenv PATH ... --setenv HOME $HOME --setenv CLAUDE_CONFIG_DIR $AK_HOME/agents/$LANE
      --chdir $AK_HOME/worktrees/$LANE
      -- bash $AK_HOME/runs/$LANE/$INC/launch.sh
```

`$COMMON` is the repo's common `.git`. When the repo lives under `$HOME`, that bind brings back only its `.git`, not your checkout.

Things to get right:

- **A private `/proc` in a new PID namespace.** It hides other processes' environments, roots and command lines. Today the prompt goes to Claude Code as an argument (`claude.go:223`), so any process that can read `/proc/<pid>/cmdline` can read every worker's prompt (experiment L10).
- **`--disable-userns`.** Without it, a nested user namespace could unmount the masks.
- **Caches.** `bwrap` 0.11 and later can serve a shared cache as a private overlay (`--overlay-src` and `--tmp-overlay`), so reads hit the real cache and writes stay private. Otherwise give each run its own `GOCACHE`, `npm_config_cache` and so on. `TMPDIR` has to be writable, or `go build` can't even make its work dir.
- **The terminal.** `--new-session` stops a `TIOCSTI` keystroke injection into the pane but detaches the controlling terminal, which may break resizing in Claude Code's interface. Kernels from 6.2 have `dev.tty.legacy_tiocsti`, which is 0 here and blocks `TIOCSTI` anyway. So require `legacy_tiocsti=0` or test the interface under `--new-session`. Unverified.
- **Stopping the lane.** The pane's PID becomes `bwrap`'s. `Exit` sends SIGHUP and then SIGTERM and SIGKILL to the process group (`claude.go:320`), and `--die-with-parent` plus the PID namespace take everything inside down with it. Whether SIGHUP reaches Claude Code in time for it to save its session needs a live test.

None of this ran here. `bwrap` can't mount on this host (experiments N1, N2, N4 and N5), so the profile above comes from the bwrap manual and evener's design, not from a test.

### Linux fallback: Landlock, namespaces and seccomp

Containers often block mounts. This one runs under the `cri-containerd.apparmor.d` AppArmor profile. I'm guessing it's that profile that blocks the mounts, but I couldn't read it to check. In a container like this, a small helper (an `ak sandbox-exec` subcommand, no new dependency) can still build a box:

1. `unshare` user and PID namespaces (and network for proxy-only mode). These work here without mounts.
2. Apply a Landlock ruleset (ABI 3 here, Linux 6.2 or later): read and execute on system dirs, toolchains and the run dir, full access to the worktree and the git dirs from [git metadata](#git-metadata), nothing anywhere else.
3. Set `no_new_privs` and a seccomp filter that fails `socket(AF_UNIX, ...)` with `EACCES`. `socketpair()` and inherited sockets still work.
4. Exec the agent.

What it gives, all tested here (experiments L1 to L10):

- Credential dirs and `ak.db` can't be listed or read. Writes outside the worktree fail, including `$HOME` and `/tmp`.
- `/proc/<pid>/environ` and `/proc/<pid>/root` of outside processes are denied, because Landlock also limits ptrace-style access.
- In a PID namespace, `kill` can't find outside processes.
- With the seccomp filter, the tmux socket and any other Unix socket are unreachable, while `git commit` and HTTPS to github.com still work.

What it doesn't give:

- **Existence.** `test -e ~/.ssh` still succeeds. Landlock doesn't control `stat`.
- **Command lines.** `/proc` can't be remounted, so other processes' command lines stay readable, prompts included (L10).
- **Read-only holes** in writable trees (see [git metadata](#git-metadata)).
- **On ABI 3**, no network control (that's ABI 4) and no scoping of `kill` (ABI 6). The namespaces cover both.
- **Reads are an allowlist.** Every toolchain under `$HOME` needs a grant.

Whether Claude Code itself runs under the seccomp filter is untested. I didn't run it here because a nested agent session is out of scope for this experiment.

### macOS: Seatbelt (unverified)

`ak` builds for macOS (`GOOS=darwin go build ./cmd/ak` exits 0). The backend is Seatbelt, through `/usr/bin/sandbox-exec` with a generated profile. Apple marks `sandbox-exec` deprecated. As far as I know, Bazel's macOS sandbox and Claude Code's sandbox runtime still use it, but I haven't checked. Evener hard-codes the path so `PATH` can't swap it.

A profile would allow by default, deny `file-write*` except the worktree, the git dirs, the lane's config dir and a private temp dir, deny `file-read*` under `$HOME` except granted paths, and deny `network-outbound` to Unix sockets outside granted paths. All of it is unverified:

- Paths must be canonical: `/tmp` is `/private/tmp`, and `TMPDIR` lives under `/var/folders`. Evener resolves symlinks and firmlinks for every rule.
- There are no namespaces, so whether Seatbelt can stop `kill` of outside processes and reads of their environments needs testing.
- Claude Code keeps its OAuth login in the Keychain (unverified). If the profile blocks Keychain access, the login has to come by environment, same as the Linux question.
- How rules take precedence when they overlap needs testing too, before trusting a profile.

### Windows (unverified)

`ak` doesn't build for Windows. `GOOS=windows go build ./cmd/ak` fails with `internal/proc/proc.go:61:17: undefined: syscall.Kill`, and the session backends are tmux and hc. So today the only way is WSL2, which takes the Linux path. Whether WSL2's kernel has Landlock turned on is unverified.

If `ak` ever runs natively, the options are:

- **AppContainer:** a process that can only open files ACL'd to its container SID, with network through capabilities and loopback blocked unless exempted. That's the closest match to a box, but it needs ACLs on the worktree and toolchains, and agent CLIs may not cope with it.
- **A restricted token at low integrity:** blocks writes to normal files but not reads, so it can't hide credentials on its own.
- **Job Objects:** kill the whole process tree and cap resources, with no file isolation. They're useful with either of the above, not alone.

Until then, native Windows refuses every mode but `off`.

## Evener, for comparison

[Evener](https://github.com/prime-radiant-inc/evener) has the most complete design I found ([sandboxing](https://github.com/prime-radiant-inc/evener/blob/main/docs/sandboxing.md), [security](https://github.com/prime-radiant-inc/evener/blob/main/docs/security.md)). I read its docs and didn't run its code. What we take from it:

- the modes, `off`, `read-only` and `workspace-write`
- failing closed, with a real user namespace probe
- the credential and socket denylist
- read-only git config and hooks with writable objects and refs
- an environment floor. Evener drops `SSH_AUTH_SOCK`, `DOCKER_HOST`, `AWS_*`, `GOOGLE_*` and names containing `KEY`, `SECRET` or `TOKEN`. We start from empty and add only the pass list, which keeps `AWS_*` and the Google variables for Bedrock and Vertex logins (`env.go:19`).
- a private `/tmp` on Linux, since `bwrap` can't block a connect to a visible socket
- private cache overlays

What we do differently:

- **The box holds the agent.** Evener confines tools and keeps its daemon, and so its model connection, outside. Claude Code's file tools run in-process and we can't confine them separately, so all of Claude Code goes in. That's why network "off" becomes "proxy only" here.
- **Its state dir stays readable.** Evener masks its config root but not its state root (`${XDG_STATE_HOME:-~/.local/state}/evener`, holding OAuth records, the hub token and secrets in `run/`) in `read-only` and `workspace-write`. Its security doc says so. Our state dir is `$AK_HOME`, and it holds `ak.db`, other lanes' worktrees and run dirs, and `repos.json`, the file that decides which commands checks run ([checks and review](checks-and-review.md)). Leaving it readable would undo most of the box, and leaving it writable would let a worker approve its own work. So `$AK_HOME` is masked whole, and the lane gets its own pieces back.
- **`$HOME` is an allowlist.** Evener's denylist didn't cover two credential dirs on this host (`~/.config/gh-oss`, `~/.azure`).
- **Its residuals apply to us too:** a hardlink already in the worktree that points at a secret outside it stays readable, files `bwrap` pins into existence stay on disk, and the daemon socket list is never complete.

## Experiments on this host

Run on 2026-11-29 in a Debian 13 container on Linux 6.6.150.1-1.azl3, as an unprivileged user. Fake repos, worktrees, `$AK_HOME` and SSH keys were built in a scratch dir. Real credential paths were only tested for existence or whether they open, never read.

### Host and namespaces

```
$ bwrap --version; uname -r; git --version
bubblewrap 0.12.0
6.6.150.1-1.azl3
git version 2.56.0
$ cat /proc/sys/user/max_user_namespaces /proc/sys/dev/tty/legacy_tiocsti /proc/sys/kernel/yama/ptrace_scope
1547587
0
1
$ ls /proc/sys/kernel/unprivileged_userns_clone /proc/sys/kernel/apparmor_restrict_unprivileged_userns
(neither exists)
$ cat /proc/self/attr/apparmor/current
cri-containerd.apparmor.d (enforce)
```

| # | Command | Result |
|---|---|---|
| N1 | `bwrap --ro-bind / / --unshare-all --die-with-parent -- /bin/true` | `bwrap: Failed to make / slave: Permission denied`, exit 1 |
| N2 | `bwrap --unshare-user --dev-bind / / /bin/true` | same, exit 1 |
| N3 | `unshare -U true` | exit 0 |
| N4 | `unshare -Urm true` | `cannot change root filesystem propagation: Permission denied`, exit 1 |
| N5 | `unshare -Urm --propagation unchanged mount -t tmpfs none $D` | `mount: ... none already mounted or mount point busy`, exit 32 |
| N6 | `unshare -Urn sh -c 'cat /proc/net/dev \| tail -n +3 \| cut -d: -f1'` | `lo`, exit 0 |
| N7 | `unshare -Urpf sh -c 'echo pid $$'` | `pid 1`, exit 0 |
| N8 | `python3 -I -c 'import ctypes; print("abi", ctypes.CDLL(None).syscall(444, None, 0, 1))'` | `abi 3` |

So user, network and PID namespaces work, mounts don't, and `bwrap` is out. Landlock is there.

### Landlock

`ll` below is `python3 -I landlock-run.py`, the launcher at the end of this section. `--ro` grants read and execute, `--rw` grants everything (all 15 ABI 3 rights), `--dev` grants file read and write without creating files. `--no-unix` adds the seccomp filter. Everything else is denied. The workspace-write grants were:

```
WW="--ro /usr --ro /etc --ro /bin --ro /lib --ro /lib64 --ro /sbin --ro /proc --dev /dev
    --ro $HOMEOK --ro $RUN --rw $WT --rw $REPO/.git"
ENVW="env -i PATH=/usr/bin:/bin HOME=$HOMEOK"
```

`$WT` is a linked worktree of `$REPO` at `$AKH/worktrees/l1`, `$RUN` is `$AKH/runs/l1/1`, and `$FAKEHOME/.ssh/id_test` is a fake key outside every grant.

| # | Inside `$ENVW ll $WW -- ...` | Result |
|---|---|---|
| L1 | write a file in `$WT`, `git add`, `git commit` | ok, and the commit is on `ak/l1` outside the box |
| L1 | write `$HOME/x`, write `/tmp/akexp-ll-probe` | `Permission denied` |
| L1 | `ls` and `cat` the fake `.ssh`, `cat $AKH/ak.db` | denied |
| L1 | `test -e $FAKEHOME/.ssh/id_test` | true: existence shows |
| L1 | read `$RUN/prompt.md`, append to it | read ok, append denied |
| L1 | append to `$REPO/.git/config` | allowed, since all of `.git` was granted (see L9) |
| L2 | `. $RUN/env.pipe` while the host writes `export AK_EXP_LOGIN=from-fifo` to it | `AK_EXP_LOGIN=from-fifo` |
| L3 | `ls ~/.ssh`, `ls ~/.config/gh`, `ls ~/.claude`, open `~/.git-credentials` (real paths) | all denied, `test -e` true for each dir |
| L4 | `cat /proc/<host pid>/environ`, `cat /proc/<host pid>/root/<fake key>` | both denied |
| L5 | `kill -0 <host pid>` | allowed |
| L5 | same, under `unshare -Urpf` | `no such process` |
| L6 | `socat - UNIX-CONNECT:<host socket>` | `reached-host-socket` |
| L6 | `tmux -S /tmp/tmux-1000/akexp-ll ls`, also under `unshare -Urn` | lists the host session both times |
| L6 | the same two with `ll --no-unix` | `socket(1, 1, 0): Permission denied` and `error connecting to /tmp/tmux-1000/akexp-ll (Permission denied)` |
| L6 | `git commit` and `curl https://github.com/` with `ll --no-unix` | commit ok, HTTP 200 |
| L7 | `curl https://github.com/`, `socat - TCP:127.0.0.1:47392` (host listener) | HTTP 200, `reached-host-loopback` |
| L7 | same, under `unshare -Urn` | `Could not resolve host`, `Network is unreachable` |
| L8 | `go build` with `GOCACHE` on the shared cache granted read-only, `TMPDIR` writable | built and ran |
| L8 | `go build` with a per-run `GOCACHE` | built and ran |
| L9 | grants `--ro $REPO/.git --rw .git/objects --rw .git/refs --rw .git/logs --rw .git/worktrees/l1`, then `git commit` | committed, after `error: Unable to create '.../.git/packed-refs.lock': Permission denied` |
| L9 | append to `.git/config`, create `.git/hooks/pre-push` | both denied |
| L9 | append to `.git/worktrees/l1/commondir`, write `gitdir: /elsewhere` to `$WT/.git.probe` (a stand-in for the worktree's `.git` file, which sits in the same writable dir) | both allowed |
| L10 | read `/proc/<host pid>/cmdline`, with and without `unshare -Urpf` | readable both times |

L8 only covers a one-file module with no dependencies. Before the first L8 run I hadn't set `TMPDIR`, and both builds failed with `go: creating work dir: mkdir /tmp/go-build...: permission denied`.

<details>
<summary>landlock-run.py</summary>

```python
#!/usr/bin/env python3
# usage: landlock-run.py [--no-unix] [--ro PATH]... [--rw PATH]... [--dev PATH]... -- CMD ARGS...
# --no-unix adds a seccomp filter that fails socket(AF_UNIX, ...) with EACCES
# (x86_64 only); socketpair() and inherited sockets keep working.
import ctypes, os, sys

libc = ctypes.CDLL(None, use_errno=True)
SYS_CREATE, SYS_ADD_RULE, SYS_RESTRICT = 444, 445, 446
PR_SET_NO_NEW_PRIVS = 38
RULE_PATH_BENEATH = 1

EXECUTE, WRITE_FILE, READ_FILE, READ_DIR = 1 << 0, 1 << 1, 1 << 2, 1 << 3
ALL_V3 = (1 << 15) - 1  # every fs right through ABI 3 (TRUNCATE is bit 14)
RO = EXECUTE | READ_FILE | READ_DIR
DEV = READ_FILE | WRITE_FILE | READ_DIR | (1 << 14)
FILE_RIGHTS = EXECUTE | WRITE_FILE | READ_FILE | (1 << 14)


class PathBeneath(ctypes.Structure):
    _pack_ = 1
    _fields_ = [("allowed_access", ctypes.c_uint64), ("parent_fd", ctypes.c_int32)]


def die(msg):
    print("landlock-run: " + msg + ": " + os.strerror(ctypes.get_errno()), file=sys.stderr)
    sys.exit(111)


class SockFilter(ctypes.Structure):
    _fields_ = [("code", ctypes.c_uint16), ("jt", ctypes.c_uint8), ("jf", ctypes.c_uint8), ("k", ctypes.c_uint32)]


class SockFprog(ctypes.Structure):
    _fields_ = [("len", ctypes.c_uint16), ("filter", ctypes.POINTER(SockFilter))]


def deny_unix_sockets():
    LD, JEQ, RET = 0x20, 0x15, 0x06
    ALLOW, EACCES = 0x7FFF0000, 0x00050000 | 13
    prog = [
        (LD, 0, 0, 4), (JEQ, 1, 0, 0xC000003E), (RET, 0, 0, ALLOW),
        (LD, 0, 0, 0), (JEQ, 0, 3, 41),
        (LD, 0, 0, 16), (JEQ, 0, 1, 1),
        (RET, 0, 0, EACCES), (RET, 0, 0, ALLOW),
    ]
    arr = (SockFilter * len(prog))(*[SockFilter(c, t, f, k) for c, t, f, k in prog])
    fprog = SockFprog(len(prog), arr)
    if libc.prctl(22, 2, ctypes.byref(fprog), 0, 0) != 0:  # PR_SET_SECCOMP, SECCOMP_MODE_FILTER
        die("seccomp")


def main():
    args = sys.argv[1:]
    no_unix = False
    if args and args[0] == "--no-unix":
        no_unix, args = True, args[1:]
    rules = []
    while args and args[0] != "--":
        flag, path = args[0], args[1]
        args = args[2:]
        rules.append(({"--ro": RO, "--rw": ALL_V3, "--dev": DEV}[flag], path))
    cmd = args[1:]

    abi = libc.syscall(SYS_CREATE, None, 0, 1)
    if abi < 3:
        die("landlock ABI %d < 3" % abi)
    handled = ctypes.c_uint64(ALL_V3)
    rs = libc.syscall(SYS_CREATE, ctypes.byref(handled), 8, 0)
    if rs < 0:
        die("create_ruleset")
    for access, path in rules:
        fd = os.open(path, os.O_PATH | os.O_CLOEXEC)
        if not os.path.isdir(path):
            access &= FILE_RIGHTS
        attr = PathBeneath(access, fd)
        if libc.syscall(SYS_ADD_RULE, rs, RULE_PATH_BENEATH, ctypes.byref(attr), 0) != 0:
            die("add_rule " + path)
        os.close(fd)
    if libc.prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0:
        die("no_new_privs")
    if libc.syscall(SYS_RESTRICT, rs, 0) != 0:
        die("restrict_self")
    if no_unix:
        deny_unix_sockets()
    os.execvp(cmd[0], cmd)


main()
```

</details>

## Plan

Each phase ships on its own and leaves `off` working as it does today.

1. **Groundwork, no sandbox yet.**
   - The `ak.db` broker. `ak mcp` and `ak hook` relay to the supervisor, and nothing worker-side opens `ak.db`.
   - The kernel checks a worktree's `.git` file, `commondir` and `gitdir` before its own `git` calls.
   - An adapter interface for config dirs and login variables.
2. **Linux bwrap, network on.**
   - `AK_SANDBOX` with `off`, `read-only` and `workspace-write`, and the reviewer always `read-only`.
   - Checks in the lane's box.
   - Per-lane config dirs, the empty-environment launch and the fail-closed probe, with `ak doctor` and `check_setup` reporting the backend.
   - Unit tests for the profile builder (its argument list), and live tests that skip when the probe fails, as they would on this host.
   - Update the README's Safety section and [known gaps](known-gaps.md).
3. **The Landlock fallback.** The `ak sandbox-exec` helper and the loopback broker transport. It's a Go version of the launcher above. Run Claude Code under it for real before turning it on.
4. **Proxy-only network.** A per-lane egress proxy outside the box that allows only the model API, bridged in over the broker's channel.
5. **macOS Seatbelt.** Needs a Mac to build and test on.
6. **Windows.** Document WSL2. Native support waits for `ak` itself to run there.

## Open questions

These need the captain's call:

1. **Default.** Once phase 2 lands, should `AK_SANDBOX` default to `off`, or to `workspace-write` when the probe passes? I'd keep `off` until it has had real use, then switch.
2. **Fallback.** Should `auto` fall back to Landlock when `bwrap` can't run? It's weaker: file existence and other processes' command lines show, and it needs the loopback broker. I'd say yes, with the backend shown in `ak status`.
3. **`$HOME`.** Allowlist (hide everything, grant back toolchains and `.gitconfig`) or evener's denylist? The allowlist is safer and may break tools installed under `$HOME` until they're granted. I'd take the allowlist plus an `AK_SANDBOX_READ` setting for extra paths.
4. **Login.** In a box, require the login by environment (`CLAUDE_CODE_OAUTH_TOKEN` from `claude setup-token`, an API key, or cloud variables)? Or bind the stored login read-only into each lane's config dir? I'd require the environment. It works the same on Linux and macOS (where the stored login is in the Keychain), and a read-only copy of a stored OAuth login probably can't refresh itself when its token expires (unverified).
5. **Cloud files.** Bedrock and Vertex logins from `~/.aws` or gcloud files: hidden by default, with an opt-in per path?
6. **Network.** On by default as in evener, with proxy-only as an opt-in? And do checks get the network?
7. **Native Windows.** Out of scope, with WSL2 as the answer?
