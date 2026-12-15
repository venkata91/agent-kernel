# Repos

The kernel keeps a registry of the repos its lanes run on, in the `repos` table of `$AK_HOME/ak.db`. Each entry has:

- **name**: a short name, such as `app`. Letters, digits, `.`, `_` and `-`, starting with a letter or digit, and never a slash, so it can't be confused with a path.
- **path**: the top level of the checkout lanes branch from: your own checkout, or a clone the kernel made in `$AK_HOME/repos/<name>`.
- **origin**: the checkout's `origin` remote.
- **delivery**: if set, the only delivery the repo's dev lanes may use, and their default.
- **base**: the default base branch for its lanes; empty means origin's default branch.
- **account**: a `gh` login the kernel's own GitHub work for the repo runs as; empty means gh's active account. See [GitHub account](#github-account).
- **checks**: the check, review and judge settings `repo_checks` and `ak checks` save ([checks and review](checks-and-review.md)).

## Adding, listing and removing

`add_repo` (`ak repo add`) registers a repo one of two ways:

- `path`: your own checkout. The kernel only branches lane worktrees from it, as it does for any submit.
- `origin`: a git URL. The kernel clones it into `$AK_HOME/repos/<name>` and owns that clone. Lanes still fetch origin before they branch, so the clone doesn't go stale.

`name` defaults to the checkout's directory or the URL's last part (`app`, then `app-2` if that's taken). `delivery` takes `pr`, `push`, `local` or `no-mistakes`; `any` stops enforcing one. `account` takes a gh login, an Enterprise Managed User's (`mona_octo`) included; `none` goes back to gh's active account. Calling `add_repo` again with a registered path changes its name, delivery, base or account and keeps its checks.

`list_repos` (`ak repo list`) shows each repo with its settings and the lanes of it that aren't closed.

`remove_repo` (`ak repo remove NAME`) takes a repo and its saved checks out of the registry. It deletes a clone the kernel made and never touches your own checkout. It's refused while any lane of the repo isn't closed, or a submit for it is waiting: land and `cleanup_lane` each lane, or `discard_lane` it. For a kernel clone it's also refused while the clone has uncommitted changes, other worktrees, or commits no remote has.

## Submitting by name

`submit_task` and `ak submit -repo` take a registered name as well as a path. A name that's registered wins over a directory of the same name; one that isn't, with no such directory, is refused.

Whether a submit names the repo or gives its path, the registry applies:

- **base**: used when the submit gives none.
- **delivery**: when set, a dev lane that gives none gets it, and one that asks for another is refused. A report lane delivers nothing, so it's not affected.

The supervisor applies them again when it takes the submit, so a client from before the registry can't get around them.

`repo_checks` with a setting registers a repo it doesn't know yet, by path, under a name made from its directory.

## GitHub account

Set `account` when gh's active account can't reach the repo, such as an Enterprise Managed User account and a personal repo. Log the other account in first with `gh auth login`; gh keeps every login, and `gh auth status` lists them. Then:

```
ak repo add -path ~/src/app -account octocat
```

For each of the repo's lanes, the kernel runs as that login:

- every `gh` call: opening, finding and following the PR, and reading its status;
- every `git push`, `fetch` and `ls-remote` it runs to the repo's https remote, including Git LFS uploads, and the clone `add_repo` makes of an `origin` given with an `account`.

It reads the token with `gh auth token --user ACCOUNT` for each call and passes it only to that call's process: `GH_TOKEN` for gh (`GH_ENTERPRISE_TOKEN` on a GitHub Enterprise Server host), and a credential helper set for that one git call that answers only for https on the remote's host, so a `url.*.insteadOf` rewrite to another host gets no token. Your git and gh config are untouched, and the token is never written to `ak.db`, logs, events or attention text. Workers never see it: their environment and brief are the same as without an account. An ssh remote authenticates with your ssh key, so for git the account applies only to https remotes: a git call to an ssh remote reads no token, and drops your credential helpers, so a rewrite of it to https fails rather than run as your own login. gh calls still run as the account, on the real host when the ssh remote's host is an alias in your ssh config (`ssh -G`).

A submit of a pr or push lane, or a report on a PR, checks first that the login exists and can push to the repo (`gh api repos/OWNER/REPO`), and is refused with the fix if not. The supervisor checks again before it takes a submit, so one queued by an older ak is refused too. It is refused too while the running supervisor was started by an ak from before accounts, which would push and open the PR as gh's active account; restart it with this ak. A submit in a lane's worktree of a repo with an account is refused: submit to the repo. An ak from before accounts can't start supervising either while a repo with an account has an open lane, or a submit queued or dead, which a redrive would queue again. The account is kept apart from the repo's check settings in `ak.db`, so an older ak that changes those settings leaves it in place. Setting an account is refused while such a supervisor is running and the repo has an open lane or a queued submit, since it would deliver that work as gh's active account. `list_repos` and `show_lane` name the account, never the token. Leaving `account` empty keeps the kernel's calls exactly as they were.

## Moving from repos.json

Before the registry, the check settings lived in `$AK_HOME/repos.json`. The first time any `ak` command opens `ak.db`, each entry in that file becomes a registry entry named after its directory. This happens once: the file stays where it is, but the new `ak` never reads it again, and changes an older `ak` makes to it are not picked up.

After upgrading, restart any running supervisor. One started before the upgrade still reads `repos.json`, so it doesn't see settings changed after the upgrade, which live only in `ak.db`.

A `repos.json` that doesn't parse stays where it is, and the next open tries again. `repo_checks` shows the error until you fix or remove the file.
