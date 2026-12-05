# Development

`go test ./...` runs offline. It covers the store, lane table, lock and landed check against local bare repos, the Claude Code adapter launching a fake `claude` in real tmux, the supervisor over a stub adapter, check detection and verification end to end, delivery SIGKILLed before and after each git and gh call and then restarted, every captain tool and setup check, the memory rules, and in `cmd/ak` the real binary end to end over tmux with `demo/fake-claude` and `demo/fake-gh` plus the plugin launcher with a fake `go`.

`go test ./cmd/ak -run EndToEnd` is the quickest demo. Commits should pass `CGO_ENABLED=0 go vet ./...` and `go test ./...`.

`CGO_ENABLED=1 go test -race ./...` runs the suite under the race detector, which needs cgo and a C compiler. The `ak` binaries that the `cmd/ak` tests build get `-race` too, and their race reports go to files that fail the run, since their stderr ends up in tmux panes and logs that no test reads.

The tests' `TestMain`s call `testenv.ScrubGit`, which drops `GIT_DIR`, the other repo-local git variables and config injected through `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_n`, `GIT_CONFIG_VALUE_n` or `GIT_CONFIG_PARAMETERS`, so a hook or agent harness that sets them can't change what the tests' git does. A new test package that runs git should do the same.

CI pipes `go test -json` through `scripts/testskips`, which lists every skipped test and fails on one missing from `.github/expected-skips`. The `Race repeat` workflow runs the supervisor, captain, Claude adapter and `cmd/ak` tests under `-race -count=5` every day to catch timing flakes.

The hc backend is tested against a fake `hc`. `TestHcLive` and `TestEndToEndHc` need a real core and skip unless `AK_HC_LIVE_SESSION` and `AK_HC_LIVE_SOCKET` name one. Use a throwaway core with its own XDG dirs, never one you work in.

## Trying real Claude Code

To try real Claude Code without a GitHub repo, use a scratch repo with a local bare origin and `demo/fake-gh`:

```sh
D=$(mktemp -d)
git init -q --bare -b main $D/origin.git
git init -q -b main $D/repo && echo '# greeter' > $D/repo/README.md
git -C $D/repo add . && git -C $D/repo commit -qm init
git -C $D/repo remote add origin $D/origin.git
git -C $D/repo push -q -u origin main && git -C $D/repo remote set-head origin main
export AK_HOME=$D/home AK_GH=$PWD/demo/fake-gh FAKE_GH_DIR=$D/gh
bin/ak supervise > $D/supervise.log 2>&1 &
bin/ak submit -repo $D/repo "Add a POSIX shell script greet.sh that prints 'Hello, NAME!' ..."
```

Export the same three variables before you start Claude Code or Copilot CLI with the plugin, and the chat path runs against that scratch repo too.

The launch script unsets a parent Claude Code session's variables, so starting the supervisor from inside Claude Code is fine. A worker that inherited `CLAUDE_CODE_CHILD_SESSION` would save no transcript and couldn't `--resume`.
