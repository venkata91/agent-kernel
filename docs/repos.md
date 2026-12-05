# Repos

The kernel keeps a registry of the repos its lanes run on, in the `repos` table of `$AK_HOME/ak.db`. Each entry has:

- **name**: a short name, such as `app`. Letters, digits, `.`, `_` and `-`, starting with a letter or digit, and never a slash, so it can't be confused with a path.
- **path**: the top level of the checkout lanes branch from.
- **origin**: the checkout's `origin` remote.
- **checks**: the check, review and judge settings `repo_checks` and `ak checks` save ([checks and review](checks-and-review.md)).

`repo_checks` with a setting registers a repo it doesn't know yet, under a name made from its directory (`app`, then `app-2` if that's taken).

## Moving from repos.json

Before the registry, the check settings lived in `$AK_HOME/repos.json`. The first time any `ak` command opens `ak.db`, each entry in that file becomes a registry entry named after its directory, and the file is renamed `repos.json.migrated`. Nothing reads `repos.json` after that; an older `ak` that writes a new `repos.json` gets its new paths moved in on the next open, but a path already registered keeps the registry's settings.

A `repos.json` that doesn't parse stays where it is, and the next open tries again. `repo_checks` shows the error until you fix or remove the file.
