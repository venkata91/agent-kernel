# Using agent-kernel from chat

## What a session looks like

Trimmed from a real Copilot CLI session against a scratch repo:

> **You:** Using agent-kernel, start a background task on /tmp/aksmoke.gPwW/repo: add a file FAREWELL.txt containing the line bye. Then wait until the work is ready and tell me the result.
>
> **Copilot:** Lane `lb68830` queued. Waiting for it to finish.
>
> **Copilot:** The background task is finished. Lane `lb68830` added `FAREWELL.txt` containing the line `bye` on branch `ak/lb68830`, and opened a PR for review: https://example.invalid/pull/2 ... agent-kernel never merges, so merging is up to you.
>
> **You:** I don't want that change after all. Throw that lane's work away, yes, I confirm.
>
> **Copilot:** I discarded lane `lb68830` and closed it. Its local worktree and local branch `ak/lb68830` are deleted. That doesn't reach anything already on the remote: the pushed branch `ak/lb68830` and the PR at https://example.invalid/pull/2 are probably still there ...

## What you can ask for

Say it in plain words. The plugin's skills map it to a tool.

- **Tasks.** "Start a task on ~/src/app to fix X" gives a dev lane that ends in a PR. "Find out why X" or "review this" gives a report lane that ends with findings and no commit. "Review PR #12" starts that report lane at the PR's head, with its description, diff and review comments already in the run dir. "No PR, just push it" or "keep it local" changes the delivery, and "ship it through no-mistakes" hands the branch to a repo's [no-mistakes](checks-and-review.md#handing-off-to-no-mistakes) gate.
- **Making it the default.** By default the assistant does reviews and fixes itself unless you ask for a worker. Say "send dev work and reviews to agent-kernel from now on" and it saves that as a user note. From then on, "review PR #12" or "fix X in ~/src/app" on a repo you have checked out goes to a lane unless you say "do it inline". "Forget that" turns it off.
- **Captain mode.** Start a session with `claude --agent agent-kernel:captain` and it delegates by default. It has the agent-kernel tools, Read, Grep, Glob and read-only Slack, Jira, Linear and Datadog tools, but no Edit, Write or Bash, so code changes, reviews and investigations go to lanes. It reads your integrations itself and puts what a task needs in the brief. See [captain mode](design/captain-mode.md).
- **Following along.** "How are my tasks going?", "anything need me?" or "tell me when it's done". Answer a worker's question in plain words, change its task while it runs ("also add tests"), pause, resume, cancel or retry it.
- **Finishing up.** "The PR merged, clean it up" removes the worktree and branch once the work has landed. "Throw it away" discards the work whether it landed or not, after confirming with you. A pushed branch or open PR stays, and it's yours to close.
- **Watching.** "How do I watch the worker?" gets the attach command for one lane. "Show all my workers in tmux" turns on the [board](internals.md#the-board): a session named `ak` on your own tmux server with a read-only window per live worker. "Turn the board off" removes it.
- **Catching up.** "Catch me up" or "what did I miss since 9?" gives a short brief of what landed, what failed and what's waiting on you, then takes open questions one at a time.
- **Away and quiet.** "I'm going afk" keeps lanes running and holds worker questions until you're back. You can leave answers for particular questions ("if it asks which license, say MIT"). "Quiet mode" means the assistant tells you only about questions, failures and finished work. "I'm back" ends either.
- **Checks before delivery.** The kernel runs the repo's tests and lint before it pushes, using commands it finds (a Makefile, `go.mod`, `package.json`, ruff or pytest config) or ones you've saved ("always run `make ci` in this repo"). "Skip checks for this one" turns them off. "Also review it" adds a review by a fresh worker that sees only the task and the change.
- **Repos.** "Add ~/src/app to agent-kernel as app" registers your checkout, and "clone git@github.com:o/web.git for agent-kernel" has the kernel keep its own clone. After that, "fix X in app" is enough. A repo can insist on one delivery ("app only ever ships locally"), and the kernel refuses a submit that asks for another. See [repos](repos.md).
- **Memory.** Notes carry over between tasks. "Remember that the tests need Docker" saves a note for that repo, and "write prose like ~/write-like-me.md" can be one for every repo. Workers save what they learn about a repo, and the assistant asks you whether to keep each one.

More detail: [catch-up, away mode and notifications](attention.md), [checks and review](checks-and-review.md), [memory](memory.md). Every tool is also an `ak` command, see [the ak CLI](cli.md).

## PR titles and descriptions

The worker writes the PR title and description for reviewers in your voice. It uses the write-like-me skill when available, otherwise `$WRITE_LIKE_ME_RULES` or `~/write-like-me.md`. Without a repository template, the description explains what changed and why in prose, followed by a "Testing Done" section with the exact commands run. The kernel adds only `Opened by agent-kernel for lane X.` at the end. Your task brief and the worker's status note stay out of it.

The supervisor passes `WRITE_LIKE_ME_RULES` to workers by default. Set it in the supervisor's environment to choose another rules file. An older session server cannot override that value or supply one when the supervisor leaves it unset.

The kernel looks for `.github/pull_request_template.md`, `.github/PULL_REQUEST_TEMPLATE.md`, `PULL_REQUEST_TEMPLATE.md`, then `docs/pull_request_template.md` in the lane's worktree, using the first match and ignoring case. When one exists, its text reaches the worker beside the PR-writing instructions. The worker keeps the template's headings and order, fills every section, and removes HTML comments.

Before checks or review, the kernel rejects empty fields, em-dashes, semicolons in prose and a description over 65536 characters including the footer. Fenced code blocks, including those nested in lists or quotes, and inline code may contain semicolons. The worker gets the reasons and rewrites within the same retry budget as failed checks. An optional review sees the title and description with the diff. After a follow-up code fix, the worker can update both fields, which the kernel edits after pushing, or leave the description alone. Pending text survives a rejected check or review even if the worker's retry omits the fields. An accepted no-change follow-up drops pending text.

With a template, the same check also requires every `## ` heading in template order and rejects leftover or unclosed `<!--` comments outside inline code and fenced blocks. Required heading lines keep the template's punctuation. Missing or reordered headings are named in the rejection so the worker can fix them. An unreadable template produces a logged warning and skips only the template check, without spending the worker's retry budget.
