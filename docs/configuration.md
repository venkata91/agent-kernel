# Configuration

State lives in `AK_HOME` (default `~/.agent-kernel`). With the plugin, the supervisor gets your assistant's environment, so set these where you start Claude Code or Copilot CLI.

| Variable | What it does |
|---|---|
| `AK_HOME` | state directory |
| `AK_ALLOW_UNVERIFIED` | `1` launches Claude Code versions other than 2.1.332, 2.1.349 and 2.1.351, agy versions other than 1.2.0 and 1.2.1, and Copilot CLI versions other than 1.0.123-2 |
| `AK_CLAUDE` | the `claude` binary, or a launcher like `maigent-claude` ([worker login](worker-login.md)) |
| `AK_AGY` | the `agy` binary, for lanes submitted with harness `agy`. With the default, a supervisor that finds no `agy` on `PATH` runs without it |
| `AK_COPILOT` | the `copilot` binary, for lanes submitted with harness `copilot` and for judges whose repo's `judge` block names `"harness": "copilot"` ([the judge](checks-and-review.md#the-judge)). With the default, a supervisor that finds no `copilot` on `PATH` runs without it |
| `AK_GH` | the `gh` binary |
| `AK_PASS_ENV` | extra variable names to pass to workers, comma separated, names ending in `*` match a prefix |
| `AK_NOTIFY_CMD` | a command to run for each new attention item ([notifications](attention.md#notifications)) |
| `AK_MAX_LIVE` | how many lanes run at once, default 20. A review lane takes one of these. It's `ak supervise`'s default for `-max-live`, and the way to raise the cap when the plugin starts the supervisor. A value that isn't a positive whole number fails `check_setup`, so the plugin starts no supervisor. An explicit `-max-live` overrides it |
| `AK_SESSION_BACKEND` | `tmux` (default) or `hc` ([Herdr Core](hc-backend.md)) |
| `AK_BOARD_SOCKET` | the tmux server the [board](internals.md#the-board) uses, as a `tmux -L` name. Default: the one plain `tmux` reaches, your own |
| `AK_BOARD_TARGET` | where `ak board on` and `set_board` on show workers when no target is given: `tmux` or `herdr` ([on Herdr](internals.md#on-herdr)). Unset, the board keeps the target it last had, tmux at first. It is read by the `ak` or MCP server process that switches the board on |
| `AK_BOARD_HISTORY` | how many lines of a worker's past output a Herdr board viewer of a run on hc starts with in its scrollback, default 10000, 0 for none. Viewers of runs on tmux can't scroll ([on Herdr](internals.md#on-herdr)) |
| `AK_BOARD_HC_SOCKET` | the hc core socket the Herdr board uses. Default: your own core, hc session `default` |
| `AK_BIN`, `AK_SRC`, `AK_GO`, `AK_LAUNCH_WAIT` | the plugin's launcher ([setup](setup.md)) |

Workers log in the way you do. The supervisor passes them its own login variables (`ANTHROPIC_*`, cloud provider and proxy ones, and `COPILOT_GITHUB_TOKEN` for Copilot workers) through a FIFO, so the values never touch disk. See [worker login](worker-login.md).
