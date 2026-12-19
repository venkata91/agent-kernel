# Worker skills pack

Workers load no skills pack until you pin one. With no pin, a worker starts with your own Claude Code or Copilot CLI setup, and `ak show` prints `skills none`. Once you pin a tag, new dev lanes load `plugins/factory-worker` in a worker home of their own. Report and review lanes load `plugins/factory-reviewer` from the same pin when it exists. Older pins without that dir, including v0.1.0, still work. Their report and review lanes use your own setup and record `none`. Judge lanes load no pack.

## Pinning

```
ak skills pin v0.3.0
ak skills pin -repo https://github.com/you/your-fork v0.3.0
ak skills show
ak skills unpin
```

From chat, the captain tool `pin_skills` does the same, with `tag` and an optional `repo`. With no tag it reports the pin, and with `unpin: true` it clears it. The default repo is https://github.com/venkata91/software-factory-skills. A `repo` that is a local path is saved as an absolute path, since the supervisor runs git from another dir. A URL is saved as given.

A pin resolves the tag to a commit with `git ls-remote`, clones that commit to `$AK_HOME/skills/<tag>-<sha12>`, named by the tag and the first 12 characters of the commit so two versions of one tag never share a dir, and checks that `plugins/factory-worker/skills/*/SKILL.md` exists, each with a `name` and a `description`. If `plugins/factory-reviewer` exists, it must also have skills with valid frontmatter. Its absence is allowed. The pin is saved only if those checks pass. It lives in the store's meta table as `skills_pin`, with `reviewer` set to `present` or `absent`. Known worker-only pins need no clone access for report and review launches, even if the clone is missing or changed. Older pin records without that field still need the clone inspected.

An existing clone is used only if it holds the pinned commit and `git status --porcelain --ignored` shows nothing in it: no modified, untracked or ignored files. Workers load whatever is in that dir, so the kernel doesn't trust a changed clone and doesn't overwrite it either. A launch then validates only the plugin it loads. Legacy pins without reviewer metadata treat an unfinished reviewer plugin as absent, so dev, report and review lanes still launch. Reports and reviews record `none`. File access errors still refuse the launch. New pins and lanes that recorded a reviewer version require a valid plugin. A pin or a launch that uses a changed clone is refused with the dir and the files it found. Move the dir aside, and the next pin or launch that needs it clones it again.

A supervisor started by an ak from before skills would launch every worker without the pack. So a pin is refused while one is running, with advice to restart it with this ak first. Reviewer support has a separate capability: a dev-only supervisor can't accept a reviewer pin or take over while one is set, or while an open report or review lane has a recorded skills version. Pins without reviewer metadata also require this capability at takeover, since their contents are unknown. A known worker-only pin still works with a dev-only supervisor. An ak from before all skills support can't take over while any pin is set or an open lane has a skills version.

Each lane records the version it first launched with as `tag@sha`, and the repo it came from. The version is recorded with the lane's first run, so a launch that is refused records nothing and the next try reads the pin again. The kernel reads the pin again as it records the run. If the pin changed while the launch got ready, that launch is dropped, the lane stays queued, and the next launch takes the new pin, or none after an unpin. A later pin changes only lanes that launch after it. A relaunch, retry or follow-up round of an older lane keeps its version, and if its clone is gone the kernel clones that commit again from the repo the lane recorded. It fetches the commit by its sha, not the tag, so this works after the tag is deleted, as long as the repo still has the commit. The clone runs in the background: the lane stays queued until it ends, and other lanes launch meanwhile. Lanes that need the same version share one clone. Its result counts only for the lanes still waiting on it. Once no queued lane waits on a clone, by a pause or a cancel say, the clone is stopped and its result dropped, and a lane that comes back to the queue starts a new one. A clone the supervisor stops as it shuts down has no result either. Its lanes stay queued for the next supervisor. It must hold the lane's commit. If it can't be cloned, or it holds a different commit, the launch is refused with `skills <tag@sha7> unavailable`. So a pin moved to another repo whose tag has other skills doesn't load them into an older lane. `ak show` prints `skills <tag>@<sha7>` or `skills none`, and `show_lane` prints `skills: <tag>@<sha7>` or `skills: none`.

`ak skills unpin` clears the pin and leaves the clones in place. Lanes that launched with a version keep it, and lanes that launch after the unpin load no pack and show `skills: none`. Only the Copilot CLI and Claude Code adapters load a pack. A lane on another agent, such as agy, launches with no pack and records `none`. Judge lanes also record `none`. They use a constrained verdict prompt, so they don't need review skills.

## Rulings

A dev worker that makes a call the task didn't settle records it with the `ruling` tool: what it chose, why, and what it costs if wrong. The pack's implement skill does this. A worker with no tool writes a `Ruling: what - why - cost` line in its report instead. Each field is trimmed and refused when empty or too long (300 characters for what and cost, 500 for why), and a run can record 20. The same ruling twice in a run is kept once. Review, judge and report lanes can't record one. The supervisor redacts secrets in the text, as it does for other worker text, and `ak show` and `show_lane` quote each ruling with its id.

`ak ruling undo ID`, or the captain tool `undo_ruling`, marks a ruling undone. It doesn't change the lane's code. To change the call, steer the worker or retry the lane. A second undo of the same ruling is refused with the time of the first.

## Scorecard

```
ak scorecard
ak scorecard -since 7d -failures
ak scorecard -json
```

From chat, the captain tool `scorecard` takes `since` and `failures`. The scorecard groups dev lanes by the skills version they loaded, `none` for lanes with no pack, and counts lanes made since `-since`, or all of them. For each version it shows:

- first pass: lanes whose first check passed, out of lanes whose checks ran. A check that couldn't run doesn't count.
- blocking/PR: blocking findings from the review lanes of lanes with a PR, per lane with a PR. A review that asks for changes with no severities counts as one.
- rounds/merge: follow rounds per merged PR.
- questions/PR: questions the workers of lanes with a PR asked, per lane with a PR.
- rulings and undone: rulings the workers made, and how many the user undid.

The per-PR ratios count only lanes that reached a PR, on both sides of the ratio. A lane that ended without one still shows in `-failures`. A ratio with nothing to divide by shows `-`, and is `null` in `-json`, which also has the raw counts. `-failures` lists each lane that went wrong: a failed first check, blocking findings, questions or undone rulings, with their text quoted. A separate table groups report and review lanes by kind and loaded version, or `none`, with a lane count for each group and the same `since` filter. Only lanes with a recorded run count, once per lane even after retries. Queued lanes and refused first launches aren't counted. JSON exposes the groups as `lane_skills`, each with `kind`, `skills` and `lanes`.

The dev formulas and denominators are unchanged, but reviewer versions can affect `blocking/PR`. Each review lane takes the pin at its own first run, which can differ from its dev lane's version and from earlier review rounds. Compare those reviewer versions before attributing a change in blocking findings to the worker pack.

## Copilot CLI workers

A Copilot worker with a pack runs with `COPILOT_HOME=$AK_HOME/worker-home/copilot` and its lane's plugin passed with `--plugin-dir`, next to the run's hook plugin. Dev lanes load `factory-worker`. Report and review lanes load `factory-reviewer` when the pin has it, with the same `disabledSkills` and `ignoredSkillsLocations` below. Report lanes keep their PR checkout and context. The worker home is isolated from your own Copilot home, but shared between workers, so a resume finds its session. If your `COPILOT_HOME` is the worker home by another path, such as a symlink to it or in a parent, the launch is refused and your files aren't touched.

On each launch the adapter copies three keys from your `config.json` into the worker home's: `authTokens`, `loggedInUsers` and `lastLoggedInUser`. That's the login `copilot login` stores in the file. Keys the worker's Copilot wrote there itself stay. The file is written with mode 0600. A login held in the system keychain instead wasn't tried. Variable logins (`COPILOT_GITHUB_TOKEN`) and the `gh` fallback don't depend on `COPILOT_HOME`, so they work unchanged.

The worker home's `settings.json` is rebuilt on each launch. It keeps your `model`, `modelProviderId`, `effortLevel`, `contextTier`, `experimental`, `proxyUrl`, `proxyKerberosServicePrincipal`, `allowedUrls`, `deniedUrls`, `includeCoAuthoredBy` and `storeTokenPlaintext`. Your plugins, marketplaces, MCP servers and personal skills aren't copied. It also sets:

- `disabledSkills`: `customize-cloud-agent`, `github-pr-media` and `pr-stack`, the built-in skills of 1.0.126-4. No setting turns built-in skills off as a group, so a new built-in shows up until it's added here.
- `ignoredSkillsLocations`: `.github/skills`, `.agents/skills`, `.claude/skills` and `~/.agents/skills`, so the worktree's skills stay out.

We checked this on Copilot CLI 1.0.126-4 with a home seeded from a real `~/.copilot`, in a checkout that has `.github`, `.agents` and `.claude` skill dirs:

```
COPILOT_HOME=<worker home> copilot --no-auto-update --plugin-dir <pack>/plugins/factory-worker skill list
COPILOT_HOME=<worker home> copilot --no-auto-update --plugin-dir <pack>/plugins/factory-worker --allow-all-tools \
  -p "List the names of every skill you can invoke, comma separated, nothing else."
```

`skill list` showed the five plugin skills (`diagnosing-bugs`, `implement`, `pr-fix`, `simplify`, `validate`) and the three built-ins marked disabled. The `-p` run logged in and answered `diagnosing-bugs, implement, pr-fix, simplify, validate`. With an empty home and no settings, the same checkout also listed its project skills and the three built-ins.

Copilot's memory belongs to the GitHub account, not the home, so a separate `COPILOT_HOME` doesn't keep it out of a worker.

## Claude Code workers

A Claude worker with a pack runs with `CLAUDE_CONFIG_DIR=$AK_HOME/worker-home/claude` and these extra flags, using `factory-reviewer` instead of `factory-worker` for report and review lanes:

```
claude --setting-sources user --plugin-dir <pack>/plugins/factory-worker --mcp-config <run>/mcp.json --strict-mcp-config ...
```

The worker home is isolated from your own config dir, but shared between workers, the same as Copilot's. Report and review lanes get the same `--setting-sources user`, `disableBundledSkills` and login checks as dev lanes. Report lanes keep their PR checkout and context. A pin without `factory-reviewer` leaves report and review launches unchanged, with no isolated config dir or extra flags. A `CLAUDE_CONFIG_DIR` that is the worker home by another path is refused the same way.

`--setting-sources user` reads settings from the worker home and the run's `--settings` file only, so a worktree's `.claude/settings.json` and its project skills stay out. Your `CLAUDE.md`, plugins, hooks and skills live in your own config dir, so they stay out too.

On each launch the adapter writes the worker home's `settings.json` with `skipDangerousModePermissionPrompt`, `disableBundledSkills` and `"enabledPlugins": {"cc-plugin-plugin-authoring@builtin": false}`, plus your `model` if you set one. Into its `.claude.json` it copies `lastOnboardingVersion` and `customApiKeyResponses` from yours and sets `hasCompletedOnboarding`, keeping what the worker's Claude Code wrote there. Workspace trust for the worktree goes into that file, not yours.

### What the spike found

We ran Claude Code 2.1.348 by hand with a fresh `CLAUDE_CONFIG_DIR` in a checkout with a project skill, and read the skills from the `init` event of `-p --output-format stream-json --verbose`. Reruns on 2.1.349 and 2.1.351 with a one-skill pack gave the same result, except that the only built-in skill left was `doctor`.

- `--plugin-dir <pack>/plugins/factory-worker` on its own loads the pack, but next to it a fresh config dir still shows Claude Code's bundled skills and the project's skill.
- `--setting-sources user` drops the project's skills and settings. It doesn't drop the project's `CLAUDE.md`, which still loaded.
- `disableBundledSkills` plus turning off `cc-plugin-plugin-authoring@builtin` leaves the five pack skills plus `design` and `doctor`. With the seeded home and the flags above, the `init` event listed `factory-worker:diagnosing-bugs`, `factory-worker:implement`, `factory-worker:pr-fix`, `factory-worker:simplify`, `factory-worker:validate`, `design` and `doctor`, and asked for its skills the model answered with the five pack skills alone.
- A `Skill(name)` deny rule in permissions doesn't hide a skill.
- An interactive session starts with no onboarding, trust or bypass-permissions screen once `.claude.json` has the keys above and the trust entry, and `settings.json` has `skipDangerousModePermissionPrompt`. In tmux it listed the same five skills.

### Which logins reach a pinned worker

A pinned Claude worker gets your login variables as any worker does, but not your config dir. So a login held in variables works and a stored one doesn't.

| Login | Isolated config dir | How we know |
|---|---|---|
| `ANTHROPIC_AUTH_TOKEN` with `ANTHROPIC_BASE_URL` | works | tried |
| `ANTHROPIC_API_KEY` | works, with the "use this API key?" answer copied in | tried |
| `AK_CLAUDE=maigent-claude` | works, since it sets `ANTHROPIC_API_KEY` | tried |
| `CLAUDE_CODE_OAUTH_TOKEN` from `claude setup-token` | expected to work | not tried, it's a variable |
| Bedrock, Vertex, Foundry (`CLAUDE_CODE_USE_*`) | expected to work | not tried, they're variables |
| `claude /login` (`.credentials.json` or the keychain) | doesn't reach it | the refresh token rotates, so the kernel doesn't copy it |
| `apiKeyHelper` or `env` in your `settings.json` | doesn't reach it | the worker home doesn't copy those settings |

The kernel checks this before launching any lane that loads a pack, including report and review lanes. It runs `claude auth status --json` against a seeded temporary config dir with the variables a worker would get. If that reports no login, launch is refused with `worker not logged in: a lane with the skills pack runs Claude Code in a config dir of its own...`, and `ak doctor` and `check_setup` show a `worker login (skills)` failure. For the setup's adapter, that failure refuses a `submit_task` whose lane would load the pack when no supervisor is running, and warns when one is. A report submit uses the pin's recorded reviewer presence, or inspects the local clone for an older pin. With an older pin and a missing clone, the supervisor clones it again and checks login before launch. Pins without the reviewer plugin don't trigger that check for report or review lanes. Other agents' submits and other tools can still start the supervisor, which checks each launch itself. There are two fixes: a login in variables (`CLAUDE_CODE_OAUTH_TOKEN` from `claude setup-token`, an API key, a proxy token or a cloud provider), or `ak skills unpin`, after which new lanes use your stored login with no pack. Lanes that launched before the pin aren't affected.
