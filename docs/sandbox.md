# Sandboxing workers, checks and the reviewer

This is a design, not a feature. Nothing here is built yet, and the README's [Safety](../README.md#safety) section still holds: workers run as you with every credential you have. Part of #10.

Experiment IDs like N1, L6 and R3 refer to [sandbox experiments](sandbox-experiments.md), which has the commands and results.

The recommendation, in short:

- **Linux:** bubblewrap (`bwrap`) as the main backend. Where `bwrap` can't mount, as on the host this was written on, fall back to Landlock plus user and PID namespaces plus a seccomp filter that keeps the box off the host's Unix sockets. If neither works, a requested mode refuses to launch.
- **macOS:** Seatbelt through `/usr/bin/sandbox-exec`. Unverified, since there was no Mac to test on.
- **Windows:** `ak` doesn't build for Windows today, so the answer is WSL2, which takes the Linux path. Native AppContainer or restricted-token designs are sketched below and unverified.
- The whole agent process goes in the box, Claude Code included. That's the big difference from evener, which keeps its model client outside the box.
- Two changes come first, with or without a sandbox: worker-side `ak` must stop opening `ak.db`, and the kernel's own `git` calls must stop trusting git metadata a worker could have rewritten or planted.

## What runs where today

Every lane runs the same way. These are the places a sandbox has to wrap or guard.

| Process | Launched from | Environment | Touches |
|---|---|---|---|
| Worker (Claude Code) | `launch` in `internal/supervisor/runs.go:498` calls `Prepare` (`internal/adapter/claude/claude.go:176`) and `Launch` (`claude.go:200`), which starts `bash <run>/launch.sh` in a tmux or hc session (`internal/adapter/term/term.go:141`, `internal/session/session.go:65`) | The session server's environment, minus what `launch.sh` unsets, plus the login read from the `env.pipe` FIFO (`term.go:144`) | Its worktree, `~/.claude`, `~/.claude.json`, the network, and anything else you can reach |
| `ak mcp` | Claude Code starts it from `mcp.json` (`claude.go:141`) | `AK_HOME`, `AK_LANE`, `AK_TOKEN` | Opens `ak.db` directly (`cmd/ak/main.go:1166`) |
| `ak hook` | Claude Code runs it from `settings.json` (`claude.go:122`) | The worker's | Opens `ak.db` (`main.go:1239`) and appends `hook-errors.log` in the run dir (`main.go:1246`) |
| Reviewer | `startReview` (`internal/supervisor/review.go:22`) makes lane `<lane>-r<round>` with its own worktree (`review.go:26`) and launches it the same way | Same as a worker | Same as a worker, plus `approve` and `request_changes` (`internal/worker/mcp.go:93`, `mcp.go:97`) |
| Checks | `runChecks` (`internal/supervisor/verify.go:532`) calls `RunLaneChecks` (`internal/devlane/checks.go:471`), which resets and cleans the worktree and runs each command with `/bin/sh -c` (`checks.go:379`) | The supervisor's own environment plus `CI=true NO_COLOR=1 GIT_TERMINAL_PROMPT=0` (`checks.go:383`) | Everything the supervisor can, and the commands come from the repo the worker just edited |
| Kernel `git` and `gh` | `gitCtx` (`internal/devlane/git.go:36`), `push` (`git.go:382`), `CreatePR` (`internal/devlane/forge.go:91`, called from `deliver.go:147`) | The supervisor's | The worktree's `.git`, the remote, the `gh` login |

Where state lives:

- `$AK_HOME` defaults to `~/.agent-kernel` (`main.go:192`). It holds `ak.db`, `repos.json` (`checks.go:44`), every lane's worktree at `worktrees/<lane>` (`internal/supervisor/captain.go:584`) and every run dir at `runs/<lane>/<inc>` (`RunDir`, `runs.go:61`).
- The run dir holds `launch.sh`, `prompt.md`, `mcp.json`, `settings.json`, `env.pipe` while launching, and `checks.pid` while checks run (`checks.go:331`).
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
- the worker using its own model login. It needs it to work, so the box can't hide it.
- bugs in the kernel, in Claude Code or in the OS sandbox itself
- other processes running as you outside the box, or you

## What has to stay reachable

The issue lists worktree, git push, gh, model API and the MCP socket. The code narrows that. The kernel pushes and opens the PR itself (`deliver.go:147`, `git.go:382`) and the brief tells workers not to (`internal/devlane/brief.go:61`). So a sandboxed worker needs no push access, no `gh` login, no SSH keys and no SSH agent.

What a worker does need:

- **Its worktree**, read-write for a worker and read-only for the reviewer.
- **Enough git metadata to commit:** `objects/`, the `ak/` branches and their logs, and its own `worktrees/<lane>/` entry in the repo's common `.git`. Not `config`, `hooks/`, your branches or the pointer files (see [git metadata](#git-metadata)).
- **Its run dir, read-only:** `launch.sh`, `prompt.md`, `mcp.json`, `settings.json` and the `env.pipe` FIFO. A read-only FIFO still delivers the login (experiment L2).
- **The model API**, which means the network, or a loopback proxy such as maigent (see [worker login](worker-login.md#launchers-such-as-maigent-claude)).
- **A way into kernel state** for `ak mcp` and `ak hook`. Today that's `ak.db` itself, which has to change (see [the broker](#the-akdb-broker)).
- **Its agent config dir**, read-write, for transcripts and settings (see [login dirs](#agent-login-and-config-dirs)).
- **Binaries, toolchains and caches.** The `ak` binary (`AK_BIN`), the agent binary `AK_CLAUDE` resolves to, `/usr`, and the Go or Node install, all read-only. Build caches writable, but private to the run.

## What has to be hidden

- **Credentials in `$HOME`.** On this host that's `~/.ssh`, `~/.config/gh`, `~/.config/gh-oss`, `~/.git-credentials`, `~/.npmrc`, `~/.kube`, `~/.azure`, `~/.claude` and `~/.claude.json`. Evener's list adds `~/.aws`, `~/.config/gcloud`, `~/.netrc`, `~/.gnupg` and `~/.docker/config.json`. Note `gh-oss`: it's on nobody's list, and that's why I'd hide all of `$HOME` and grant back what's needed rather than keep a denylist.
- **Credentials outside `$HOME`.** On this host `AZURE_FEDERATED_TOKEN_FILE` points at `/var/run/secrets/azure/tokens/azure-identity-token`, which you can read (I only checked that). That variable and the other `AZURE_*` ones reach the worker too when the session server has them, since `launch.sh` unsets fixed lists and passes the rest through (`claude.go:148`). The bwrap profile below starts from `--ro-bind / /`, so every such path has to be masked by name: `/var/run/secrets` and `/run/secrets`, `$XDG_RUNTIME_DIR`, and whatever else the host keeps outside `$HOME`.
- **Sockets.** The tmux server socket takes commands, so a worker that reaches it can run anything outside the box (experiment L6). It lives in `$TMUX_TMPDIR`, or `/tmp/tmux-<uid>/` when that's unset. The same goes for the hc socket (`AK_HC_SOCKET`, else `$XDG_RUNTIME_DIR/herdr-core/`, else `~/.local/state/herdr-core/`, `internal/session/hc.go:156`), `SSH_AUTH_SOCK` (here it's under `/tmp`), `/run/user/<uid>` and the docker, podman, containerd and dbus sockets. The profile masks the sockets actually configured, not a fixed list. Abstract sockets have no path to mask (see [network](#network)).
- **All of `$AK_HOME`** except the lane's worktree and run dir. That covers `ak.db`, `repos.json`, the supervisor's logs, and other lanes' worktrees and run dirs. A writable `checks.pid` would let a worker pick a process group for the supervisor to kill (`checks.go:335`, called at startup from `internal/supervisor/supervisor.go:237`).
- **Other processes.** The supervisor and the session server hold your login in their environment ([worker login](worker-login.md)). Without a PID namespace, `/proc/<pid>/environ` and `/proc/<pid>/root` read straight past any mount mask, and `kill` reaches the supervisor (experiments L4 and L5).
- **Other lanes' transcripts** in `~/.claude/projects/`.
- **Every environment variable not on an allowlist.** Before it reads the FIFO, `launch.sh` unsets the pass list, the parent Claude Code session's variables, tmux and hc variables, and git's repo variables (`claude.go:148`, `internal/adapter/term/env.go:31`). Anything else in the session server's environment, like `GH_TOKEN` or `SSH_AUTH_SOCK`, reaches the worker today. A sandboxed launch starts from an empty environment and adds the pass list back.

## Modes

Three modes, picked with one setting (say `AK_SANDBOX`):

- **`off`**: today's behavior, and the default until the backend has had real use.
- **`read-only`**: nothing writable except the lane's agent config dir, a private `/tmp` and private caches. The reviewer always runs this way when sandboxing is on, whatever the lane's mode. It doesn't need to write. The kernel runs checks itself, before the review when the lane has any (`internal/supervisor/verify.go:300`), and the reviewer reports through MCP.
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
2. **Proxy only.** Run the box in its own network namespace and hand it one way out: a socket to an egress proxy the supervisor runs outside the box, which allows only the model API's host (or the local maigent proxy). We already pass the proxy variables Claude Code reads (`internal/adapter/claude/env.go:20`). This is roughly what Claude Code's own sandbox runtime does for its Bash tool (unverified). A network namespace also cuts off host loopback (experiment L7), so a loopback model proxy needs the same bridge.
3. **Landlock TCP rules** (ABI 4, Linux 6.7, unverified here since this host has ABI 3) filter by port, not host. That's too coarse to help.

Checks are the awkward part. Go, npm and pip fetch dependencies during tests. I'd give checks the lane's network setting and let the open question below decide the default.

Unix sockets with a path ignore network namespaces. In experiment L6, `tmux ls` through the tmux socket still worked inside `unshare -n`. So hiding those is a filesystem job (private `/tmp`) or a seccomp job, never a network one.

Abstract Unix sockets are the opposite. Their names start with a NUL byte, they have no path to mask, and they belong to the network namespace (network_namespaces(7)). A bwrap box with the network on reached a host abstract listener, and a new network namespace got `Connection refused` (R4). X11 and some D-Bus buses listen there on a desktop. This host has none. seccomp can't help, because it can't read the address behind `connect()`'s pointer. The Landlock fallback is covered: its filter refuses `socket(AF_UNIX, ...)` and every `socketpair()` except stream and seqpacket ones, which come connected to each other and can't reach anything else (R11). Under bwrap, the launch can add Landlock's `LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET` (ABI 6, Linux 6.12) where the kernel has it (unverified, since this host has ABI 3). On older kernels it's a residual of network on.

## Agent login and config dirs

Claude Code keeps its state in `~/.claude.json` and `~/.claude/`, both relocated by `CLAUDE_CONFIG_DIR` (`trust.go:24`). It writes there constantly: transcripts under `projects/`, settings and its startup counters. Each sandboxed lane gets its own config dir, say `$AK_HOME/agents/<lane>`, writable by that lane only.

- **The trust entry and the API key answer.** `Trust` writes into the lane's own `.claude.json` instead of yours. The `customApiKeyResponses` answer the login check needs ([worker login](worker-login.md#when-a-worker-cant-log-in)) is copied in as that one key, not the whole file.
- **Login.** The login has to arrive by environment through the FIFO, which already works: `ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`, or the Bedrock and Vertex variables. A login that lives only in Claude Code's stored credentials under `~/.claude` (or the macOS Keychain) doesn't carry over to a fresh config dir. That's an [open question](#open-questions).
- **`CLAUDE_CONFIG_DIR` is on the pass list** (`env.go:18`), so a user's own value would arrive through the FIFO. A sandboxed `launch.sh` sets the lane's value after it sources the pipe.
- **The login checks run in the box.** The supervisor runs `claude auth status` with a worker's environment (`checkLogin` in `internal/supervisor/login.go:35` calls `CheckLogin`, `internal/adapter/claude/login.go:107`), and `check_setup` and `ak doctor` can send a one-line prompt (`ProbeLogin`, `login.go:290`). Run outside the box with your config dir, either would pass for a lane that can't log in inside.
- **Cloud file logins.** Bedrock and Vertex can log in from `~/.aws` or gcloud's files, which the box hides. Same open question.
- **Resume.** `--resume` needs the transcript in the same config dir, and a per-lane dir keeps it there across incarnations.
- **Reviewer independence.** The reviewer's config dir has no copy of the worker's transcript, which closes the gap in [known gaps](known-gaps.md).
- **Launchers.** `AK_CLAUDE=maigent-claude` starts the local proxy if it isn't up. Inside a box, a proxy it starts would die with the box or fail to bind. The supervisor should make sure the proxy is up and let the box only exec Claude Code. Unverified.
- **Other agents.** Antigravity (#66) and evener as a worker (#67) keep their logins elsewhere. Each adapter should declare its config dir and login variables, and the sandbox should take that list from the adapter.

Claude Code has its own sandbox setting for its Bash tool. I'd treat it as a bonus, not a replacement. As far as I know it doesn't confine the in-process file tools or MCP servers, and it only exists for one agent (unverified).

## Git metadata

The kernel runs `git` on a worktree after the worker has had it. `Dirty` (`git.go:329`) runs `git status` from `Precheck` (`deliver.go:238`), `Changes` (`deliver.go:274`), `CheckLanded` (`git.go:414`) and `ResetTo` (`checks.go:489`), which then runs `reset --hard` and `clean -ffd` before checks (`checks.go:494`). `Precheck` and `CheckLanded` also fetch from origin in the worktree (`deliver.go:253`, `git.go:429`, `git.go:442`). Delivery runs `push` with its pre-push hook (`git.go:382`) and `gh pr create`. A worker can make those calls run its code outside the box, or point them at another repo, in seven ways:

- **The common `.git`.** In `config` or `hooks/`, that's `core.fsmonitor`, `core.hooksPath`, `core.sshCommand` or a planted hook. Other files there run code too. Once `extensions.worktreeConfig` is on, your checkout's own `config.worktree` takes the same keys, and the kernel's `CreateWorktree` runs `worktree add` in your checkout (`git.go:112`), which ran the `post-checkout` hook from a `core.hooksPath` set there. A submodule's `modules/<name>/config` runs the next time you run `git status` in your checkout (R10).
- **The pointer files:** the worktree's `.git` file, or `worktrees/<lane>/commondir` or `gitdir`, rewritten to point at a repo the worker made.
- **`worktrees/<lane>/config.worktree`.** Git reads it once `extensions.worktreeConfig` is on, and `git sparse-checkout init` in your checkout turns that on (experiment R7). It can set the same keys as `config`.
- **A planted submodule.** Writing only inside its worktree, the worker makes a repo at `sub` (or elsewhere in the worktree, with `sub/.git` pointing at it) and commits a gitlink at `sub`. The kernel's `git status` recurses into `sub` and runs that repo's `core.fsmonitor`, its `post-index-change` hook and any clean filter its own `info/attributes` names, and so does `git diff` (R3, R9). A `fetch` recurses into `sub` once origin's base gains a commit that changes the gitlink, as it does when the lane's own PR merges, and runs the repo's `core.sshCommand` (R9). With `submodule.recurse = true` or `push.recurseSubmodules = on-demand` in your `~/.gitconfig`, the kernel's `push` to a URL ran that `core.sshCommand` too, even without a `.gitmodules` (R13). Git checks whether the submodule commits the pushed gitlinks point at are on the submodule's remote-tracking refs, and if not, it pushes from inside `sub` first. Nothing outside the worktree changes, so no filesystem rule stops this one.
- **Hooks in the worktree.** A relative `core.hooksPath` resolves from the top of the worktree git runs in. husky sets `.husky/_` in the repo's `config` when it installs, so for a lane the hooks dir is `<lane worktree>/.husky/_`, which the worker can write in every mode. Then the kernel's `status`, `fetch`, `reset --hard` and `push` each ran hooks the worker wrote, and `push --no-verify` still ran its `reference-transaction` hook (R12). Hooks at the default path run with the lane worktree as their working directory too, so a `pre-push` hook of yours that runs `npm test`, or the pre-commit framework's hook reading the worktree's `.pre-commit-config.yaml`, would run the worker's code the same way (untested).
- **Hooks defined in config.** Git also runs hooks set with `hook.<name>.command` and `hook.<name>.event` (`git help config`), and `core.hooksPath` doesn't apply to them. They run with the worktree as their working directory too. With one in your `~/.gitconfig` whose command is a relative path, `./tools/check.sh`, the kernel's `status`, `fetch`, `reset --hard` and `push`, and `worktree add` of the lane's branch in your checkout, each ran the script the worker committed at that path, even with `-c core.hooksPath=/dev/null` (R15). A command like `npx lint-staged`, which reads its config from the worktree, would do the same (untested).
- **Your filter and merge drivers.** Git runs a filter or merge driver from your config with the lane worktree as its working directory, and the worker picks which files use which driver through `.gitattributes`. nbstripout's install sets the clean filter `<python> -m nbstripout`, and `python -m` imports `nbstripout.py` from the working directory first. npm-merge-driver's install sets `npx npm-merge-driver merge %A %O %B %P`, and npx looks in the worktree's `node_modules/.bin` first. With every phase 1 setting below, `Dirty`'s `status` ran an `nbstripout.py` the worker committed once it touched a notebook, and `contains()`'s `merge-tree --write-tree` (`git.go:482`) ran its `node_modules/.bin/npm-merge-driver` once both sides had changed `package-lock.json`. A smudge filter of the same shape ran the worker's module when a review lane's `worktree add` checked out its head (R20). A `diff.<driver>.textconv` would do the same for `git diff` (untested).

How each backend handles the metadata:

- **Under bwrap**, bind the common `.git` read-only, then bind back writable only what a commit needs: `objects/`, `refs/heads/ak/`, `logs/refs/heads/ak/` and `worktrees/<lane>/`. Then bind `worktrees/<lane>/{commondir,gitdir,config.worktree}` and the worktree's `.git` file read-only again. That leaves `config`, `hooks/`, `modules/`, your checkout's `config.worktree`, `HEAD` and `index`, and your own branches read-only. It's the same set as the Landlock grants, and a commit worked under those (R6). bwrap can't bind a path that doesn't exist, so the kernel creates `refs/heads/ak/`, `logs/refs/heads/ak/` and an empty `worktrees/<lane>/config.worktree` before launch. Evener binds config and hooks read-only the same way and pre-creates missing files so there's something to bind over ([residuals](https://github.com/prime-radiant-inc/evener/blob/main/docs/sandboxing.md#known-residuals)). Untested, since bwrap can't run here.
- **Under Landlock**, rules only add access. There's no read-only hole inside a writable tree. Granting `objects/`, `refs/heads/ak/`, `logs/refs/heads/ak/` and `worktrees/<lane>/` instead of the whole `.git` keeps `config`, `hooks/`, `modules/`, your checkout's `config.worktree` and your own branches read-only, and a commit still works (L9 and R6). But `commondir`, `gitdir` and `config.worktree` sit in the writable `worktrees/<lane>/`, and the `.git` file sits in the worktree, so all four stay writable. Git also printed `Unable to create '.../packed-refs.lock': Permission denied` during the commit (git 2.56.0). The commit landed, but a branch delete or `pack-refs` would fail. Under the same grants, `git stash` failed (`refs/stash` sits in the common `refs/`), so did `git branch` outside `ak/`, and `git fetch` exited 0 but printed `cannot lock ref 'refs/remotes/origin/HEAD'` (R14), since `refs/remotes/` isn't granted either, so remote-tracking refs can't move. `git config` and `git remote add` failed with `could not lock config file .../.git/config: Permission denied`, and so did `git submodule update --init` when your checkout hadn't registered the submodule. When it had, the update worked and cloned into `worktrees/<lane>/modules/<name>`, which the box can write (R17). Agents reach for `stash` and `fetch` often, so the worker brief should say so. Per-directory ref grants don't work with the reftable ref backend, which keeps every ref in one store.
- **`pack-refs` outside the box.** Both backends grant `refs/heads/ak/` by path. `git pack-refs --all --prune` packs every loose ref and removes the directories it empties, `refs/heads/ak/` included. That's routine. Your own `git gc` runs it, and so does `git maintenance run --auto`, which a `commit` or `fetch` starts in the background. In my runs the auto run packed refs once the repo had 16 loose refs and no `packed-refs` file: 12 branches of yours, `main`, the lane's branch and two remote-tracking refs. With 15 it didn't. The kernel's own `fetch` started it, and so did your commits (R16). `-c maintenance.auto=false` on kernel calls stops the kernel's share but not yours. After `pack-refs` ran outside the box, the box's next commit failed with `fatal: cannot lock ref 'HEAD'` and the branch stayed where it was. Recreating `refs/heads/ak/` didn't help the running box, since the new directory has a new inode, but a new box committed fine (R14). Under bwrap the bind would still point at the deleted directory (untested). So a running worker can lose the ability to commit in an ordinary repo. A repo per lane closes this, since the box then owns its whole ref store. Without one, the kernel has to spot the failed commit, recreate the directories and relaunch the lane. A placeholder file such as `refs/heads/ak/.keep` keeps the directory through `pack-refs`, but `git fsck` then exits 8 with `badRefName` (R16), so it isn't a fix.
- **Shared objects.** Both backends leave the repo's `objects/` writable, and git doesn't check a loose object's hash when it reads one. A worker can swap the content behind a blob on `main` and keep its name. Then `git show`, a checkout, or the next lane's `CreateWorktree` gets the worker's content, and only `git fsck` notices (R5). When you build that, or an unboxed lane's checks run it, it runs outside any box. A worker can also delete objects, `objects/pack/*` included, and lose every commit of yours that isn't pushed (untested). The fix is a repo per lane that borrows the main object store read-only (`git clone --shared`, which writes `objects/info/alternates`). The box then writes only its own objects and refs, and the kernel fetches the lane's branch back. A fetch checks what it receives: fetching from the tampered repo failed, while a local `git clone`, which hardlinks objects, copied the swapped blob (R8). git-clone(1) warns that a `--shared` clone breaks if the source prunes objects the clone still needs, so the kernel has to keep those reachable. Until then this is a residual.
- **Shared refs.** With all of `refs/` writable, a worker could move your own branches. For a local lane, `CheckLanded` trusts the local `refs/heads/<base>` before it fetches (`git.go:425`), so a worker that fast-forwards `<base>` to its own head gets its lane reported landed and cleaned up, and your base branch carries commits nobody reviewed. The narrower grants above leave only other lanes' `ak/` branches exposed, and a repo per lane closes that too. A moved `ak/` branch can't run code outside the box. The other lane's delivery reads its head afresh and runs checks and review again on any head they haven't passed (`Precheck`, `verify.go:300`), and since https://github.com/venkata91/agent-kernel/pull/94 `push` sends that checked head rather than the worktree's `HEAD` (`git.go:382`). So a moved branch still gets verified before it ships.
- **So the kernel checks too.** It already pins origin's URLs at submit and won't deliver if they moved (`OriginMoved`, `git.go:176`). That covers one key in `config`, not `core.hooksPath`, `core.fsmonitor` or a planted hook. More checks cost little, work under every backend and protect `off` mode from a worker that does this by accident:
  - Every kernel `git` call passes `-c core.fsmonitor=false -c fetch.recurseSubmodules=false -c core.hooksPath=/dev/null -c push.recurseSubmodules=no -c submodule.recurse=false -c hook.pre-push.enabled=false -c hook.reference-transaction.enabled=false -c hook.post-index-change.enabled=false -c hook.post-checkout.enabled=false -c maintenance.auto=false`. The fetch setting held even against `fetchRecurseSubmodules = true` in `.gitmodules` (R9). With `core.hooksPath=/dev/null`, `status`, `fetch`, `reset --hard` and `push` ran no hook from a relative `core.hooksPath` (R12). That setting doesn't reach hooks defined in config, and `hook.<event>.enabled=false` doesn't reach hook files, so it takes both. With only one, `push` still ran the other kind's `pre-push` hook, and with both it ran none (R15). The four events are the ones the kernel's calls ran in R12 and R15. A call the kernel adds later, such as `commit`, may fire others, and those go on the list too. The event switches need git 2.55. Git 2.54 already runs hooks defined in config but has no `hook.<event>.enabled`, and under all ten settings the kernel's `status`, `fetch`, `reset --hard` and `push` each ran the worker's script there (R19). So the kernel also lists the hook names from config with `git config --name-only --get-regexp '^hook\..*\.command$'`, run in the same directory with the same settings, and passes `-c hook.<name>.enabled=false` for each. That stopped all four calls on 2.54 and 2.56 (R19). The event switches stay, since on 2.55 and later they also cover a name added between the listing and the call. A git without config hooks ignores all of these, since git ignores `-c` keys it doesn't know. `maintenance.auto=false` keeps the kernel's `fetch` from starting the `pack-refs` above (R16). It also covers `pre-auto-gc`: in git 2.54.0 only `git maintenance run --auto` starts auto gc, and that setting turns it off (`run-command.c`, untested). So `hook.pre-auto-gc.enabled=false` isn't needed. Either push setting alone stopped `push` from recursing under your `submodule.recurse = true` or `push.recurseSubmodules = on-demand`, since a `-c` value overrides `~/.gitconfig`, and the pair covers both (R13). `gitCtx` (`git.go:36`) is where to add them. It isn't the only way the kernel reaches git: `LinkedWorktree` runs `git rev-parse` itself (`internal/adapter/term/term.go:219`), and `gh pr create` runs its own `git` in the worktree. Neither runs a hook or recurses today.
  - The kernel lists your drivers the same way, with `git config --name-only --get-regexp '^(filter\..*\.(clean|smudge|process)|merge\..*\.driver|diff\..*\.(textconv|command))$'`, and overrides each one. For a filter, an empty `clean`, `smudge` and `process` with `required=false` make git pass content through untouched without running anything. `status` then ran nothing and exited 0, and a review lane's `worktree add` ran nothing and wrote the committed bytes (R20). For a merge driver, `driver=git merge-file %A %O %B` runs git's own 3-way merge, and `merge-tree --write-tree` gave the same tree as with no driver (R20). A `diff` driver needs an override too once the kernel runs `git diff` (untested). There's a cost. A filter that changes content, like git-lfs, no longer applies in kernel calls, so an LFS file whose timestamp changed may read as modified, and a review lane gets LFS pointers instead of the files (untested). `contains()` may also see a conflict in a lockfile that npm-merge-driver would have merged and say the lane hasn't landed, which errs on the safe side. https://github.com/venkata91/agent-kernel/issues/166 tracks the code.
  - In `gitCtx`, the hooks settings also reach `worktree add` in your checkout (`git.go:109`, `git.go:112`, `git.go:229`, `git.go:232`), so your `post-checkout` hooks stop running there. They have to. A review lane's `EnsureWorktree` checks out the worker's head (`StartAt: head` at `internal/supervisor/review.go:27`, then `git.go:232`), and under husky's relative `core.hooksPath` that `worktree add` ran `post-index-change` and `reference-transaction` hooks the worker had committed (R18). `git.go:109` and `git.go:229` check out an existing `ak/` branch, which the worker wrote too. Only `git.go:112`, a new lane from `origin/<base>`, checks out a tree the worker didn't write. Two tests use a hook to make git fail, `TestCleanupOfUnrecordedWorktree` (`internal/supervisor/supervisor_test.go:1908`) and `TestDeadlineLeavesNoRefLock` (`internal/devlane/devlane_test.go:1277`). They need another way to fail, such as the fake `git` on `PATH` that `TestCheckLandedOldGit` (`devlane_test.go:418`) uses, which is the route https://github.com/venkata91/agent-kernel/pull/120 takes. Hooks you rely on need a replacement too. git-lfs uploads a branch's LFS objects from its `pre-push` hook (`git lfs help pre-push`), so for a repo that uses LFS the kernel would run `git lfs push` itself before its own push, and the repo's other hooks could run as checks in the box (both untested).
  - Every `status` or `diff` on a lane worktree also passes `--ignore-submodules=dirty`, and today that's only `Dirty` (`git.go:330`). A `-c` setting can't do that part: a committed `.gitmodules` entry with `ignore = none` overrode `-c diff.ignoreSubmodules=all` (R9). With `=dirty`, git only compares the submodule's `HEAD` with the gitlink and never checks the submodule's files, so the planted code didn't run (R9). An uncommitted change inside a submodule then doesn't count as dirty, which is fine, since delivery ships commits. A submodule `HEAD` that moved past the gitlink still does, and `=all` would hide it. With an empty `~/.gitconfig`, `reset --hard`, `clean -ffd`, `push` and `worktree remove --force` ran nothing (R9). Your `~/.gitconfig` changes that for `push` (R13), but not for `reset --hard`: under `submodule.recurse = true` it still ran nothing, since the planted submodule isn't active without `submodule.<name>.url` in the repo's `config`, which the box can't write. #100 tracks all of this. Its test should plant a gitlink with `.gitmodules` `ignore = none`, a hook and a filter, fetch after a squash merge, set `submodule.recurse = true` in its global config and a relative `core.hooksPath` in the repo's, and push to a URL, since a push to the name `origin` exited 128 without reaching the planted code (R13).
  - Before each `git` call on a lane worktree, the kernel checks that the worktree's `.git` file and `worktrees/<lane>/{commondir,gitdir}` still say what `CreateWorktree` wrote (`git.go:104`), and that `config.worktree` is missing or sets only sparse-checkout keys. If not, it refuses the lane. The `-c` settings don't cover `config.worktree`, since it can also set `core.hooksPath` or `core.sshCommand`. Setting `GIT_DIR`, `GIT_COMMON_DIR` and `GIT_WORK_TREE` on these calls instead would make git skip the pointer files, with no gap between check and use (untested). `config.worktree` still needs the check.

## The ak.db broker

`ak mcp` and `ak hook` run inside the worker's process tree and open `ak.db` themselves, guarded only by `AK_TOKEN`. In a box that hides `$AK_HOME` they can't work. Even without a box, any worker can open `ak.db` and write any lane's rows (README [Safety](../README.md#safety)).

So the supervisor serves a per-run endpoint, and `ak mcp` and `ak hook` become thin relays that send the token and the request. The supervisor maps the token to the lane and does the writes. `hook-errors.log` moves to the supervisor side too, since the run dir becomes read-only.

The transport depends on the backend:

- **Under bwrap**, a Unix socket in the run dir. It's the only pathname socket we mean to expose, though any socket the masks miss stays reachable too. Abstract sockets are a separate problem (see [network](#network)).
- **Under the Landlock fallback**, the seccomp filter blocks new Unix sockets (that's what keeps the tmux socket out of reach), so use loopback TCP authenticated with the run token. That only works with the network on, so the fallback refuses proxy-only mode at first.

## Per OS

### Linux: bubblewrap

`bwrap` (0.12.0 on this host) sets up mounts inside an unprivileged user namespace, so it needs a kernel and policy that allow both. The profile for a `workspace-write` lane, in the order bwrap applies it:

```
bwrap --unshare-user --unshare-pid --unshare-ipc --unshare-uts --unshare-cgroup-try
      --disable-userns --die-with-parent
      [--unshare-net]                                  # proxy-only mode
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

- **A private `/proc` in a new PID namespace.** It hides other processes' environments, roots and command lines. Today the prompt goes to Claude Code as an argument (`claude.go:168`), so any process that can read `/proc/<pid>/cmdline` can read every worker's prompt (experiment L10).
- **`--disable-userns`.** The bwrap manual adds it so the box can't rearrange its filesystem namespace, and it cuts the kernel attack surface a nested user namespace opens. It isn't what keeps the masks in place: mounts a less privileged namespace inherits are locked and can't be unmounted (mount_namespaces(7)).
- **Paths outside `$HOME`.** `--ro-bind / /` shows everything that isn't masked. That means `/run/secrets` (`/var/run` links to `/run` here), `$XDG_RUNTIME_DIR`, the configured tmux or hc socket dir, and on WSL2 the Windows drives (see [Windows](#windows-unverified)). As far as I know `--tmpfs` fails on a path that doesn't exist under `--ro-bind / /` (untested), so the profile builder masks only dirs that exist, as it does for daemon sockets.
- **`.gitconfig`.** It can hold credentials (`http.extraHeader`, a token inside a `url.*.insteadOf`), and git also reads `~/.config/git/config`. So the launch writes a filtered copy into the run dir with only safe keys like `user.name` and `user.email`.
- **Abstract sockets.** With the network on, the box shares the host's (see [network](#network)). Add `LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET` inside the box where the kernel has ABI 6.
- **Caches.** `bwrap` 0.11 and later can serve a shared cache as a private overlay (`--overlay-src` and `--tmp-overlay`), so reads hit the real cache and writes stay private. Otherwise give each run its own `GOCACHE`, `npm_config_cache` and so on. `TMPDIR` has to be writable, or `go build` can't even make its work dir.
- **The terminal.** `--new-session` stops a `TIOCSTI` keystroke injection into the pane but detaches the controlling terminal, which may break resizing in Claude Code's interface. Kernels from 6.2 have `dev.tty.legacy_tiocsti`, which is 0 here and blocks `TIOCSTI` anyway. So require `legacy_tiocsti=0` or test the interface under `--new-session`. Unverified.
- **Stopping the lane.** The pane's PID becomes `bwrap`'s. `Exit` sends SIGHUP and then SIGTERM and SIGKILL to the process group (`internal/adapter/term/term.go:84`), and `--die-with-parent` plus the PID namespace take everything inside down with it. Whether SIGHUP reaches Claude Code in time for it to save its session needs a live test.

None of this ran here. `bwrap` can't mount on this host (experiments N1, N2, N4 and N5), so the profile above comes from the bwrap manual and evener's design, not from a test.

### Linux fallback: Landlock, namespaces and seccomp

Containers often block mounts. This one runs under the `cri-containerd.apparmor.d` AppArmor profile. I'm guessing it's that profile that blocks the mounts, but I couldn't read it to check. In a container like this, a small helper (an `ak sandbox-exec` subcommand, no new dependency) can still build a box:

1. `unshare` user and PID namespaces (and network for proxy-only mode). These work here without mounts. Under `unshare -pf` the command is PID 1 in its namespace, so it has to reap zombies and pass on SIGTERM. A small init in the helper does that. How Claude Code behaves as PID 1 is untested.
2. Apply a Landlock ruleset (ABI 3 here, Linux 6.2 or later): read and execute on system dirs, toolchains and the run dir, full access to the worktree and the git dirs from [git metadata](#git-metadata), nothing anywhere else.
3. Set `no_new_privs` and a seccomp filter that fails `socket(AF_UNIX, ...)` with `EACCES`, fails `io_uring_setup`, `io_uring_enter` and `io_uring_register` with `ENOSYS`, and kills the process on any i386 or x32 system call. Without the last two, io_uring's `IORING_OP_SOCKET` and the i386 `int 0x80` entry each made a Unix socket that reached the host's (R1). It also fails `socketpair()` with `EACCES` unless the type is `SOCK_STREAM` or `SOCK_SEQPACKET`. A datagram pair can send to any host datagram socket, and with the network on it can bind an abstract name and get replies (R11). Stream and seqpacket pairs come connected to each other, so `connect()` fails and `sendto()` can't pick another address. Node's child process pipes use stream pairs. Inherited sockets still work. The rules are written for x86_64, so the helper refuses to run on any other architecture until it has rules for it.
4. Exec the agent.

What it gives, all tested here (experiments L1 to L10, R1, R2 and R11):

- Credential dirs and `ak.db` can't be listed or read. Writes outside the worktree fail, including `$HOME` and `/tmp`.
- `/proc/<pid>/environ` and `/proc/<pid>/root` of outside processes are denied, because Landlock also limits ptrace-style access.
- In a PID namespace, `kill` can't find outside processes.
- With the seccomp filter, the box can't get a Unix socket that reaches the tmux socket or any other host socket, whether through `socket()`, a datagram `socketpair()`, io_uring or the i386 entry. `git commit`, HTTPS to github.com, Node 22 file reads and child processes, and Python's `multiprocessing.Pipe` still work, Node file reads even with `UV_USE_IO_URING=1`.

What it doesn't give:

- **Existence.** `test -e ~/.ssh` still succeeds. Landlock doesn't control `stat`.
- **Command lines.** `/proc` can't be remounted, so other processes' command lines stay readable, prompts included (L10).
- **Read-only holes** in writable trees. `commondir`, `gitdir`, `config.worktree` and the worktree's `.git` file stay writable (see [git metadata](#git-metadata)).
- **On ABI 3**, no network control (that's ABI 4) and no scoping of `kill` (ABI 6). The namespaces cover both.
- **Reads are an allowlist.** Every toolchain under `$HOME` needs a grant.

Whether Claude Code itself runs under the seccomp filter is untested. I didn't run it here because a nested agent session is out of scope for this experiment.

### macOS: Seatbelt (unverified)

`ak` builds for macOS (`GOOS=darwin go build ./cmd/ak` exits 0). The backend is Seatbelt, through `/usr/bin/sandbox-exec` with a generated profile. Apple marks `sandbox-exec` deprecated. As far as I know, Bazel's macOS sandbox and Claude Code's sandbox runtime still use it, but I haven't checked. Evener hard-codes the path so `PATH` can't swap it.

A profile would allow by default, deny `file-write*` except the worktree, the git dirs, the lane's config dir and a private temp dir, deny `file-read*` under `$HOME` except granted paths, and deny `network-outbound` to Unix sockets outside granted paths. All of it is unverified:

- Paths must be canonical: `/tmp` is `/private/tmp`, `/var` is `/private/var`, and `TMPDIR` lives under `/var/folders`. Evener resolves symlinks and firmlinks for every rule.
- There are no namespaces. SBPL has `signal` and `process-info*` operations that can be limited to the sandbox's own processes, which should stop `kill` of outside processes and reads of their environments. That's from memory and needs testing.
- Claude Code keeps its OAuth login in the Keychain (unverified). If the profile blocks Keychain access, the login has to come by environment, same as the Linux question.
- When rules overlap, the last match wins (also from memory). Test that before trusting a profile.

### Windows (unverified)

`ak` doesn't build for Windows. `GOOS=windows go build ./cmd/ak` fails with `internal/proc/proc.go:62:17: undefined: syscall.Kill`, and the session backends are tmux and hc. So today the only way is WSL2, which takes the Linux path. Whether WSL2's kernel has Landlock turned on is unverified.

Two WSL2 defaults break the Linux profile's assumptions. Both are documented WSL behavior, and I couldn't test either here:

- **Windows drives** automount under `/mnt` (`/mnt/c` and so on). With `--ro-bind / /`, your Windows profile stays readable, with its `.ssh`, browser profiles and cloud CLI logins. The profile has to mask the automount root, which `/etc/wsl.conf` can move.
- **Interop** is on by default, so a process in the box may be able to start a Windows `.exe`, which runs outside the Linux box. Test whether that works from inside bwrap. If it does, require `[interop] enabled=false` or refuse to launch.

If `ak` ever runs natively, the options are:

- **AppContainer:** a process that can only open files ACL'd to its container SID, with network through capabilities and loopback blocked unless exempted. That's the closest match to a box, but it needs ACLs on the worktree and toolchains, and agent CLIs may not cope with it.
- **A restricted token at low integrity:** low integrity alone blocks writes to normal files but not reads. Restricting SIDs can deny reads too, since a read then also needs the file's DACL to grant a restricting SID. That's how Chromium's sandbox does it (from memory, not checked on Windows).
- **Job Objects:** kill the whole process tree and cap resources, with no file isolation. They're useful with either of the above, not alone.

Until then, native Windows refuses every mode but `off`.

## Evener, for comparison

[Evener](https://github.com/prime-radiant-inc/evener) has the most complete design I found ([sandboxing](https://github.com/prime-radiant-inc/evener/blob/main/docs/sandboxing.md), [security](https://github.com/prime-radiant-inc/evener/blob/main/docs/security.md)). I read its docs and didn't run its code. What we take from it:

- the modes, `off`, `read-only` and `workspace-write`
- failing closed, with a real user namespace probe
- the credential and socket denylist
- read-only git config and hooks with writable objects and refs. We narrow the refs further, to the `ak/` branches.
- an environment floor. Evener drops `SSH_AUTH_SOCK`, `DOCKER_HOST`, `AWS_*`, `GOOGLE_*` and names containing `KEY`, `SECRET` or `TOKEN`. We start from empty and add only the pass list, which keeps `AWS_*` and the Google variables for Bedrock and Vertex logins (`env.go:19`).
- a private `/tmp` on Linux, since `bwrap` can't block a connect to a visible socket
- private cache overlays

What we do differently:

- **The box holds the agent.** Evener confines tools and keeps its daemon, and so its model connection, outside. Claude Code's file tools run in-process and we can't confine them separately, so all of Claude Code goes in. That's why network "off" becomes "proxy only" here.
- **Its state dir stays readable.** Evener masks its config root but not its state root (`${XDG_STATE_HOME:-~/.local/state}/evener`, holding OAuth records, the hub token and secrets in `run/`) in `read-only` and `workspace-write`. Its security doc says so. Our state dir is `$AK_HOME`, and it holds `ak.db`, other lanes' worktrees and run dirs, and `repos.json`, the file that decides which commands checks run ([checks and review](checks-and-review.md)). Leaving it readable would undo most of the box, and leaving it writable would let a worker approve its own work. So `$AK_HOME` is masked whole, and the lane gets its own pieces back.
- **`$HOME` is an allowlist.** Evener's denylist didn't cover two credential dirs on this host (`~/.config/gh-oss`, `~/.azure`).
- **Its residuals apply to us too:** a hardlink already in the worktree that points at a secret outside it stays readable, files `bwrap` pins into existence stay on disk, and the daemon socket list is never complete.

## Plan

Each phase ships on its own and leaves `off` working as it does today.

1. **Groundwork, no sandbox yet.**
   - The `ak.db` broker. `ak mcp` and `ak hook` relay to the supervisor, and nothing worker-side opens `ak.db`.
   - Every kernel `git` call passes `-c core.fsmonitor=false -c fetch.recurseSubmodules=false -c core.hooksPath=/dev/null -c push.recurseSubmodules=no -c submodule.recurse=false -c hook.pre-push.enabled=false -c hook.reference-transaction.enabled=false -c hook.post-index-change.enabled=false -c hook.post-checkout.enabled=false -c maintenance.auto=false`, plus `-c hook.<name>.enabled=false` for each hook named in config, since git 2.54 has no event switches. Each call also overrides every filter and merge driver in config (https://github.com/venkata91/agent-kernel/issues/166), and every `status` or `diff` on a lane worktree passes `--ignore-submodules=dirty`. The test plants a submodule, sets a relative `core.hooksPath`, a config hook with a relative command and `submodule.recurse = true`, and pushes to a URL (#100). It has to pass on git 2.54 too, and adds a clean filter and a merge driver that load code from the worktree. The two tests that fail git with a hook use a fake `git` instead, and the kernel runs `git lfs push` itself for repos that use LFS.
   - The kernel checks a worktree's `.git` file, `commondir`, `gitdir` and `config.worktree` before its own `git` calls.
   - This builds on https://github.com/venkata91/agent-kernel/pull/94 (merged), which made `push` send the head that was checked.
   - An adapter interface for config dirs and login variables.
2. **Linux bwrap, network on.**
   - `AK_SANDBOX` with `off`, `read-only` and `workspace-write`, and the reviewer always `read-only`.
   - Checks in the lane's box.
   - Per-lane config dirs, the empty-environment launch and the fail-closed probe, with `ak doctor` and `check_setup` reporting the backend.
   - Masks for secrets and sockets outside `$HOME`, the filtered `.gitconfig`, a read-only common `.git` with only what a commit needs bound writable, and Landlock's abstract socket scope where the kernel has ABI 6.
   - A repo per lane that borrows the main object store. If that waits, shared `objects/` gets written up as a residual, and the kernel recovers from `pack-refs` removing `refs/heads/ak/` by recreating it and relaunching the lane, since auto maintenance does that in ordinary use.
   - Unit tests for the profile builder (its argument list), and live tests that skip when the probe fails, as they would on this host.
   - Update the README's Safety section and [known gaps](known-gaps.md).
3. **The Landlock fallback.** The `ak sandbox-exec` helper and the loopback broker transport. It's a Go version of the launcher in [sandbox experiments](sandbox-experiments.md), with its seccomp filter, the refusal on other architectures and a small init. Run Claude Code under it for real before turning it on.
4. **Proxy-only network.** A per-lane egress proxy outside the box that allows only the model API, bridged in over the broker's channel.
5. **macOS Seatbelt.** Needs a Mac to build and test on.
6. **Windows.** Document WSL2, with the automount mask and the interop test. Native support waits for `ak` itself to run there.

## Open questions

These need the captain's call:

1. **Default.** Once phase 2 lands, should `AK_SANDBOX` default to `off`, or to `workspace-write` when the probe passes? I'd keep `off` until it has had real use, then switch.
2. **Fallback.** Should `auto` fall back to Landlock when `bwrap` can't run? It's weaker: file existence and other processes' command lines show, and it needs the loopback broker. I'd say yes, with the backend shown in `ak status`.
3. **`$HOME`.** Allowlist (hide everything, grant back toolchains and `.gitconfig`) or evener's denylist? The allowlist is safer and may break tools installed under `$HOME` until they're granted. I'd take the allowlist plus an `AK_SANDBOX_READ` setting for extra paths.
4. **Login.** In a box, require the login by environment (`CLAUDE_CODE_OAUTH_TOKEN` from `claude setup-token`, an API key, or cloud variables)? Or bind the stored login read-only into each lane's config dir? I'd require the environment. It works the same on Linux and macOS (where the stored login is in the Keychain), and a read-only copy of a stored OAuth login probably can't refresh itself when its token expires (unverified).
5. **Cloud files.** Bedrock and Vertex logins from `~/.aws` or gcloud files: hidden by default, with an opt-in per path?
6. **Network.** On by default as in evener, with proxy-only as an opt-in? And do checks get the network? With it on, the box reaches host loopback services, metadata endpoints and, before ABI 6, abstract sockets (see [network](#network)).
7. **Native Windows.** Out of scope, with WSL2 and its residuals (see [Windows](#windows-unverified)) as the answer?
