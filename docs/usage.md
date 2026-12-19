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
- **Adversarial review.** Set `review: "on"` and `review_models: [{"model":"gpt-6.3-astra"},{"model":"claude-opus-5.5","harness":"copilot","effort":"high"}]` on `submit_task`, `set_lane_checks` or `repo_checks`. Lane settings beat repo settings, then `AK_REVIEW_MODELS=gpt-6.3-astra,claude-opus-5.5:high`. The rotation continues until the last two distinct models (or the only model) find nothing blocking on the same head. Non-blocking findings are optional. `review_rounds` overrides the repo setting and `AK_REVIEW_ROUNDS`; with rotation its default is 4 per delivery, across worker fixes. At the cap you choose `ship anyway`, `give it N more rounds`, or `fail` through `answer_question`. Every push, including fixes on an open PR, gets checks and review first; no-change follow rounds skip review. `show_lane` lists each round's model, head, verdict and blocking count. Without rotation or a cap, the existing single-reviewer, two-return limit stays in effect.
- **Changing review settings.** On `set_lane_checks` and `repo_checks`, omit a setting to keep it, or send `review_models: []` or `review_rounds: 0` to clear that override. A lane then inherits repo defaults, and a repo inherits environment defaults (or legacy review when none are set). Cap changes apply when a running review finishes without replacing its reviewer.
- **Repos.** "Add ~/src/app to agent-kernel as app" registers your checkout, and "clone git@github.com:o/web.git for agent-kernel" has the kernel keep its own clone. After that, "fix X in app" is enough. A repo can insist on one delivery ("app only ever ships locally"), and the kernel refuses a submit that asks for another. See [repos](repos.md).
- **Memory.** Notes carry over between tasks. "Remember that the tests need Docker" saves a note for that repo, and "write prose like ~/write-like-me.md" can be one for every repo. Workers save what they learn about a repo, and the assistant asks you whether to keep each one.

More detail: [catch-up, away mode and notifications](attention.md), [checks and review](checks-and-review.md), [memory](memory.md). Every tool is also an `ak` command, see [the ak CLI](cli.md).
