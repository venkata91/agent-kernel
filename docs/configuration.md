# Configuration

State lives in `AK_HOME` (default `~/.agent-kernel`). With the plugin, the supervisor gets your assistant's environment, so set these where you start Claude Code or Copilot CLI.

| Variable | What it does |
|---|---|
| `AK_HOME` | state directory |
| `AK_ALLOW_UNVERIFIED` | `1` launches Claude Code versions other than 2.1.332, 2.1.349 and 2.1.351, agy versions other than 1.2.0 and 1.2.1, and Copilot CLI versions other than 1.0.123-2 |
| `AK_CLAUDE` | the `claude` binary, or a launcher like `maigent-claude` ([worker login](worker-login.md)) |
| `AK_HARNESS` | default harness for new lanes: `claude-code` (the kernel default), `copilot` or `agy`. `ak supervise -harness` overrides it |
| `AK_MODEL` | default model ID for new worker and review lanes, unless a per-harness variable is set |
| `AK_COPILOT_MODEL`, `AK_CLAUDE_MODEL` | default model IDs for Copilot CLI and Claude Code, over `AK_MODEL` |
| `AK_REVIEW_HARNESS`, `AK_REVIEW_MODEL` | global review overrides. Without them a review uses the reviewed lane's harness and that harness's model default, not the worker's explicit model |
| `AK_REASONING_EFFORT` | default reasoning effort for new worker and review lanes on harnesses that can select it |
| `AK_COPILOT_REASONING_EFFORT`, `AK_CLAUDE_REASONING_EFFORT` | per-harness effort defaults, over `AK_REASONING_EFFORT` |
| `AK_REVIEW_REASONING_EFFORT` | default reviewer effort, over the review harness's effort environment |
| `AK_AGY` | the `agy` binary. It can be absent only when `agy` is not the default and no custom binary was configured |
| `AK_COPILOT` | the `copilot` binary, for workers, reviews and judges on Copilot CLI. It can be absent only when Copilot is not the default and no custom binary was configured |
| `AK_GH` | the `gh` binary |
| `AK_PASS_ENV` | extra variable names to pass to workers, comma separated, names ending in `*` match a prefix |
| `AK_NOTIFY_CMD` | a command to run for each new attention item ([notifications](attention.md#notifications)) |
| `AK_MAX_LIVE` | how many lanes run at once, default 20. A review lane takes one of these. It's `ak supervise`'s default for `-max-live`, and the way to raise the cap when the plugin starts the supervisor. A value that isn't a positive whole number fails `check_setup`, so the plugin starts no supervisor. An explicit `-max-live` overrides it |
| `AK_SESSION_BACKEND` | `tmux` (default) or `hc` ([Herdr Core](hc-backend.md)) |
| `AK_BOARD_SOCKET` | the tmux server the [board](internals.md#the-board) uses, as a `tmux -L` name. Default: the one plain `tmux` reaches, your own |
| `AK_BIN`, `AK_SRC`, `AK_GO`, `AK_LAUNCH_WAIT` | the plugin's launcher ([setup](setup.md)) |

Workers log in the way you do. The supervisor passes them its own login variables (`ANTHROPIC_*`, cloud provider and proxy ones, and `COPILOT_GITHUB_TOKEN` for Copilot workers) through a FIFO, so the values never touch disk. See [worker login](worker-login.md).

## Harness and model selection

Set `AK_HARNESS=copilot` where you start your assistant to make Copilot CLI the default for workers and reviews. `check_setup` fails if the default harness's binary is missing. Claude Code need not be installed when another harness is the default.

The worker harness comes from the lane's `harness` (`ak submit -harness`), then the repo's `harness` (`add_repo` or `ak repo add -path DIR -harness copilot`), then the supervisor's global default, then `claude-code`. The model comes from the lane's `model` (`ak submit -model`), then the repo's `model` (`add_repo` or `ak repo add -path DIR -model ID`), then the selected harness's model variable, then `AK_MODEL`. With none set, the harness chooses its own model. The effective harness and model are saved on the lane, so relaunches, retries and PR follow-up rounds keep them. `show_lane` and `list_lanes` display both.

Model IDs pass through unchanged as shell-quoted arguments. For MAI Experimental on Copilot CLI, use `model: "mai-experimental-internal"` or `ak submit -harness copilot -model mai-experimental-internal "TASK"`. `agy` cannot select models, so it ignores repo and environment model defaults for workers and reviews. An explicit lane `model` or `review_model` for `agy` is refused at submit.

Reasoning effort follows the same precedence as the worker model: lane `reasoning_effort` (`ak submit -effort`), repo `reasoning_effort` (`add_repo` or `ak repo add -path DIR -effort LEVEL`), the selected harness's effort variable, then `AK_REASONING_EFFORT`. With none set, the harness keeps its own default, including Copilot's copied `effortLevel` setting. An explicit lane, repo or environment effort wins over that setting through the launch flag, without changing the shared worker home. The resolved effort is saved on the lane, survives relaunches, retries and PR follow rounds, and appears in `show_lane` and `list_lanes`.

For example, set `AK_COPILOT_MODEL=gemini-4-neon AK_COPILOT_REASONING_EFFORT=high` alongside `AK_HARNESS=copilot`. Copilot receives `--reasoning-effort LEVEL` unchanged. It accepts `none`, `minimal`, `low`, `medium`, `high`, `xhigh` and `max`, depending on the selected model. The kernel leaves validation to Copilot and includes its diagnostic in the failure reason. Claude Code receives its native `--effort LEVEL`. `agy` ignores effort defaults and refuses an explicit lane effort.

Reviewers have a separate `review_reasoning_effort` on `submit_task`, `set_lane_checks` and `repo_checks`, or `-review-effort` on `ak submit`, `ak lane-checks` and `ak checks`. Precedence is lane, repo, `AK_REVIEW_REASONING_EFFORT`, the review harness's effort variable, then `AK_REASONING_EFFORT`. A review does not inherit the worker's explicit effort. Each review lane keeps its resolved effort across runs.

Repo defaults live in the registry, not the checkout. On `add_repo` and `repo_checks`, an empty harness, model or reasoning-effort field clears that repo default so the global defaults apply again. Omitted fields keep their saved values. The CLI works the same way, for example `ak repo add -path DIR -model ""` or `ak checks -repo DIR -review-effort ""`. When switching to `agy`, clear any saved model and effort in the same call.

The supervisor's startup environment is the single source for environment defaults, including worker and reviewer harnesses, models and reasoning effort. A front end connected to a running supervisor sends only explicit lane and repo settings. Its own `AK_HARNESS`, model and effort variables do not override the supervisor's defaults. Environment changes apply to a new supervisor, so ask the user before restarting an existing one. [Review settings](checks-and-review.md#review-by-a-fresh-worker) can choose another harness or model without changing the worker.
