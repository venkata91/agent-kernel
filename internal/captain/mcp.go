package captain

import (
	"context"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

// instructions stay short: Claude Code cuts a stdio server's instructions at
// maxInstructions characters (unless CLAUDE_CODE_MAX_MCP_DESCRIPTION_LENGTH
// sets another cap), and the user's notes come after them. Details live in the
// agent-kernel skill and the tool descriptions. Go counts bytes, never fewer
// than the client's UTF-16 units.
const maxInstructions = 4096

const instructions = `Routing: use agent-kernel (submit_task) when the user wants work done in the background, in parallel or by a worker, or names agent-kernel. If the user's notes below say to send dev work or reviews to agent-kernel, that is their default: a code change, a review of a PR, branch or diff, or an investigation in a repo with a local checkout goes to submit_task, not inline work and not another review skill such as code-review. A change is a dev lane (the default kind); a review, question or investigation is kind "report". For a PR review, pass the PR as pr and name it in the task too. With that note, work inline only when the user asks for that ("do it here", "inline"). Without such a note, use agent-kernel only when asked.

agent-kernel runs each task as a lane: its own git worktree and branch, a worker on the chosen harness, and when the worker finishes and the repo's checks pass, delivery of the branch (a PR by default). It never merges. A report lane ends with findings and delivers nothing. Follow the agent-kernel skill and the "next:" line in each result.

- After submitting, call wait_attention and relay what it returns; call it again while lanes are busy. needs_attention lists what is open now. Don't poll in a loop.
- Show worker questions to the user and pass their reply to answer_question. Don't answer for the user unless they told you to.
- steer_lane passes new instructions to a lane. Relay a report's findings (show_lane has them), then cleanup_lane.
- The kernel follows a PR it opened until it merges (then it cleans up) or closes, sending the worker back for reviews, CI and conflicts. For other lanes, cleanup_lane after the user says the work merged; it checks only that the branch is on origin. discard_lane only when the user asks to throw work away.
- check_setup when the user asks about setup or submit_task is refused. catch_up for "what did I miss".
- set_mode away: questions stay parked; answer one only when the user's own away instructions answer that exact question. When a result says mode away and the user is writing, call set_mode present first.

Memory: the kernel keeps notes between tasks; every worker's brief carries the user's notes and its repo's, so leave them out of tasks. Follow the notes yourself too. Before the first submit_task on a repo in a conversation, call list_memory with that repo. When the user asks you to remember something, or states a lasting preference, save it with add_memory (no repo for a user note). Show a worker's unreviewed note to the user, then confirm_memory or forget_memory as they say.`

type RepoTask struct {
	ReviewModels []store.ReviewModel `json:"review_models,omitempty" jsonschema:"ordered adversarial reviewer rotation; each entry has model and optional harness and effort. Lane overrides repo and AK_REVIEW_MODELS"`
	ReviewRounds int                 `json:"review_rounds,omitempty" jsonschema:"total review round cap per delivery, including bounces; default 4 with rotation. At the cap ask the captain, never automatically ship or fail"`
	Repo         string              `json:"repo" jsonschema:"a registered repo's name (list_repos), or the path of a local git checkout with an origin remote; prefer an absolute path (a relative one resolves against the assistant's working directory)"`
	Task         string              `json:"task" jsonschema:"the full task for the worker, as you would brief a colleague: goal, constraints, how to verify"`
	Title        string              `json:"title,omitempty" jsonschema:"PR title; default is the task's first line"`
	Kind         string              `json:"kind,omitempty" jsonschema:"dev (default) to change the code; report to answer a question or investigate, with findings and no commit, push or PR"`
	Base         string              `json:"base,omitempty" jsonschema:"base branch; default is the registered repo's base, else origin's default branch"`
	// Delivery is checked by Service.Submit, which refuses anything else.
	Delivery              string   `json:"delivery,omitempty" jsonschema:"dev lanes only; how the finished branch is delivered: pr (default) pushes it and opens a PR; push pushes it with no PR; local pushes nothing and leaves the branch in the repo for the user to merge; no-mistakes pushes it to the repo's no-mistakes gate, whose pipeline reviews, tests, pushes and opens the PR (the repo must be set up with no-mistakes init); a registered repo may allow only one, and then it's the default"`
	Checks                []string `json:"checks,omitempty" jsonschema:"dev lanes only; shell commands that must pass in the lane's worktree before delivery, in order (such as \"make test\"); default: the repo's saved checks, else detected ones"`
	SkipChecks            bool     `json:"skip_checks,omitempty" jsonschema:"dev lanes only; run no checks before delivery for this lane"`
	Review                string   `json:"review,omitempty" jsonschema:"dev lanes only; on to have a fresh worker review the change before delivery, off for no review; default: the repo's setting (repo_checks), else off"`
	Harness               string   `json:"harness,omitempty" jsonschema:"worker harness: copilot, claude-code or agy. Default: repo harness, then AK_HARNESS or supervise -harness, then claude-code"`
	Model                 string   `json:"model,omitempty" jsonschema:"worker model ID passed unchanged, for example mai-experimental-internal on copilot. Default: repo model, then AK_COPILOT_MODEL or AK_CLAUDE_MODEL, then AK_MODEL, then harness default. agy refuses a model"`
	ReasoningEffort       string   `json:"reasoning_effort,omitempty" jsonschema:"worker reasoning effort, passed unchanged to Copilot --reasoning-effort or Claude --effort. Default: repo reasoning_effort, then AK_COPILOT_REASONING_EFFORT or AK_CLAUDE_REASONING_EFFORT, then AK_REASONING_EFFORT. Copilot levels: none, minimal, low, medium, high, xhigh, max, depending on model. agy refuses an explicit effort"`
	ReviewHarness         string   `json:"review_harness,omitempty" jsonschema:"dev lane reviewer harness. Default: repo review_harness, then AK_REVIEW_HARNESS, then worker harness. Review stays isolated from the worker conversation"`
	ReviewModel           string   `json:"review_model,omitempty" jsonschema:"reviewer model ID passed unchanged. Pick a different model from the worker for adversarial review. Default: repo review_model, then AK_REVIEW_MODEL, then review harness model environment"`
	ReviewReasoningEffort string   `json:"review_reasoning_effort,omitempty" jsonschema:"isolated reviewer reasoning effort. Default: repo review_reasoning_effort, then AK_REVIEW_REASONING_EFFORT, then reviewer harness effort environment. Does not inherit the worker's explicit effort"`
	PR                    string   `json:"pr,omitempty" jsonschema:"report lanes only; a PR on the repo's origin to review, by number or URL. The worktree starts at its head, and the kernel gives the worker its description, diff and review comments, so the worker needs no gh"`
	Follow                string   `json:"follow,omitempty" jsonschema:"pr delivery only; on or off: whether the kernel follows the PR after opening it, sending the worker back for review comments, failing checks and conflicts and cleaning up once it merges; default: the repo's setting (repo_checks), else on"`
}

type RepoChecksArg struct {
	ReviewModels          []store.ReviewModel `json:"review_models,omitempty" jsonschema:"default ordered reviewer rotation with model and optional harness and effort; overrides AK_REVIEW_MODELS. Empty list clears the override; omission leaves it unchanged"`
	ReviewRounds          *int                `json:"review_rounds,omitempty" jsonschema:"review round cap per delivery, 1 to 1000; zero clears the override and omission leaves it unchanged. At the cap the captain chooses ship anyway, more rounds, or fail"`
	ReviewReasoningEffort *string             `json:"review_reasoning_effort,omitempty" jsonschema:"default reviewer reasoning effort, over AK_REVIEW_REASONING_EFFORT and harness effort environment. A lane override wins. Empty clears the default, omission leaves it unchanged"`
	ReviewHarness         *string             `json:"review_harness,omitempty" jsonschema:"default reviewer harness: copilot, claude-code or agy. A lane override wins. Empty clears the default, omission leaves it unchanged"`
	ReviewModel           *string             `json:"review_model,omitempty" jsonschema:"default reviewer model ID, passed unchanged. A lane override wins. agy refuses a model. Empty clears the default, omission leaves it unchanged"`
	Repo                  string              `json:"repo" jsonschema:"path of a local git checkout"`
	Checks                []string            `json:"checks,omitempty" jsonschema:"shell commands every lane of this repo must pass before delivery, in order; replaces detection"`
	Auto                  bool                `json:"auto,omitempty" jsonschema:"drop the saved commands and the off switch, so checks are detected again"`
	Off                   bool                `json:"off,omitempty" jsonschema:"run no checks for this repo's lanes"`
	TimeoutMinutes        int                 `json:"timeout_minutes,omitempty" jsonschema:"time limit for all the checks of one verification, in minutes (default 15)"`
	Review                string              `json:"review,omitempty" jsonschema:"on to review every dev lane of this repo with a fresh worker before delivery; off (the default) to review only lanes that ask"`
	Follow                string              `json:"follow,omitempty" jsonschema:"on (the default) to follow each PR the kernel opens for this repo until it merges or closes; off to stop at the open PR, except for lanes that ask"`
	FollowRounds          int                 `json:"follow_rounds,omitempty" jsonschema:"how many times the kernel sends the worker back to fix a followed PR before it stops and asks the user (default 5)"`
}

type FollowArg struct {
	Lane string `json:"lane" jsonschema:"lane id, from list_lanes"`
	Off  bool   `json:"off,omitempty" jsonschema:"stop following the lane's PR instead"`
}

type RepoAddArg struct {
	ReasoningEffort *string `json:"reasoning_effort,omitempty" jsonschema:"default worker reasoning effort for this repo, over the effort environment. A lane override wins. agy cannot select effort. Empty clears the default, omission leaves it unchanged"`
	Harness         *string `json:"harness,omitempty" jsonschema:"default worker harness for this repo, over AK_HARNESS: copilot, claude-code or agy. A lane override wins. Empty clears the default, omission leaves it unchanged"`
	Model           *string `json:"model,omitempty" jsonschema:"default worker model ID for this repo, over the model environment. A lane override wins. agy refuses a model. Empty clears the default, omission leaves it unchanged"`
	Path            string  `json:"path,omitempty" jsonschema:"the user's own local checkout (with an origin remote) to register; give this or origin"`
	Origin          string  `json:"origin,omitempty" jsonschema:"a git URL the kernel clones into its home and manages; give this or path"`
	Name            string  `json:"name,omitempty" jsonschema:"short name submit_task can use instead of a path: letters, digits, '.', '_' and '-'; default: the checkout's directory or the URL's last part"`
	Delivery        string  `json:"delivery,omitempty" jsonschema:"pr, push, local or no-mistakes: the only delivery this repo's dev lanes may use, and their default; any to stop enforcing one"`
	Base            string  `json:"base,omitempty" jsonschema:"default base branch for this repo's lanes; default: origin's default branch"`
	Account         string  `json:"account,omitempty" jsonschema:"a gh login (gh auth login) the kernel pushes, opens and follows PRs as for this repo, for a repo gh's active account can't reach; none to go back to the active account"`
}

type RepoNameArg struct {
	Name string `json:"name" jsonschema:"the repo's name, from list_repos"`
}

type LaneChecksArg struct {
	ReviewModels          []store.ReviewModel `json:"review_models,omitempty" jsonschema:"ordered reviewer rotation for this lane, each with model and optional harness and effort. Empty list clears the override; omission leaves it unchanged"`
	ReviewRounds          *int                `json:"review_rounds,omitempty" jsonschema:"review round cap per delivery, 1 to 1000; overrides repo and AK_REVIEW_ROUNDS. Zero clears the override; omission leaves it unchanged. Applies to a running review without replacing its reviewer"`
	ReviewReasoningEffort *string             `json:"review_reasoning_effort,omitempty" jsonschema:"reviewer reasoning effort for this lane, over repo and global defaults. Restarts an active review. Empty clears the override, omission leaves it unchanged"`
	ReviewHarness         *string             `json:"review_harness,omitempty" jsonschema:"reviewer harness for this lane, over repo and global defaults. Empty clears the override, omission leaves it unchanged"`
	ReviewModel           *string             `json:"review_model,omitempty" jsonschema:"reviewer model ID for this lane, passed unchanged. Use a different model from the worker for adversarial review. Empty clears the override, omission leaves it unchanged"`
	Lane                  string              `json:"lane" jsonschema:"lane id"`
	Checks                []string            `json:"checks,omitempty" jsonschema:"shell commands this lane must pass before delivery, in order"`
	SkipChecks            bool                `json:"skip_checks,omitempty" jsonschema:"run no checks for this lane"`
	Auto                  bool                `json:"auto,omitempty" jsonschema:"drop the lane's own setting: use the repo's saved checks, else detected ones"`
	Review                string              `json:"review,omitempty" jsonschema:"on or off: whether a fresh worker reviews this lane's change before delivery; repo to use the repo's setting"`
}

type LaneArg struct {
	Lane string `json:"lane" jsonschema:"lane id, such as l3fa2c1, from list_lanes or submit_task"`
}

type AnswerArg struct {
	Lane   string `json:"lane" jsonschema:"lane id with an open worker or review-limit question"`
	Answer string `json:"answer" jsonschema:"the user's answer. For a review-limit question use exactly ship anyway, give it N more rounds (N from 1 to 1000), or fail"`
}

type SteerArg struct {
	Lane string `json:"lane" jsonschema:"lane id whose worker gets the message"`
	Text string `json:"text" jsonschema:"the instructions for the worker, as the user gave them; may span lines"`
}

type EventArg struct {
	Event int64 `json:"event" jsonschema:"id of a dead event, from needs_attention or recent_events"`
}

type ListArg struct {
	All bool `json:"all,omitempty" jsonschema:"also list closed lanes"`
}

type EventsArg struct {
	Status string `json:"status,omitempty" jsonschema:"only events in this status: pending, claimed, done or dead"`
	Lane   string `json:"lane,omitempty" jsonschema:"only this lane's events"`
	Limit  int    `json:"limit,omitempty" jsonschema:"how many, newest first (default 30, at most 200)"`
}

type NoArgs struct{}

type WaitArg struct {
	TimeoutSeconds int `json:"timeout_seconds,omitempty" jsonschema:"how long to block when nothing is new (default 600, at most 1740)"`
}

type CatchUpArg struct {
	Since    string `json:"since,omitempty" jsonschema:"start of the catch-up: a duration back from now (3h, 2d), a time today (09:00), a date (2026-11-28), a date and time (2026-11-28 09:00) or RFC 3339. Default: the user's last catch-up, or with no earlier catch-up the last 24 hours, or while away the earlier of that and when away mode started. A since later than that default leaves the mark where it is"`
	KeepMark bool   `json:"keep_mark,omitempty" jsonschema:"don't move the user's last-seen mark to now, so the next catch-up covers this time again"`
}

type ModeArg struct {
	Mode         string `json:"mode,omitempty" jsonschema:"present (also back), away (also afk) or quiet; empty reports the current mode"`
	Instructions string `json:"instructions,omitempty" jsonschema:"away mode only: the user's own words on how to answer specific worker questions while away, recorded verbatim. Calling away again with new words replaces them"`
}

type BoardArg struct {
	Board string `json:"board,omitempty" jsonschema:"on or off; empty reports the current setting"`
}

type SkillsArg struct {
	Tag   string `json:"tag,omitempty" jsonschema:"a tag of the skills repo to pin, such as v0.1.0; empty reports the current pin"`
	Repo  string `json:"repo,omitempty" jsonschema:"the skills repo's git URL; default https://github.com/venkata91/software-factory-skills"`
	Unpin bool   `json:"unpin,omitempty" jsonschema:"clear the pin instead, so lanes that launch from now on load no skills pack. It takes no tag or repo"`
}

type ScorecardArg struct {
	Since    string `json:"since,omitempty" jsonschema:"score only lanes created since: a duration back from now (3h, 2d), a time today (09:00), a date (2026-11-28), a date and time (2026-11-28 09:00) or RFC 3339. Default: all time"`
	Failures bool   `json:"failures,omitempty" jsonschema:"also list the lanes that went wrong, with their blocking findings, questions and undone rulings"`
}

type RulingArg struct {
	ID int64 `json:"id" jsonschema:"the ruling's id, as show_lane lists it"`
}

type MemoryListArg struct {
	Repo     string `json:"repo,omitempty" jsonschema:"a local checkout's path, or a repo key list_memory shows: list that repo's notes in full. Omit for the user's notes and a line per repo"`
	Archived bool   `json:"archived,omitempty" jsonschema:"also list archived notes, newest first, with why each was archived"`
}

const tierDoc = "pinned never ages (the default for user notes); aging is archived after 90 days no worker or user confirms it (the default for repo notes); perishable is for a fact that stops holding at a known point, named in until, and is archived 7 days after it was saved, confirmed or used, whichever is latest; the kernel doesn't check until"

type MemoryAddArg struct {
	Text  string `json:"text" jsonschema:"the note: one fact or rule, in a sentence or two, worded for a reader who knows nothing of this conversation"`
	Repo  string `json:"repo,omitempty" jsonschema:"for a note about one repo: its local checkout's path or its key from list_memory. Omit for a note about the user, which applies to every repo"`
	Tier  string `json:"tier,omitempty" jsonschema:"pinned, aging or perishable; see add_memory"`
	Until string `json:"until,omitempty" jsonschema:"for a perishable note: when it stops holding, such as 'PR 42 merges'. A label: the kernel doesn't check it, and archives the note 7 days after it was saved, confirmed or used"`
}

type MemoryForgetArg struct {
	IDs    []int64 `json:"ids" jsonschema:"note ids, from list_memory"`
	Reason string  `json:"reason,omitempty" jsonschema:"why, kept with the archived note"`
}

type MemoryConfirmArg struct {
	IDs  []int64 `json:"ids" jsonschema:"note ids, from list_memory or a lane's memory lines"`
	Tier string  `json:"tier,omitempty" jsonschema:"set this tier on each: pinned, aging or perishable (a perishable one needs until, so set it through revise_memory)"`
}

type MemoryReviseArg struct {
	IDs   []int64 `json:"ids" jsonschema:"the notes to replace, all in one scope: one id to correct a note, several to merge them"`
	Text  string  `json:"text" jsonschema:"the replacement note"`
	Tier  string  `json:"tier,omitempty" jsonschema:"pinned, aging or perishable; default is the strongest of the replaced notes' tiers"`
	Until string  `json:"until,omitempty" jsonschema:"for a perishable note: when it stops holding. A label: the kernel doesn't check it, and archives the note 7 days after it was saved, confirmed or used"`
}

type SetupArg struct {
	Live bool `json:"live,omitempty" jsonschema:"also send the worker harness one tiny test prompt (one small model call) to prove the login works"`
}

func text(s string, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return nil, nil, err // the SDK returns it as a tool error the model can read
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}, nil, nil
}

func ptr(b bool) *bool { return &b }

// NewServer returns the captain MCP server. Unlike the worker server it needs
// no token: it speaks for the user who runs it.
func NewServer(c *Service, version string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "agent-kernel", Version: version},
		&mcp.ServerOptions{Instructions: instructions + userNotes(c.S, c.now(), maxInstructions-len(instructions), "this server started")})
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)}
	change := &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)}
	destroy := &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(false)}

	mcp.AddTool(srv, &mcp.Tool{Name: "submit_task", Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false)},
		Description: "Start a background task (a lane) on a local git repo. A worker does it on its own branch and worktree. harness, model and reasoning_effort select its launch settings over repo and environment defaults. Environment defaults come from the supervisor, not a connected front end. review_harness, review_model and review_reasoning_effort select an isolated reviewer independently. For a dev lane (the default), when it is done the kernel delivers the branch by the delivery option: by default it pushes the branch and opens a PR. It never merges. For kind=report the worker investigates or answers a question and finishes with its findings. Nothing is committed, pushed or opened. Returns the lane id at once. Use needs_attention later for questions and results. Starts the kernel's supervisor if none is running. Before the first submit on a repo in a conversation, call list_memory with the repo: a note there may set delivery or base. The worker's brief carries those notes, so leave them out of task."},
		func(_ context.Context, _ *mcp.CallToolRequest, in RepoTask) (*mcp.CallToolResult, any, error) {
			pr, err := supervisor.ParsePR(in.PR, supervisor.RepoDir(c.S.DB, in.Repo))
			if err != nil {
				return text("", err)
			}
			return text(c.Submit(supervisor.Command{Repo: in.Repo, Task: in.Task, Title: in.Title, Base: in.Base, Kind: in.Kind,
				Delivery: in.Delivery, Checks: in.Checks, NoChecks: in.SkipChecks, Review: in.Review, Harness: in.Harness, PR: pr,
				Follow: in.Follow, Model: in.Model, ReviewHarness: in.ReviewHarness, ReviewModel: in.ReviewModel,
				ReasoningEffort: in.ReasoningEffort, ReviewReasoningEffort: in.ReviewReasoningEffort,
				ReviewModels: in.ReviewModels, ReviewRounds: in.ReviewRounds}))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "repo_checks", Annotations: change,
		Description: "Show, or change, the checks the kernel runs on a repo's dev lanes before delivery: saved commands, off, or detected (make, go, node, python), whether a fresh worker reviews each change, and whether the kernel follows the PRs it opens and for how many fix rounds. review_harness, review_model and review_reasoning_effort set reviewer defaults. With no setting it only shows them, with what detection finds now. The setting is the user's, kept in the kernel's home, not in the repo. A lane's own setting (submit_task or set_lane_checks) wins over it."},
		func(_ context.Context, _ *mcp.CallToolRequest, in RepoChecksArg) (*mcp.CallToolResult, any, error) {
			ch := RepoChange{Checks: in.Checks, Auto: in.Auto, Off: in.Off,
				TimeoutMinutes: in.TimeoutMinutes, Review: in.Review, Follow: in.Follow, FollowRounds: in.FollowRounds,
				ReviewReasoningEffort: in.ReviewReasoningEffort,
				ReviewHarness:         in.ReviewHarness, ReviewModel: in.ReviewModel, ReviewModels: in.ReviewModels}
			if in.ReviewRounds != nil {
				ch.ReviewRounds, ch.ReviewRoundsSet = *in.ReviewRounds, true
			}
			return text(RepoChecks(c.S, c.Home, c.now(), in.Repo, ch))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "add_repo", Annotations: change,
		Description: "Register a repo so submit_task can name it: the user's own checkout by path, or a git URL by origin, which the kernel clones into its home and manages. delivery enforces one delivery for every dev lane of the repo (a submit asking for another is refused). base sets its lanes' default base branch. account names a gh login the kernel's pushes and PR calls for the repo run as. harness, model and reasoning_effort set worker defaults over the global environment, and lane overrides win. With the path of a repo already registered, it updates settings and keeps the repo's checks. Use when the user asks to add, register or clone a repo for agent-kernel."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in RepoAddArg) (*mcp.CallToolResult, any, error) {
			return text(c.AddRepo(ctx, RepoAdd{Name: in.Name, Path: in.Path, Origin: in.Origin, Delivery: in.Delivery,
				Base: in.Base, Account: in.Account, Harness: in.Harness, Model: in.Model, ReasoningEffort: in.ReasoningEffort}))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_repos", Annotations: readOnly,
		Description: "List the repos the kernel knows: each one's name, path (the user's checkout or the kernel's clone), origin, enforced delivery, base branch, GitHub account, checks, and lanes not yet closed. submit_task takes a name from here as its repo."},
		func(_ context.Context, _ *mcp.CallToolRequest, _ NoArgs) (*mcp.CallToolResult, any, error) {
			return text(c.ListRepos())
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "remove_repo", Annotations: destroy,
		Description: "DESTRUCTIVE: takes a repo out of the registry with its saved checks. A clone the kernel made is deleted; the user's own checkout is left alone. Refused while any lane of the repo isn't closed (land and cleanup_lane it, or discard_lane it) or a submit for it is waiting, and for a kernel clone that holds uncommitted changes, other worktrees or commits no remote has. Only when the user asks to remove the repo."},
		func(_ context.Context, _ *mcp.CallToolRequest, in RepoNameArg) (*mcp.CallToolResult, any, error) {
			return text(c.RemoveRepo(in.Name))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "set_lane_checks", Annotations: change,
		Description: "Change the checks one dev lane runs before delivery: its own commands, skip_checks, or auto (the repo's), and its review (on, off, or repo). review_harness, review_model and review_reasoning_effort override repo and global defaults for the isolated reviewer. Give an empty value to clear one of these overrides, or omit it to leave it unchanged. Choose a different model from the worker for adversarial review. Give at most one checks setting. Works until the lane is done. Checks running now restart with new settings. A review stops when turned off, or restarts when its harness, model or reasoning effort changes. A delivery starts over unless it has begun pushing, in which case it finishes."},
		func(_ context.Context, _ *mcp.CallToolRequest, in LaneChecksArg) (*mcp.CallToolResult, any, error) {
			cmd := supervisor.Command{Checks: in.Checks, NoChecks: in.SkipChecks, Auto: in.Auto, Review: in.Review,
				ReviewModels: in.ReviewModels}
			if in.ReviewRounds != nil {
				cmd.ReviewRounds, cmd.ReviewRoundsSet = *in.ReviewRounds, true
			}
			if in.ReviewHarness != nil {
				cmd.ReviewHarness, cmd.ReviewHarnessSet = *in.ReviewHarness, true
			}
			if in.ReviewModel != nil {
				cmd.ReviewModel, cmd.ReviewModelSet = *in.ReviewModel, true
			}
			if in.ReviewReasoningEffort != nil {
				cmd.ReviewReasoningEffort, cmd.ReviewReasoningEffortSet = *in.ReviewReasoningEffort, true
			}
			return text(c.Command(supervisor.CmdSetChecks, in.Lane, cmd))
		})
	// The tools that start a supervisor if none runs can launch queued
	// workers, so they are not read-only.
	mcp.AddTool(srv, &mcp.Tool{Name: "needs_attention", Annotations: change,
		Description: "What needs the user now: questions from workers, blocked, stale or failed lanes, PRs ready for review, finished reports, silent workers, steer messages a worker never read, and dead events, each with what to do next. Call it when the user asks how their tasks are going, and before ending a turn after submitting work. Starts the kernel's supervisor if none is running."},
		func(_ context.Context, _ *mcp.CallToolRequest, _ NoArgs) (*mcp.CallToolResult, any, error) {
			return text(c.Attention())
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "wait_attention", Annotations: change,
		Description: "Block until something new needs the user (a worker question, a blocked, stale or failed lane, a PR ready for review, a finished report, a silent worker, a steer message the worker never read, or a dead event), or until timeout_seconds pass, and return the new items with what to do next. The first call returns every open item the supervisor has recorded (a paused lane is no news, so only needs_attention lists it); later calls return only items not shown yet. Call it after submitting work when the user waits for results or says they are stepping away. Starts the kernel's supervisor if none is running."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in WaitArg) (*mcp.CallToolResult, any, error) {
			return text(c.WaitAttention(ctx, waitFor(in.TimeoutSeconds)))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_lanes", Annotations: change,
		Description: "List all lanes (tasks) with state, worker activity, open questions, PR links and the next step for each. Closed lanes are hidden unless all=true. Starts the kernel's supervisor if none is running."},
		func(_ context.Context, _ *mcp.CallToolRequest, in ListArg) (*mcp.CallToolResult, any, error) {
			return text(c.Lanes(in.All))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "show_lane", Annotations: readOnly,
		Description: "Details of one lane: task, branch, worktree, PR or report findings in full, every run, every question and answer, recent history, and the terminal command to watch its worker live."},
		func(_ context.Context, _ *mcp.CallToolRequest, in LaneArg) (*mcp.CallToolResult, any, error) {
			return text(c.Show(in.Lane))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "answer_question", Annotations: change,
		Description: "Answer a lane's open question with the user's reply. Worker questions requeue the worker. At the kernel's review limit, use ship anyway, give it N more rounds, or fail; only the captain can make that call."},
		func(_ context.Context, _ *mcp.CallToolRequest, in AnswerArg) (*mcp.CallToolResult, any, error) {
			return text(c.Command(supervisor.CmdAnswer, in.Lane, supervisor.Command{Answer: in.Answer}))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "steer_lane", Annotations: change,
		Description: "Send new instructions to a lane's worker without stopping it. A running worker is told at once to read them; a queued, parked, paused, failed or cancelled lane gets them in its next run's prompt, and a verifying lane only if verification sends it back. A lane following its PR sends the worker back to the PR with them. Done and closed lanes refuse them. They take precedence over the original task. show_lane says whether the worker has read them."},
		func(_ context.Context, _ *mcp.CallToolRequest, in SteerArg) (*mcp.CallToolResult, any, error) {
			return text(c.Command(supervisor.CmdSteer, in.Lane, supervisor.Command{Text: in.Text}))
		})

	laneCmd := func(kind, desc string, ann *mcp.ToolAnnotations) {
		mcp.AddTool(srv, &mcp.Tool{Name: kind + "_lane", Description: desc, Annotations: ann},
			func(_ context.Context, _ *mcp.CallToolRequest, in LaneArg) (*mcp.CallToolResult, any, error) {
				return text(c.Command(kind, in.Lane, supervisor.Command{}))
			})
	}
	laneCmd(supervisor.CmdPause, "Pause a queued or running lane: stops its worker and keeps the worktree. resume_lane continues it.", change)
	laneCmd(supervisor.CmdResume, "Resume a parked lane (paused, blocked or stale) so a worker picks it up again. An unanswered question is withdrawn; use answer_question to answer it instead.", change)
	laneCmd(supervisor.CmdCancel, "Cancel a lane: stops its worker or its delivery. A worktree and branch it made are kept, so retry_lane can run it again. A branch or PR its delivery already pushed or opened, even one that failed since, is left for the user to close, and the reply says which.", change)
	laneCmd(supervisor.CmdRetry, "Run a failed or cancelled lane again from its current worktree, with fresh relaunch and verify budgets.", change)
	laneCmd(supervisor.CmdCleanup, "DESTRUCTIVE: removes the lane's worktree and local branch and closes the lane. Refused unless the work is safe: for pr and push lanes, the branch is on origin or already in the base branch (it does not check that a PR merged; the kernel cleans up a followed PR's lane itself once it merges); for local lanes, the branch is merged into the base branch. A report lane is refused if its worktree has changes. A worktree with a submodule is refused too: once the user has checked the submodule holds nothing needed, discard the lane. If the worktree is already gone, the lane closes and the branch is kept. Use after the user says the work merged or they are done with it.", destroy)
	laneCmd(supervisor.CmdDiscard, "DESTRUCTIVE: deletes the lane's worktree and local branch even if the work never landed, and closes the lane. Unpushed work is lost; a pushed branch or open PR is left for the user to close. Works on queued, parked, done, failed and cancelled lanes; cancel a running lane first. Only when the user explicitly asks to throw the work away.", destroy)

	mcp.AddTool(srv, &mcp.Tool{Name: "follow_lane", Annotations: change,
		Description: "Start following a lane's PR: the kernel reads it every few minutes, sends the same worker back for new review comments, a failing check or a conflict, pushes each fix after the usual checks, and cleans up the worktree once the PR merges. It never merges. For a done PR lane delivered before following existed or with it off, or whose PR was closed and has been reopened (comments already on the PR count as seen), or one the kernel stopped acting on after its round limit (a fresh limit). off stops following and leaves the lane done."},
		func(_ context.Context, _ *mcp.CallToolRequest, in FollowArg) (*mcp.CallToolResult, any, error) {
			f := devlane.FollowOn
			if in.Off {
				f = devlane.FollowOff
			}
			return text(c.Command(supervisor.CmdFollow, in.Lane, supervisor.Command{Follow: f}))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "catch_up", Annotations: change,
		Description: "Catch the user up: what landed (PRs, pushed or local branches, reports), what failed, was cancelled or stopped since the user last caught up, what is running now and for how long, every open worker question with its options and the worker's recommendation, other items that need the user (dead events, silent workers, unread steers), questions answered meanwhile (by the user or the kernel's judge), the judge's decisions and problems workers noticed outside their tasks, each with what to do next. Moves the user's last-seen mark to now unless keep_mark. Use it when the user asks where they left off, what happened while they were away, or for a recap. Starts the kernel's supervisor if none is running."},
		func(_ context.Context, _ *mcp.CallToolRequest, in CatchUpArg) (*mcp.CallToolResult, any, error) {
			return text(c.CatchUpText(in.Since, in.KeepMark))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "set_mode", Annotations: change,
		Description: "Set or report the user's presence mode, which survives supervisor restarts. away: the user stepped away; worker questions keep their lanes parked until the user answers, except that in a repo whose judge config gives worker_question a model tier, the kernel's judge may answer with one of the worker's own options when it's confident and the question trips none of the kernel's safety keywords. quiet: the user is here but wants to hear only about worker questions, failures and finished work, not routine progress. In both, a silent worker is kept out of the notify command and wait_attention (needs_attention and catch_up still list it). present: back to normal; leaving away mode returns the catch-up for the time away. Without mode it reports the current one."},
		func(_ context.Context, _ *mcp.CallToolRequest, in ModeArg) (*mcp.CallToolResult, any, error) {
			return text(c.SetMode(in.Mode, in.Instructions))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "set_board", Annotations: change,
		Description: "Turn the board on or off, or report it. The board is a tmux session named ak on the user's own tmux server with one read-only window per live worker (tmux backend only), so the user can glance at every worker at once; it survives supervisor restarts. Off by default. Without board it reports the setting and what the supervisor last found."},
		func(_ context.Context, _ *mcp.CallToolRequest, in BoardArg) (*mcp.CallToolResult, any, error) {
			return text(c.SetBoard(in.Board))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "pin_skills", Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false)},
		Description: "Pin a version of the skills pack workers load, or report the pin. Off by default: with no pin, workers launch with no pack. Pinning clones the tag into the kernel's home once and refuses a tag without plugins/factory-worker/skills. Each lane keeps the version it first launched with, so a new pin or an unpin changes only lanes that launch after it. With unpin it clears the pin, and new lanes go back to no pack. Only when the user asks to pin, change or unpin the skills version."},
		func(_ context.Context, _ *mcp.CallToolRequest, in SkillsArg) (*mcp.CallToolResult, any, error) {
			if in.Unpin {
				if in.Tag != "" || in.Repo != "" {
					return text("", fmt.Errorf("unpin takes no tag or repo"))
				}
				return text(c.UnpinSkills())
			}
			return text(c.PinSkills(in.Tag, in.Repo))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "scorecard", Annotations: readOnly,
		Description: "Score the dev lanes by the skills version they loaded (none for no pack): lanes, the share whose checks passed the first time, blocking review findings per PR, follow rounds per merged PR, questions per PR, and rulings made and undone. The per-PR ratios count only lanes that reached a PR. failures still lists a lane without one. A ratio is - when there was nothing to divide by. Use it when the user asks how a skills version is doing or to compare versions."},
		func(_ context.Context, _ *mcp.CallToolRequest, in ScorecardArg) (*mcp.CallToolResult, any, error) {
			return text(c.ScorecardText(in.Since, in.Failures))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "undo_ruling", Annotations: change,
		Description: "Mark a worker's ruling undone: a call it made on its own that the user says was wrong. show_lane lists a lane's rulings with their ids. It changes no code, so to change the work, steer or retry the lane. The scorecard counts undone rulings. Only when the user says a ruling was wrong."},
		func(_ context.Context, _ *mcp.CallToolRequest, in RulingArg) (*mcp.CallToolResult, any, error) {
			return text(c.UndoRuling(in.ID))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "check_setup", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		Description: "Check that agent-kernel can run lanes here: the ak binary, AK_HOME, git, gh and its login, the session backend (tmux), the Claude Code version, the supervisor, and whether a worker would be logged in. Each problem comes with a fix; relay every FAIL and warn line with its fix to the user. Use it when the user asks to set up or check agent-kernel, when submit_task is refused, and when a lane fails with \"worker not logged in\"."},
		func(_ context.Context, _ *mcp.CallToolRequest, in SetupArg) (*mcp.CallToolResult, any, error) {
			return text(c.CheckSetup(in.Live))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "redrive_event", Annotations: change,
		Description: "Requeue a dead event (one the supervisor gave up on after repeated errors) once its cause is fixed."},
		func(_ context.Context, _ *mcp.CallToolRequest, in EventArg) (*mcp.CallToolResult, any, error) {
			return text(c.Command(supervisor.CmdRedrive, "", supervisor.Command{Event: in.Event}))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "recent_events", Annotations: readOnly,
		Description: "Raw kernel event log, newest first: captain commands, worker reports, hooks and timers with their results. For debugging; needs_attention and show_lane are better summaries."},
		func(_ context.Context, _ *mcp.CallToolRequest, in EventsArg) (*mcp.CallToolResult, any, error) {
			return text(c.Events(in.Status, in.Lane, in.Limit))
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "list_memory", Annotations: readOnly,
		Description: "List the notes agent-kernel keeps between tasks: the user's (every worker gets them, and you should follow them too) and, with repo, that repo's, including unreviewed notes workers saved. Each note has an id the other memory tools take. Notes that aged out are shown as archived, as a worker's launch would leave them; listing changes nothing."},
		func(_ context.Context, _ *mcp.CallToolRequest, in MemoryListArg) (*mcp.CallToolResult, any, error) {
			return text(c.ListMemory(in.Repo, in.Archived))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "add_memory", Annotations: change,
		Description: "Save a note for later tasks, at the user's word: when they ask you to remember something, or state a preference or rule that should outlast this task. Without repo it is a user note: every worker on any repo gets it, and you follow it too. With repo it is about that repo: how to build or test it, a gotcha, a convention, a decision. Text that matches a note already kept confirms that note instead. Tiers: " + tierDoc + ". Each scope has a size budget; when it is full the least recently confirmed notes that aren't pinned are archived, and if pinned notes alone fill it the note is refused. Never save a secret."},
		func(_ context.Context, _ *mcp.CallToolRequest, in MemoryAddArg) (*mcp.CallToolResult, any, error) {
			return text(c.AddMemory(in.Repo, in.Text, in.Tier, in.Until))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "confirm_memory", Annotations: change,
		Description: "Record the user's word that notes hold. A worker's unreviewed note becomes the repo's (unconfirmed ones are archived after 14 days, 7 for one with an until), and a note it says is wrong is archived. Any note counts as confirmed today, which keeps an aging note from aging out. tier sets each one's tier, such as pinned."},
		func(_ context.Context, _ *mcp.CallToolRequest, in MemoryConfirmArg) (*mcp.CallToolResult, any, error) {
			return text(c.ConfirmMemory(in.IDs, in.Tier))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "forget_memory", Annotations: change,
		Description: "Archive notes the user says are wrong or no longer wanted; later workers stop seeing them. Nothing is deleted: list_memory with archived shows them, with the reason."},
		func(_ context.Context, _ *mcp.CallToolRequest, in MemoryForgetArg) (*mcp.CallToolResult, any, error) {
			return text(c.ForgetMemory(in.IDs, in.Reason))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "revise_memory", Annotations: change,
		Description: "Replace notes with one new note: one id corrects a note, several merge near-duplicates or related notes into one. The new note is the user's and active, keeps the replaced notes' confirmations, and the old ones are archived as replaced by it. All ids must be in one scope (the user's, or one repo's)."},
		func(_ context.Context, _ *mcp.CallToolRequest, in MemoryReviseArg) (*mcp.CallToolResult, any, error) {
			return text(c.ReviseMemory(in.IDs, in.Text, in.Tier, in.Until))
		})
	return srv
}

// Serve runs the captain MCP server on stdin and stdout.
func Serve(ctx context.Context, c *Service, version string) error {
	srv := NewServer(c, version)
	go pushLogs(ctx, srv, c, 5*time.Second)
	return srv.Run(ctx, &mcp.StdioTransport{})
}

// notice is an item as a log message carries it. A client may show log
// messages to the model unquoted, so it holds no worker text, nor a next step
// built from one; needs_attention has both, quoted.
func notice(it supervisor.AttentionItem) supervisor.Note {
	n := it.Note()
	n.Next, n.UnreviewedMemory = "", nil
	switch {
	case it.Kind == supervisor.AttnDead:
		n.Text, n.WorkerWords = fmt.Sprintf("event %d %s went dead; needs_attention shows it", it.Event.ID, it.Event.Type), false
	case it.Judge != nil && n.WorkerWords:
		n.Text, n.WorkerWords = it.Judge.Lead+"; needs_attention quotes the forge's text", false
	case n.WorkerWords:
		n.Text, n.WorkerWords = it.Kind+" on lane "+n.Lane+"; needs_attention shows it", false
	}
	return n
}

// pushLogs sends each attention item recorded from now on to connected
// clients as a log message. Clients that never set a log level get nothing,
// so wait_attention stays the dependable path.
func pushLogs(ctx context.Context, srv *mcp.Server, c *Service, every time.Duration) {
	cursor, _ := store.MaxAttention(c.S.DB)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		items, next, err := c.newAttention(cursor)
		if err != nil {
			continue
		}
		cursor = next
		for _, it := range items {
			for ss := range srv.Sessions() {
				ss.Log(ctx, &mcp.LoggingMessageParams{Level: "notice", Logger: "agent-kernel", Data: notice(it)})
			}
		}
	}
}

// maxWait stays under Claude Code's default 30-minute idle timeout for a
// stdio tool call, which a wait that sends nothing would otherwise race.
const maxWait = 29 * time.Minute

// waitFor is wait_attention's timeout for timeout_seconds secs.
func waitFor(secs int) time.Duration {
	switch {
	case secs <= 0:
		return 10 * time.Minute
	case secs >= int(maxWait/time.Second):
		return maxWait
	}
	return time.Duration(secs) * time.Second
}
