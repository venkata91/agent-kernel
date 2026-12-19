# The ak CLI

Everything the tools do is also a command. The plugin doesn't need any of them, but they're handy in scripts.

```sh
CGO_ENABLED=0 go build -o bin/ak ./cmd/ak
bin/ak version                     # ak and Claude Code versions, and whether that one is verified
bin/ak doctor                      # the same checks as check_setup
bin/ak supervise &                 # the one supervisor per AK_HOME
bin/ak submit -repo ~/src/app "Fix the flaky retry test in pkg/client"
bin/ak status                      # whether the supervisor runs, then lanes, activity, open questions, PR links
bin/ak show <lane>                 # runs, questions, findings, audit trail, attach command
bin/ak attention -wait             # block until something new needs you
bin/ak answer <lane> "use v2"      # answer a worker's question
bin/ak steer <lane> "add tests"    # new instructions for a worker ("-" reads stdin)
bin/ak cleanup <lane>              # after the work has landed
bin/ak follow <lane>               # follow a done lane's PR until it merges, or again once a closed PR is reopened (-off stops)
bin/ak catchup                     # what happened since your last catch-up
bin/ak mode away -note "if it asks which license, say MIT"
bin/ak mode present                # back, with the catch-up for the time away
bin/ak board on                    # a read-only window per live worker in tmux session ak
bin/ak checks -repo ~/src/app      # the checks this repo's lanes run, and whether they're reviewed
bin/ak checks -repo ~/src/app -set 'make ci' -review on
bin/ak lane-checks <lane> -off     # no checks for this one lane
bin/ak memory add "Write commit subjects in the imperative"
bin/ak repo add -path ~/src/app -delivery local   # register a repo; its dev lanes stay local
bin/ak repo add -origin git@github.com:o/web.git  # the kernel clones and manages it
bin/ak repo list
bin/ak repo remove web
```

`ak session-context` is the plugin's SessionStart hook: it prints the routing rule and your notes as Claude Code hook output.

The rest are `pause`, `resume`, `cancel`, `retry`, `discard`, `redrive <event>` and `events`. Each command is written to the database as an event, and the CLI waits for the supervisor's verdict. With no supervisor running it stays queued. `catchup`, `mode`, `board`, `memory` and `repo` write to the database directly and need no supervisor.

## submit

`-repo` takes a name from `ak repo list` as well as a path, and a registered repo's base and enforced delivery apply ([repos](repos.md)).

`-kind report` asks a question instead of asking for a change. `-pr N` (or the PR's URL) makes the report about a PR on the repo's origin: the lane starts at the PR's head, and the kernel writes the PR's `gh pr view` JSON, diff and review comments into the run dir's `pr/` for the worker. A submit whose task or title looks like it holds a token or private key is refused. `-deliver` picks what happens to a dev lane's branch: `pr` (the default) pushes it and opens a PR, `push` pushes it and opens nothing, `local` pushes nothing and leaves the branch in your repo, and `no-mistakes` hands it to the repo's no-mistakes gate. `ak show` says where a local branch is and prints the `git merge` that lands it.

`-follow on|off` says whether the kernel follows a `pr` lane's PR until it merges, sending review comments, red CI and conflicts back to the worker ([following a PR](internals.md#following-a-pr)). Without it the repo's setting applies, and that defaults to on.

`-check CMD` (repeatable) sets the lane's own checks, `-no-checks` runs none, and `-review` or `-no-review` overrides the repo's review setting.

`-harness agy` runs the lane's worker in Google Antigravity's `agy` instead of Claude Code, and `-harness copilot` runs it in GitHub Copilot CLI. The supervisor must have found that binary when it started (`AK_AGY`, `AK_COPILOT`), or the submit is refused. A review lane always uses Claude Code.

## checks and lane-checks

`ak checks` shows a repo's settings, with what detection finds right now, and changes them with `-set CMD` (repeatable), `-off`, `-auto` (back to detection), `-timeout MIN`, `-review on|off`, `-follow on|off` (whether the repo's new PR lanes are followed) and `-follow-rounds N` (fix rounds per PR, default 5). `ak lane-checks <lane>` takes `-set`, `-off`, `-auto` and `-review on|off|repo`.

## worker complete

Inside a worker, `ak worker complete -summary TEXT -pr-title TEXT -pr-body TEXT` reports a committed change for an initial `pr` delivery. `summary` is a status note to the kernel, not the PR description. The two PR fields become the title and description reviewers read. Write prose about what changed and why, then "Testing Done" with the exact commands run, following the write-like-me skill or `$WRITE_LIKE_ME_RULES` (default `~/write-like-me.md`).

A code follow-up may supply both PR flags to edit the description after the push, or neither to leave it alone. If a check or review rejects that completion, a retry without the flags retains any pending PR text until delivery succeeds or `-no-change` ends the round. Other deliveries, report lanes and `-no-change` refuse the PR flags. Empty text and writing-rule failures return to the worker through verification.

When the repo has a supported PR template, the worker receives its text and keeps its headings and order while filling the sections and removing HTML comments. Required heading lines keep the template's punctuation. The description check names missing or reordered `## ` headings and rejects leftover or unclosed comments outside inline code and fenced blocks. An unreadable template produces a logged warning and skips only the template check, without spending the worker's retry budget. See [the worker protocol](internals.md#the-worker-protocol) for discovery order and the gate.

## repo

`ak repo add` takes `-path DIR` (your checkout) or `-origin URL` (a clone the kernel makes), plus `-name`, `-delivery`, `-base` and `-account` (a gh login the kernel pushes and opens PRs as, for a repo gh's active account can't reach; `none` clears it). `ak repo remove NAME` deletes a kernel clone but never your checkout, and is refused while a lane of the repo isn't closed. See [repos](repos.md).

## attention and catchup

`ak attention` lists what needs you now. `ak attention -wait` blocks until something new does, or until `-timeout` (default 10m). Each answer ends with a cursor. Pass it as `-since` next time to hear only about newer items. `-json` prints the cursor and the items.

`ak catchup -since 3h` looks back from a time you name, `-keep-mark` leaves your mark where it was, and `-json` prints the brief as JSON, with `worker_words` set on items whose text may hold a worker's or reviewer's own words, as in `ak attention -json`. `ak mode` with no mode prints the current one. `ak board` with no setting prints whether the [board](internals.md#the-board) is on and what the supervisor last found keeping it.

## cleanup

The kernel runs this cleanup itself when a PR it follows merges, and leaves the lane with the reason if it refuses. `ak cleanup` passes only on a clean tree. For `pr` and `push` lanes it fetches origin and passes when the branch's head is reachable from an origin branch, or is in a merged PR's head, or its content is already in origin's base branch. Right after delivery the pushed branch is on origin, so a delivered lane passes at once. A `local` lane passes only once its work is in the base branch, locally or on origin, by ancestry or content. The content check needs git 2.38, and git 2.45 in a repo with submodules or a history with more than one merge base; on an older git cleanup says it can't tell. The ancestry and content checks against the base branch ignore replace refs and grafts. In a partial clone it also can't tell when it needs objects that aren't local. A report lane skips the landed check but is refused if the worker left changes or commits in its worktree. If the worktree is already gone, cleanup closes the lane and keeps the branch. Cleanup is also refused while the worktree has a submodule, checked out or left behind by a deinit: git won't remove one without force, and the kernel doesn't look inside it for work, so the user checks it and discards the lane. The same goes for a git repo inside an ignored directory, such as a dependency cloned there, since neither the clean-tree check nor git looks inside one. A locked worktree is refused until `git worktree unlock` is run on it. Discard removes the worktree whatever its state, lock and read-only directories included. When git still won't remove it and its `.git` looks live, or files in it can't be deleted, discard refuses at once and names the directory to remove by hand.

`cancel` stops the worker and keeps the worktree and branch, if the lane had got that far. A branch or PR a delivery already pushed or opened stays on the forge, and the reply says which.
