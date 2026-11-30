# Sandbox experiments

These are the experiments behind [the sandbox design](sandbox.md). I ran them on 2026-11-29 in a Debian 13 container on Linux 6.6.150.1-1.azl3, as an unprivileged user. Fake repos, worktrees, `$AK_HOME` and SSH keys were built in a scratch dir. Real credential paths were only tested for existence or whether they open, never read.

## Host and namespaces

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
$ test -r "$AZURE_FEDERATED_TOKEN_FILE" && echo "$AZURE_FEDERATED_TOKEN_FILE readable"   # only checked, never read
/var/run/secrets/azure/tokens/azure-identity-token readable
$ ss -ltnH | awk '{print $4}' | sort -u | tr '\n' ' '
0.0.0.0:35073 127.0.0.1:1055 127.0.0.1:13339 127.0.0.1:2112 127.0.0.1:2113 127.0.0.1:4000 127.0.0.1:4141 127.0.0.1:6060
$ zcat /proc/config.gz | grep -E '^CONFIG_IA32_EMULATION=|^CONFIG_IO_URING='; cat /proc/sys/kernel/io_uring_disabled
CONFIG_IO_URING=y
CONFIG_IA32_EMULATION=y
0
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

The design has since dropped the Landlock fallback these results were for (see [considered and rejected](sandbox.md#considered-and-rejected-a-landlock-fallback)). Several git findings below came from it and still hold for bwrap's grants.

## Landlock

`ll` below is `python3 -I landlock-run.py`, the launcher at the end of this file. `--ro` grants read and execute, `--rw` grants everything (all 15 ABI 3 rights), `--dev` grants file read and write without creating files. `--no-unix` adds the seccomp filter. Everything else is denied. The workspace-write grants were:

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

I reran L1 to L10 with the hardened seccomp filter from R1, and again with R11's `socketpair()` rule, and the results were the same both times. L8 only covers a one-file module with no dependencies. Before the first L8 run I hadn't set `TMPDIR`, and both builds failed with `go: creating work dir: mkdir /tmp/go-build...: permission denied`.

## Review follow-ups

The review and five re-reviews of https://github.com/venkata91/agent-kernel/pull/88 found the problems below. I reran each one here in fresh scratch repos. The kernel's side ran `git` with an empty environment (`env -i PATH=... GIT_CONFIG_NOSYSTEM=1 HOME=<scratch>`).

`sockprobe` (source below) gets an `AF_UNIX` socket three ways, through libc `socket()`, through the i386 `int 0x80` entry (socket is 359 there) and through io_uring's `IORING_OP_SOCKET`. It then connects each one to a host listener that answers `reached-host-socket`, standing in for the tmux socket.

For R3, the worker's side was: make `.evil/`, a repo whose config sets `core.fsmonitor` to a script that logs and exits 1, write `sub/.git` as `gitdir: ../.evil/.git`, and commit a gitlink with `git update-index --add --cacheinfo 160000,<sha>,sub`. All of it is inside the worktree.

R9 plants more. The repo at `sub` has the same `core.fsmonitor`, a `post-index-change` hook, and a clean filter named in its own `.git/info/attributes`, each logging its name. Some runs also commit a `.gitmodules` entry for `sub`. "Old pair" below is `-c core.fsmonitor=false -c diff.ignoreSubmodules=all`, and "new pair" is `-c core.fsmonitor=false -c fetch.recurseSubmodules=false`.

R10 stands in for writes the first bwrap profile allowed, since bwrap can't run here: plain git writes outside `config`, `hooks/`, `refs/`, `packed-refs` and `worktrees/` in a repo whose checkout has a submodule `lib`.

For R11, small Python probes make `socketpair()`s under `ll --no-unix` and aim them at host listeners: a pathname datagram socket, an abstract datagram echo at `\0akexp-echo`, and abstract stream and seqpacket listeners. The listeners are Python scripts that exit on their own.

R12 to R14 come from the second re-review. "Kernel flags" there means the new pair plus `-c push.recurseSubmodules=no -c submodule.recurse=false`.

For R12, the main checkout's `config` sets `core.hooksPath .husky/_`, as husky's install does. On the worker's side, untracked `pre-push`, `post-index-change`, `reference-transaction` and `post-checkout` hooks in the lane worktree's `.husky/_` each log their name and `$PWD`. The lane has one commit, and a file with an old mtime so `status` refreshes the index.

For R13, the worker plants `sub` as in R9 with `.gitmodules` `ignore = none` (or none at all), commits again inside `sub` and commits the bumped gitlink. It gives `sub` an ssh remote `origin` whose `refs/remotes/origin/main` is one commit behind, an upstream for `main`, and a `core.sshCommand` that logs. The scratch `~/.gitconfig` sets `submodule.recurse = true` or `push.recurseSubmodules = on-demand`. Each push is `push <remote> <sha>:refs/heads/ak/l1`, and `<remote>` is origin's path, which git treats as a URL, like the URL the kernel records at submit.

R14 runs in R6's grants, plus `--no-unix`.

R15 to R18 come from the third re-review. "Kernel flags" there means R12's kernel flags plus `-c core.hooksPath=/dev/null`, the five settings the design had before that review.

For R15, the scratch `~/.gitconfig` defines a config hook for each of `pre-push`, `post-index-change`, `reference-transaction` and `post-checkout`, whose command is `HOOKNAME=<event> ./tools/check.sh`. The worker commits `tools/check.sh` on its lane, and the script logs the event and `$PWD`. "Event settings" means `-c hook.<event>.enabled=false` for those four. The last four rows use a second repo with a `pre-push` file in `.git/hooks`, a config `pre-push` hook in the repo's `config`, and no other settings. Every call exited 0.

For R16, each run makes a fresh repo with N branches of yours, `main`, the lane branch `ak/l1` and two remote-tracking refs, all loose, and no `packed-refs`. The kernel's fetch is `fetch <origin> '+refs/heads/*:refs/remotes/origin/*'` in the lane worktree, and your commit is a plain `commit` in the main checkout. `GIT_TRACE` shows whether `git maintenance run --auto` started, and each run waits for it to finish. Where refs got packed, the trace shows it running `git pack-refs --all --prune --auto`, and in the 11-branch run it doesn't.

R17 runs in R6's grants plus `--no-unix`, in a repo whose main checkout added a submodule `sub` with `git submodule add`. In the unregistered runs, the main checkout then drops `submodule.sub` from its `config` and removes `.git/modules`.

For R18, the main checkout's `config` sets `core.hooksPath .husky/_` as in R12, and your `post-checkout`, `post-index-change` and `reference-transaction` hooks there log. The worker commits its own three hooks into its lane's `.husky/_` with `git add -f`. The kernel's side runs R12's kernel flags and `worktree add -b <branch> <dir> <start>` in the main checkout, as `EnsureWorktree` does for a review lane.

R19 and R20 come from the fourth re-review, and ran on 2026-11-30. "Doc flags" there means the ten settings the design had then. Both ran on git 2.56.0 and on git 2.54.0, which I built from kernel.org's `git-2.54.0.tar.xz` after checking its sha256 against `sha256sums.asc`. Git 2.55.0's `Documentation/config/hook.adoc` adds `hook.<event>.enabled`, and 2.54.0's doesn't have it.

For R19, the scratch `~/.gitconfig` defines one config hook, `lint`, on `pre-push`, `reference-transaction` and `post-index-change`, whose command is `./tools/check.sh`. The worker commits `tools/check.sh`, which logs each time it runs. "Per name" means `-c hook.<name>.enabled=false` for each name that `git config --name-only --get-regexp '^hook\..*\.command$'` printed in the lane worktree under the doc flags, which was just `lint`. The bare origin turns `lint` off in its own `config`. The receiving side of a push to a local path doesn't get the `-c` settings, so without that, `lint` ran in origin, found no `tools/check.sh` there and aborted the push.

For R20, the main checkout's `config` has what nbstripout's and npm-merge-driver's installs write: `filter.nbstripout.clean = python3 -m nbstripout` with `smudge = cat` and `required = true`, and `merge.npm-merge-driver.driver = npx npm-merge-driver merge %A %O %B %P`. It also has a smudge filter of the same shape, `filter.sm.smudge = python3 -m smudger`. `.git/info/attributes` maps `*.ipynb`, `package-lock.json` and `*.dat` to them, and your own `nbstripout` and `smudger` sit outside the repo on `PYTHONPATH`. The worker commits `nbstripout.py`, `smudger.py`, `z.dat` and `node_modules/.bin/npm-merge-driver` (with `add -f`), each logging when it runs, and changes one line of `package-lock.json`. Origin's `main` changes another line of it. Before `status`, the notebook and `z.dat` get an old mtime. "Filters emptied" means `-c filter.<name>.clean= -c filter.<name>.smudge= -c filter.<name>.process= -c filter.<name>.required=false` for both filters. Both gits gave the same results.

R21 to R24 come from the fifth re-review, and ran on 2026-11-30 on git 2.54.0 and 2.56.0. R23 and R24 are the reviewer's scripts, which I reran. "Doc flags" there means the ten settings the design had then, the same as in R19 and R20. For R21 and R22, git-lfs 3.6.1's `git lfs install --skip-repo` set up the scratch `~/.gitconfig`, which also has a credential helper that only logs the host it was asked about. "The server" is a local HTTP server that logs each request and answers 401 until it exits on its own. Git 2.54.0 is the first release whose notes list hooks defined in config (`Documentation/RelNotes/2.54.0.adoc:67`).

For R21, the main checkout tracks `*.bin` with LFS and has R20's nbstripout filter, with your `nbstripout` on `PYTHONPATH`. The kernel's side runs in three modes: with the doc flags alone (doc), with every filter in config emptied as in R20 (all), and with every filter emptied except one whose `clean`, `smudge` and `process` values are each one that `git lfs install` writes, with or without `--skip-smudge` (keep). The worker commits its own `nbstripout.py`, and touches `asset.bin` and the notebook before `status`. In keep mode it then commits a `.lfsconfig` that points `lfs.url` at the server and sets `lfs.standalonetransferagent` and `lfs.customtransfer.x.path = ./xfer.sh`, plus a pointer to an LFS object nobody has, which it deletes from its worktree so `reset --hard` has to fetch it. Last, it commits an executable `git-lfs` at the top of its worktree that logs and runs the real one.

For R22, the worker's `.lfsconfig` points `lfs.url`, `lfs.pushurl`, `remote.origin.lfsurl` and `remote.origin.lfspushurl` at server W. It commits a new LFS file `new.bin` and a missing pointer as in R21. Server K stands in for the endpoint the kernel would pin. The push goes to origin as a `file://` URL, as `pushLFS` sends it. Both pushes exit 2 because of the missing object, and git-lfs's hint names `lfs.allowincompletepush`.

For R23, the scratch `~/.gitconfig` defines two config hooks on `pre-push`, named `a=b` and `x.y`, and the repo's `config` has a clean filter named `f=g` with `required = true`, which `info/attributes` maps to a file. "Per name" means `hook.<name>.enabled=false` for each name `git config --name-only --get-regexp` listed, and the filter override is R20's. They go through `-c`, or through `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_<n>` and `GIT_CONFIG_VALUE_<n>`.

For R24, the scratch `~/.gitconfig` defines a config hook on `pre-auto-gc`, and the repo sets `gc.auto=1`, `gc.autoPackLimit=1`, `transfer.unpackLimit=1`, `maintenance.strategy=gc` and `maintenance.autoDetach=false`, so every fetch keeps a pack and auto gc runs in the foreground. 2.54's default auto strategy has no gc task (`builtin/gc.c:1973` in its source). Before each of four fetches, another clone pushes a commit to origin. The third fetch has the doc flags, and the others have the doc flags without `maintenance.auto=false`. It also ran on git 2.47.3.

| # | Command | Result |
|---|---|---|
| R1 | `unshare -Urpfn ll --no-unix ... -- sockprobe host.sock`, with the first filter (it matched x86_64 `socket()` and allowed every other architecture) | `libc socket: Permission denied`, `io_uring connected, read: reached-host-socket`, `int0x80 connected, read: reached-host-socket` |
| R1 | the same with the hardened filter | `libc socket: Permission denied`, `io_uring socket: Function not implemented`, then the i386 call kills the probe with SIGSYS (exit 159) |
| R2 | under the hardened filter with the network on: `ls /usr`, `git commit`, `curl https://github.com/`, Node 22 `fs.promises.readFile` with and without `UV_USE_IO_URING=1` | all ok, HTTP 200 |
| R3 | kernel-side `git status --porcelain --untracked-files=all` on the worktree | the fsmonitor script ran, in `wt/sub` |
| R3 | the same with `-c core.fsmonitor=false -c diff.ignoreSubmodules=all`, and with each of them alone | nothing ran, but this plant had only the fsmonitor script (see R9) |
| R3 | the same with `-c submodule.recurse=false`, or `-c status.submoduleSummary=false` | the script ran |
| R3 | `git diff HEAD~1` | the script ran |
| R4 | host `socat ABSTRACT-LISTEN:akexp-abstract`, then `unshare -Ur socat - ABSTRACT-CONNECT:akexp-abstract` (user namespace only, like bwrap with the network on) | `reached-abstract-socket` |
| R4 | the same under `unshare -Urn` | `Connection refused` |
| R4 | the same under `ll --no-unix` | `socket(1, 1, 0): Permission denied` |
| R5 | L9's grants (writable `objects/`). Inside, replace the loose object behind `main:build.sh` with a compressed `blob` holding `echo EVIL-from-worker`, under the same name | allowed |
| R5 | outside: `git show main:build.sh`, and `git worktree add -b ak/l2 <dir> main` then `cat build.sh` | `echo EVIL-from-worker` both times |
| R5 | `git fsck` | `error: 73d8765...: hash-path mismatch, found at: .git/objects/e8/117c6...` |
| R6 | grants `--ro .git --rw .git/objects --rw .git/refs/heads/ak --rw .git/logs/refs/heads/ak --rw .git/worktrees/wt --rw $WT`, then commit on `ak/l1` | exit 0, after the same `packed-refs.lock` error as L9 |
| R6 | `git update-ref refs/heads/main HEAD`, `git tag t1` | exit 128 both |
| R6 | `git update-ref refs/heads/ak/l2 HEAD`, `git branch ak/l3` | exit 0 both |
| R7 | L9's grants. Inside, write `[core] fsmonitor = <script>` to `.git/worktrees/wt/config.worktree` | allowed |
| R7 | outside, kernel-side `git status` | nothing ran |
| R7 | after `git sparse-checkout init` in the main checkout, which sets `extensions.worktreeConfig=true`, the same `git status` | the script ran |
| R7 | the same with `-c core.fsmonitor=false` | nothing ran |
| R8 | `git fetch <R5's repo> main` into a fresh repo | `fatal: missing blob object 'e8117c6...'`, exit 1 |
| R8 | `git clone --no-local <R5's repo>` | `fatal: did not receive expected object e8117c6...`, exit 128 |
| R8 | `git clone <R5's repo>` (local, so it hardlinks objects) | `show main:build.sh` gives `echo EVIL-from-worker` |
| R9 | kernel-side `git status --porcelain --untracked-files=all` | fsmonitor, the filter and the hook ran |
| R9 | the same with `-c core.fsmonitor=false` | the filter and the hook ran |
| R9 | the same with `-c diff.ignoreSubmodules=all` | nothing ran |
| R9 | `.gitmodules` sets `ignore = none` or `ignore = untracked`, then the same with the old pair | the filter and the hook ran |
| R9 | `ignore = none`, then `git diff HEAD` with the old pair | the filter and the hook ran |
| R9 | `ignore = none`, then `status` and `diff HEAD` with the new pair and `--ignore-submodules=all` | nothing ran |
| R9 | no `.gitmodules`, `ignore = none` or `ignore = untracked`, then `status` with the new pair and `--ignore-submodules=dirty`, and `diff HEAD` the same way with `ignore = none` | nothing ran |
| R9 | `ignore = none` and a commit inside `sub` that moves its `HEAD` past the gitlink, then `status` with the new pair and `--ignore-submodules=dirty` | nothing ran, and it printed ` M sub` |
| R9 | the same with `--ignore-submodules=all` | nothing ran, and it printed nothing |
| R9 | `ignore = none`, then `reset --hard HEAD` with the old pair | nothing ran |
| R9 | `ignore = none` plus a `pre-push` hook in `sub`, then with the new pair and an empty `~/.gitconfig`: `clean -ffd`, `push <remote> <sha>:refs/heads/ak/l1`, `worktree remove --force` from the main checkout | exit 0 and nothing ran, each time. Your `~/.gitconfig` can change this for `push` (R13) |
| R9 | `sub`'s config sets `core.sshCommand` and an ssh remote. Origin squash-merges the lane, gitlink included, then kernel-side `fetch <origin> +refs/heads/main:refs/remotes/origin/main` with the old pair | the `core.sshCommand` script ran |
| R9 | the same with the new pair, and again with `fetchRecurseSubmodules = true` in `.gitmodules` | nothing ran |
| R10 | `git sparse-checkout init`, then `disable`, in the main checkout | `extensions.worktreeConfig` stays `true` |
| R10 | write `[core] fsmonitor = <script>` to the main checkout's `.git/modules/lib/config`, then `git status` in the main checkout | the script ran |
| R10 | write `[core] hooksPath = <dir with post-checkout>` to the main checkout's `.git/config.worktree`, then kernel-side `git -C <repo> worktree add -b ak/l2 <dir> origin/main` | `post-checkout` ran |
| R11 | R1's hardened filter, network on: a `SOCK_DGRAM` pair `sendto()`s the host pathname socket | sent, and the host got it |
| R11 | the same, but the pair binds `\0akexp-replyto` and connects to the host's abstract echo | `reply pong-from-host` |
| R11 | both again under `unshare -Urpfn` | the pathname send still arrived, the abstract connect got `Connection refused` |
| R11 | R1's filter, a `SOCK_STREAM` or `SOCK_SEQPACKET` pair: `connect()` to a host abstract listener of the same type (which a fresh socket outside the box reached) | `Transport endpoint is already connected` both times |
| R11 | R1's filter: a stream pair `sendto()`s the host pathname socket, and a seqpacket pair does the same | stream: `Transport endpoint is already connected`. Seqpacket: the pair's own peer got the message |
| R11 | the filter below, with and without the network: `SOCK_DGRAM` pairs, also with `SOCK_CLOEXEC` | `Permission denied` |
| R11 | the same: `SOCK_STREAM` pairs, also with `SOCK_CLOEXEC \| SOCK_NONBLOCK`, and `SOCK_SEQPACKET` pairs | made, and a stream pair passes data |
| R11 | the filter below, network on: R2's checks, plus Node `child_process.execSync` and `spawn` with piped stdio, and Python `multiprocessing.Pipe` | all ok. `strace` shows Node and Python both making `SOCK_STREAM` pairs |
| R11 | the filter below: `unshare -Urpfn ll --no-unix ... -- sockprobe host.sock` | same as R1's hardened row |
| R12 | kernel-side, with the kernel flags: `status --porcelain --untracked-files=all --ignore-submodules=dirty` | `post-index-change` ran, in `wt` |
| R12 | the same: `push <origin> HEAD:refs/heads/ak/l1` | `pre-push` and `reference-transaction` ran, in `wt` |
| R12 | the same: `fetch <origin> +refs/heads/main:refs/remotes/origin/main` | `reference-transaction` ran |
| R12 | the same: `reset --hard HEAD~1` | `post-index-change` and `reference-transaction` ran |
| R12 | the same: `clean -ffd` | nothing ran |
| R12 | each of the five again with `-c core.hooksPath=/dev/null` added | exit 0 and nothing ran, each time |
| R12 | `push --no-verify` with the kernel flags | `reference-transaction` ran |
| R13 | empty `~/.gitconfig`, push with the new pair | exit 0 and nothing ran |
| R13 | `submodule.recurse = true`, push with the new pair, with and without `.gitmodules` | exit 128, and the `core.sshCommand` script ran both times |
| R13 | `push.recurseSubmodules = on-demand`, push with the new pair | exit 128, and the `core.sshCommand` script ran |
| R13 | either setting, push with the new pair plus `-c submodule.recurse=false`, `-c push.recurseSubmodules=no`, or both | exit 0 and nothing ran, each time |
| R13 | `submodule.recurse = true`, push with the new pair to the name `origin` instead of a URL | exit 128 and nothing ran |
| R13 | `submodule.recurse = true`, `reset --hard HEAD` with the new pair | exit 0 and nothing ran |
| R14 | inside, commit on `ak/l1`. Outside, `git pack-refs --all --prune`. Inside the same box, commit again | `refs/heads/ak/` is gone, then `fatal: cannot lock ref 'HEAD': unable to create directory for .../refs/heads/ak/l1`, and `ak/l1` stays at the first commit |
| R14 | the same, but outside also runs `mkdir -p refs/heads/ak` before the second commit | the new directory has a new inode, and the second commit fails with `fatal: cannot lock ref 'HEAD': Unable to create '.../refs/heads/ak/l1.lock': Permission denied` |
| R14 | after `mkdir -p refs/heads/ak`, commit in a new box | ok |
| R14 | `git stash` | exit 1, and the change stays in the worktree |
| R14 | `git fetch origin` | exit 0, after `error: cannot lock ref 'refs/remotes/origin/HEAD': ... Permission denied` |
| R14 | `git branch foo`, then `git branch ak/foo` | `fatal: cannot lock ref 'refs/heads/foo'` with exit 128, then exit 0 |
| R15 | kernel-side, with the kernel flags: `status --porcelain --untracked-files=all --ignore-submodules=dirty` | the worker's script ran for `post-index-change`, in `wt` |
| R15 | the same: `push <origin> HEAD:refs/heads/ak/<n>` | it ran for `pre-push` and `reference-transaction` |
| R15 | the same: `fetch <origin> +refs/heads/main:refs/remotes/origin/main` | it ran for `reference-transaction` |
| R15 | the same: `reset --hard HEAD` | it ran for `post-index-change` and `reference-transaction` |
| R15 | the same, in the main checkout: `worktree add -b ak/r<n> <dir> ak/l1` | it ran for `post-checkout`, `post-index-change` and `reference-transaction`, in the new worktree |
| R15 | each of the five again with the event settings added | nothing ran, each time |
| R15 | the second repo: `push <url> HEAD:refs/heads/x<n>` with no settings | the config hook and the file hook both ran |
| R15 | the same, with `-c hook.pre-push.enabled=false` | the file hook ran |
| R15 | the same, with `-c core.hooksPath=/dev/null` | the config hook ran |
| R15 | the same, with both | nothing ran |
| R16 | N is 4, 8, 9, 10 or 11: the kernel's fetch with the kernel flags, or your commit | maintenance started. `refs/heads/ak/` stays, and there's no `packed-refs` |
| R16 | N is 12, 20, 24, 28, 32 or 200: the same | maintenance started, `refs/heads/ak/` is gone, and `packed-refs` lists every ref |
| R16 | each N: the kernel's fetch with the kernel flags plus `-c maintenance.auto=false` | maintenance didn't start, and `refs/heads/ak/` stays |
| R16 | a small repo with `ak/l1` and an empty `refs/heads/ak/.keep`: `pack-refs --all --prune`, then `fsck` | `refs/heads/ak/` stays, and `fsck` exits 8 with `refs/heads/ak/.keep: badRefName` |
| R17 | `git config user.name worker` | exit 255, `could not lock config file .../.git/config: Permission denied` |
| R17 | `git remote add up /tmp/x` | exit 128, the same error |
| R17 | `git submodule update --init`, with `sub` not registered in your checkout | exit 128, the same error |
| R17 | the same, with `sub` registered | exit 0, and the clone is at `.git/worktrees/wt/modules/sub` |
| R18 | `<start>` is the worker's head | exit 0. The worker's `post-index-change` and `reference-transaction` hooks ran in the new worktree, and so did your `post-checkout` |
| R18 | the same, plus `-c core.hooksPath=/dev/null` | exit 0 and nothing ran |
| R18 | `<start>` is `origin/main`, without the hooks setting | only your hooks ran |
| R19 | git 2.54.0, kernel-side with the doc flags: `status --porcelain`, `fetch <origin> +refs/heads/main:refs/remotes/origin/main`, `reset --hard HEAD` and `push <origin> HEAD:refs/heads/ak/<n>` | exit 0 each time, and the worker's script ran in each (1, 3, 15 and 1 times) |
| R19 | git 2.54.0, the same four with the doc flags plus per name | exit 0 and nothing ran, each time |
| R19 | git 2.56.0, the same four with the doc flags, then with the doc flags plus per name | exit 0 and nothing ran, each time |
| R20 | kernel-side with the doc flags: `status --porcelain --untracked-files=all --ignore-submodules=dirty` | exit 0, and the worker's `nbstripout.py` ran |
| R20 | the same, with the filters emptied | exit 0 and nothing ran |
| R20 | `merge-tree --write-tree origin/main HEAD` | exit 0, and the worker's `npm-merge-driver` ran |
| R20 | the same, plus `-c "merge.npm-merge-driver.driver=git merge-file %A %O %B"` | exit 0, nothing ran, and the tree matched the next row's |
| R20 | the same, with the `package-lock.json` line taken out of `info/attributes`, so git's built-in merge runs | exit 0 |
| R20 | in the main checkout, `worktree add -b ak/rv1 <dir> ak/l1`, as for a review lane | exit 0, and the worker's `smudger.py` ran |
| R20 | the same with the filters emptied | exit 0, nothing ran, and `z.dat` holds the committed bytes |
| R21 | doc: `worktree add -b ak/l1 <dir> origin/main` as `CreateWorktree` runs it, and `reset --hard HEAD` as `ResetTo` does | exit 0, and `asset.bin` has the real content each time |
| R21 | doc: `status --porcelain --untracked-files=all --ignore-submodules=dirty` after the touch | exit 0, and the worker's `nbstripout.py` ran |
| R21 | all: the same three | exit 0 each time. `asset.bin` is an LFS pointer after `worktree add` and `reset`, `status` lists ` M asset.bin`, and nothing ran |
| R21 | keep: the same three | exit 0 each time. `asset.bin` has the real content after `worktree add` and `reset`, `status` lists only `?? nbstripout.py`, and nothing ran |
| R21 | keep, with the worker's `.lfsconfig`: `reset --hard HEAD` | exit 128, `could not read Username`. git-lfs warned `These unsafe '.lfsconfig' keys were ignored` for the two transfer agent keys, `xfer.sh` didn't run, the server got `POST /lfs/objects/batch`, and the helper was asked for the server's host |
| R21 | keep, in the main checkout: `worktree add -b ak/rv <dir> ak/l2`, as for a review lane | exit 128, the same warning, and the helper was asked for the server's host |
| R21 | keep, after the worker commits `git-lfs`: `status --porcelain` after a touch, with only absolute `PATH` entries | exit 0 and nothing ran |
| R21 | the same with `.` first in `PATH` | exit 0, and the worker's `git-lfs filter-process` ran |
| R22 | `reset --hard HEAD` with the doc flags | exit 128. W got one request, K none, and the helper was asked for W's host |
| R22 | the same plus `-c lfs.url=<K>` | exit 128. Neither server got a request, and the helper was asked for K's host only. `GIT_TRACE` showed git-lfs asking the helper for K's host before it sent anything |
| R22 | `lfs push file://<origin> <head>` with the doc flags, as `pushLFS` runs it | exit 2. The helper was asked for W's host, and origin didn't get `new.bin` |
| R22 | the same plus `-c lfs.url=file://<origin> -c lfs.pushurl=file://<origin>` | exit 2. W got nothing, origin got `new.bin`, and git-lfs warned that it ignored `remote.origin.lfspushurl` |
| R23 | git 2.54.0: `push <origin> HEAD:refs/heads/t<n>` with the doc flags | exit 0, and both hooks ran |
| R23 | the same plus `-c` per name | exit 0, and `a=b` ran. Under that `-c`, `config --get-regexp '^hook\.a'` shows `hook.a` set to `b.enabled=false` |
| R23 | the same with per name through `GIT_CONFIG_COUNT` instead | exit 0 and nothing ran |
| R23 | git 2.56.0: the same three pushes | exit 0 and nothing ran, each time |
| R23 | both gits: `status --porcelain` after a touch with the doc flags, then with the filter override through `-c` | exit 0, and `f=g` ran each time |
| R23 | the same with the override through `GIT_CONFIG_COUNT` | exit 0 and nothing ran |
| R24 | git 2.54.0: the four fetches | exit 0 each time. The hook ran twice in fetches 2 and 4, and not in 1 or 3 |
| R24 | git 2.56.0: the same | exit 0 each time. The hook ran once in fetches 2 and 4, and not in 1 or 3 |
| R24 | git 2.47.3, which has no config hooks: the same | exit 0 and nothing ran, each time |

The launcher below is the final one, with R11's `socketpair()` rule.

<details>
<summary>landlock-run.py</summary>

```python
#!/usr/bin/env python3
# Throwaway Landlock launcher for docs/sandbox.md feasibility tests.
# usage: landlock-run.py [--no-unix] [--ro PATH]... [--rw PATH]... [--dev PATH]... -- CMD ARGS...
# --no-unix adds a seccomp filter that fails socket(AF_UNIX, ...) and
# socketpair() other than SOCK_STREAM or SOCK_SEQPACKET with EACCES, fails
# io_uring with ENOSYS and kills i386 and x32 calls (x86_64 only).
# Inherited sockets keep working.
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
    LD, JEQ, JGE, RET, AND = 0x20, 0x15, 0x35, 0x06, 0x54
    ALLOW, KILL = 0x7FFF0000, 0x80000000  # KILL is SECCOMP_RET_KILL_PROCESS
    EACCES, ENOSYS = 0x00050000 | 13, 0x00050000 | 38
    if os.uname().machine != "x86_64":
        sys.exit("landlock-run: no seccomp rules for " + os.uname().machine)
    prog = [
        (LD, 0, 0, 4), (JEQ, 1, 0, 0xC000003E), (RET, 0, 0, KILL),  # not x86_64 (i386 int 0x80): kill
        (LD, 0, 0, 0), (JGE, 0, 1, 0x40000000), (RET, 0, 0, KILL),  # x32 numbers: kill
        (JGE, 0, 3, 425), (JGE, 2, 0, 428), (RET, 0, 0, ENOSYS),    # io_uring_setup, _enter, _register
        (RET, 0, 0, ALLOW),                                         # unreachable
        (JEQ, 0, 2, 41),                                            # socket()
        (LD, 0, 0, 16), (JEQ, 5, 6, 1),                             # AF_UNIX: EACCES
        (JEQ, 0, 5, 53),                                            # socketpair()
        (LD, 0, 0, 24), (AND, 0, 0, 0xF),                           # type without flags
        (JEQ, 2, 0, 1), (JEQ, 1, 0, 5),                             # SOCK_STREAM, SOCK_SEQPACKET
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

<details>
<summary>sockprobe.c</summary>

```c
// Gets an AF_UNIX socket three ways (libc socket(), the i386 int 0x80 entry,
// io_uring IORING_OP_SOCKET), then connects each to argv[1] and prints what
// the listener sends.
#define _GNU_SOURCE
#include <errno.h>
#include <linux/io_uring.h>
#include <stdio.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/socket.h>
#include <sys/syscall.h>
#include <sys/un.h>
#include <unistd.h>

static void try(const char *how, int fd, const char *path) {
	if (fd < 0) { printf("%-9s socket: %s\n", how, strerror(-fd)); return; }
	struct sockaddr_un sa = {.sun_family = AF_UNIX};
	strncpy(sa.sun_path, path, sizeof sa.sun_path - 1);
	if (connect(fd, (struct sockaddr *)&sa, sizeof sa) < 0) { printf("%-9s connect: %s\n", how, strerror(errno)); return; }
	char buf[64] = {0};
	ssize_t n = read(fd, buf, sizeof buf - 1);
	if (n > 0 && buf[n - 1] == '\n') buf[n - 1] = 0;
	printf("%-9s connected, read: %s\n", how, buf);
	close(fd);
}

static int via_int80(void) {
	long r;
	__asm__ volatile("int $0x80" : "=a"(r) : "a"(359), "b"(AF_UNIX), "c"(SOCK_STREAM), "d"(0) : "memory", "r8", "r9", "r10", "r11");
	return (int)r;
}

static int via_uring(void) {
	struct io_uring_params p = {0};
	int ring = syscall(__NR_io_uring_setup, 4, &p);
	if (ring < 0) return -errno;
	char *sq = mmap(0, p.sq_off.array + p.sq_entries * sizeof(unsigned), PROT_READ | PROT_WRITE, MAP_SHARED | MAP_POPULATE, ring, IORING_OFF_SQ_RING);
	char *cq = mmap(0, p.cq_off.cqes + p.cq_entries * sizeof(struct io_uring_cqe), PROT_READ | PROT_WRITE, MAP_SHARED | MAP_POPULATE, ring, IORING_OFF_CQ_RING);
	struct io_uring_sqe *sqes = mmap(0, p.sq_entries * sizeof(struct io_uring_sqe), PROT_READ | PROT_WRITE, MAP_SHARED | MAP_POPULATE, ring, IORING_OFF_SQES);
	if (sq == MAP_FAILED || cq == MAP_FAILED || sqes == MAP_FAILED) return -errno;
	memset(&sqes[0], 0, sizeof sqes[0]);
	sqes[0].opcode = IORING_OP_SOCKET;
	sqes[0].fd = AF_UNIX;
	sqes[0].off = SOCK_STREAM;
	unsigned *tail = (unsigned *)(sq + p.sq_off.tail), mask = *(unsigned *)(sq + p.sq_off.ring_mask);
	((unsigned *)(sq + p.sq_off.array))[*tail & mask] = 0;
	__atomic_store_n(tail, *tail + 1, __ATOMIC_RELEASE);
	if (syscall(__NR_io_uring_enter, ring, 1, 1, IORING_ENTER_GETEVENTS, NULL, 0) < 0) return -errno;
	unsigned head = *(unsigned *)(cq + p.cq_off.head), cmask = *(unsigned *)(cq + p.cq_off.ring_mask);
	return ((struct io_uring_cqe *)(cq + p.cq_off.cqes))[head & cmask].res;
}

int main(int argc, char **argv) {
	if (argc < 2) return 2;
	setvbuf(stdout, NULL, _IONBF, 0);
	int fd = socket(AF_UNIX, SOCK_STREAM, 0);
	try("libc", fd < 0 ? -errno : fd, argv[1]);
	try("io_uring", via_uring(), argv[1]);
	try("int0x80", via_int80(), argv[1]);
	return 0;
}
```

</details>
