# Herdr Core instead of tmux

`AK_SESSION_BACKEND=hc` (or `ak supervise -session-backend hc`) starts new runs as Herdr Core terminals. You need `hc` on PATH or `AK_HC` pointing at it. We built and tested against hc 0.1.15. tmux stays the default. `ak mcp-captain` takes the same flag, but it only matters when that call starts the supervisor, since a running one keeps its backend.

The kernel uses a core session of its own, named `ak-` plus 8 hex digits from a hash of `AK_HOME`, and never touches your own hc core. Every hc call pins `HC_SESSION` and drops the inherited hc routing variables. The session name `default` is refused, and the kernel only lists, types into or kills terminals labelled with its own `ak.home`. The core keeps running after the supervisor exits, so workers survive a restart as they do on tmux. `AK_HC_SESSION` and `AK_HC_SOCKET` move the terminals onto another core.

If reaching that core needs environment of its own, like a lab core's XDG dirs, put it in `AK_HC_ENV` (`NAME=VALUE` entries separated by commas or newlines). The kernel adds it to its hc calls only. Workers do inherit the core's environment, though: hc starts a core with the caller's environment on first contact, and a core someone else started keeps theirs. The launch script unsets the login and multiplexer variables and turns off Claude Code's autoupdater, but anything else in the core's environment reaches the worker.

That breaks a launcher that keeps state under those dirs. In a live smoke test on 2026-12-05, a lab core's `XDG_STATE_HOME` reached `maigent-claude`, which then didn't find its running proxy and tried to start a second one on the port the first one held. The kernel doesn't strip those variables yet. Until it does, run such a launcher only on a core whose environment matches the one the launcher normally runs in, or use tmux.

Each run records which backend it started on. Restart the supervisor on the other backend and old runs are adopted or stopped through the backend that launched them, while new ones start on the new one.

`ak show <lane>` prints the attach command:

```sh
env -u HC_TERMINAL_ID -u HC_TERMINAL_SOCKET -u HC_SCOPE -u HC_SOCKET HC_SESSION=ak-1a2b3c4d hc attach ak-<lane>-<n>
```

Anything you type goes to Claude Code. Detach with ctrl+\, or add `--observe` after `attach` to watch without typing. With the same `HC_SESSION`, `hc ls` lists the kernel's terminals and `hc read <name>` prints a screen.

## Gaps

- Nudges were sent to a real core but we haven't confirmed they land. Newlines in a nudge become " - ".
- The steer message has reached a real Claude Code only on tmux.
- Login pass-through on hc has only run against the fake `hc` in the tests.
- Nothing stops the kernel's hc core. It idles after the last run until you stop it (`HC_SESSION=ak-… hc server stop`) or reboot.
- Two kernel homes sharing one core through `AK_HC_SESSION` can collide on terminal names, and the second launch fails with `name_taken`.
- After switching backends, a stray session on the old one stays until a supervisor runs there again.
- Terminals carry `herdr.space` and `herdr.tab` labels, but they live on the kernel's private core, which the Herdr app doesn't show. To see the workers in Herdr, turn on the [Herdr board](internals.md#on-herdr) with `ak board on -target herdr`. It keeps a read-only viewer of each worker on your own core, for runs on tmux and hc alike. Only viewers of runs on hc scroll back, so this backend is the one to pair with it.
