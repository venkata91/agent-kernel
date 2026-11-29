package captain

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

const instructions = `agent-kernel runs coding tasks for the user in the background. Each task is a lane: the kernel gives it a git worktree and branch, runs a Claude Code worker in it, and delivers the branch when the worker finishes. It never merges.

Kind is chosen per lane at submit_task: "dev" (default) for a change to the code, "report" for a question or investigation the user wants answered. A report worker reads the code, runs what it needs, and finishes with its findings; it commits nothing and nothing is pushed. Use report whenever the user asks a question, wants something explained or investigated, or wants a review, and no change made.

A dev worker that finds no change is needed finishes with its reason instead of a branch; the lane ends done with nothing delivered.

Delivery (dev lanes only) is chosen per lane at submit_task: "pr" (default) pushes the branch and opens a PR, "push" pushes the branch without a PR, "local" pushes nothing and leaves the finished branch in the repo for the user to merge, and "no-mistakes" pushes the branch to the repo's no-mistakes gate, whose own pipeline reviews and tests it, pushes it and opens the PR (the user must have run no-mistakes init in the repo; submit_task refuses it otherwise). Use push or local only when the user asks for no PR or for nothing to leave the machine, and no-mistakes only when the user asks for it ("ship it through no-mistakes"). The kernel does not follow a no-mistakes pipeline: the lane is done once the gate has the branch.

Checks (dev lanes): before delivering, the kernel runs the repo's test and lint commands in the lane's worktree. They are the lane's own if submit_task or set_lane_checks gave some, else the repo's saved ones (repo_checks), else what the kernel detects: make test and make lint targets, go vet and go test, the package.json test and lint scripts, pytest, ruff. If a check fails, the worker gets its output and fixes the work, at most twice; then the lane fails with the output. submit_task says which checks the lane will run.
- "make sure tests pass before you open the PR": submit as usual and tell the user which checks submit_task reports. If it reports no checks, ask the user for the command, then pass it in checks (or save it for the repo with repo_checks).
- "skip checks for this one": submit_task with skip_checks=true, or set_lane_checks with skip_checks=true on a lane already submitted.
- "always run X for this repo", "stop running checks in this repo": repo_checks with checks, or off=true; auto=true goes back to detection.

Review (dev lanes, off unless asked): after the checks pass, the kernel can start a second, fresh worker session that sees only the task and the change, not the first worker's session. It approves the change or sends findings back to the worker, which counts against the same two returns. It takes a worker slot and the time of a second session.
- "also review it", "have someone review it": submit_task with review="on", or set_lane_checks with review="on" on a lane already submitted.
- "review everything in this repo": repo_checks with review="on"; review="off" on a lane skips it for that lane.

Workflow:
- submit_task starts a lane for a local git checkout. It returns at once; the work runs in the background.
- needs_attention is the one call to make whenever the user asks how things are going, and before ending a turn after submitting work. It lists worker questions, blocked or failed lanes, PRs ready for review, finished reports, and messages a worker never read.
- wait_attention blocks until something new needs the user, then returns it. Call it after submitting work when the user waits for results or says they are stepping away, relay what it returns, and call it again to keep watching.
- When a worker asks a question, show it to the user and pass their reply to answer_question. Don't answer for the user unless they told you to.
- steer_lane sends the user's new instructions to a lane's worker while it runs (or to its next run).
- When a report lane finishes, relay its findings to the user (show_lane has them in full), then cleanup_lane removes its worktree.
- After the user says the work merged (the PR, or a local branch merged into the base branch), cleanup_lane removes the lane's worktree. For pr and push lanes it only checks that the branch is on origin, not that a PR merged, so never tell the user the kernel confirmed a merge. discard_lane deletes unmerged work; use it only when the user asks to throw the work away.
- check_setup says whether this machine can run lanes (binaries, harness, gh login, and whether a worker would be logged in), with a fix for each problem. Call it when the user asks to set up agent-kernel, when submit_task is refused, or when a lane fails with "worker not logged in". submit_task runs the same checks before it starts the supervisor and refuses with the fixes if one fails.
- catch_up answers "where did I leave off" or "what happened while I was away": what landed, failed or stopped since the user's last catch-up, what runs now and for how long, every open worker question with the worker's recommendation, and anything else that needs the user. Give the user a short brief, then take the open questions one at a time.
- set_mode records the user's presence. away when they step away ("I'm going afk"): questions keep their lanes parked for the user, the kernel answers nothing, and you answer one only when the user's own away instructions (recorded verbatim) answer that exact question. quiet when they want fewer interruptions: tell them only about worker questions, failures and finished work, not routine progress. present when they are back; leaving away mode returns the catch-up. Results carry a "mode:" line while away or quiet; when it says away and the user is writing to you, call set_mode present first.
Results that describe an open lane give a "next:" line saying what can be done about it now.

Memory: the kernel keeps notes between tasks in its home, never in a repo. User notes (preferences and standing rules) apply to every repo; repo notes (how to build and test it, gotchas, conventions, decisions) apply to one. Every worker's brief carries the user's notes and its repo's notes, so leave them out of the tasks you write. Follow the notes yourself too. Before your first submit_task on a repo in a conversation, call list_memory with that repo: it shows the user's notes and the repo's, and a note that says how to submit work there (a delivery mode, a base branch) decides submit_task's arguments. When the user asks you to remember something, or states a preference or rule that should outlast this task, save it with add_memory (omit repo for a user note). revise_memory corrects or merges notes; forget_memory drops one. Workers save repo notes as unreviewed: when a lane shows one, show it to the user with the lane's result, then confirm_memory or forget_memory as they say. list_memory shows the notes.`

type RepoTask struct {
	Repo  string `json:"repo" jsonschema:"path of a local git checkout with an origin remote; prefer an absolute path (a relative one resolves against the assistant's working directory)"`
	Task  string `json:"task" jsonschema:"the full task for the worker, as you would brief a colleague: goal, constraints, how to verify"`
	Title string `json:"title,omitempty" jsonschema:"PR title; default is the task's first line"`
	Kind  string `json:"kind,omitempty" jsonschema:"dev (default) to change the code; report to answer a question or investigate, with findings and no commit, push or PR"`
	Base  string `json:"base,omitempty" jsonschema:"base branch; default is origin's default branch"`
	// Delivery is checked by Service.Submit, which refuses anything else.
	Delivery   string   `json:"delivery,omitempty" jsonschema:"dev lanes only; how the finished branch is delivered: pr (default) pushes it and opens a PR; push pushes it with no PR; local pushes nothing and leaves the branch in the repo for the user to merge; no-mistakes pushes it to the repo's no-mistakes gate, whose pipeline reviews, tests, pushes and opens the PR (the repo must be set up with no-mistakes init)"`
	Checks     []string `json:"checks,omitempty" jsonschema:"dev lanes only; shell commands that must pass in the lane's worktree before delivery, in order (such as \"make test\"); default: the repo's saved checks, else detected ones"`
	SkipChecks bool     `json:"skip_checks,omitempty" jsonschema:"dev lanes only; run no checks before delivery for this lane"`
	Review     string   `json:"review,omitempty" jsonschema:"dev lanes only; on to have a fresh worker review the change before delivery, off for no review; default: the repo's setting (repo_checks), else off"`
}

type RepoChecksArg struct {
	Repo           string   `json:"repo" jsonschema:"path of a local git checkout"`
	Checks         []string `json:"checks,omitempty" jsonschema:"shell commands every lane of this repo must pass before delivery, in order; replaces detection"`
	Auto           bool     `json:"auto,omitempty" jsonschema:"drop the saved commands and the off switch, so checks are detected again"`
	Off            bool     `json:"off,omitempty" jsonschema:"run no checks for this repo's lanes"`
	TimeoutMinutes int      `json:"timeout_minutes,omitempty" jsonschema:"time limit for all the checks of one verification, in minutes (default 15)"`
	Review         string   `json:"review,omitempty" jsonschema:"on to review every dev lane of this repo with a fresh worker before delivery; off (the default) to review only lanes that ask"`
}

type LaneChecksArg struct {
	Lane       string   `json:"lane" jsonschema:"lane id"`
	Checks     []string `json:"checks,omitempty" jsonschema:"shell commands this lane must pass before delivery, in order"`
	SkipChecks bool     `json:"skip_checks,omitempty" jsonschema:"run no checks for this lane"`
	Auto       bool     `json:"auto,omitempty" jsonschema:"drop the lane's own setting: use the repo's saved checks, else detected ones"`
	Review     string   `json:"review,omitempty" jsonschema:"on or off: whether a fresh worker reviews this lane's change before delivery; repo to use the repo's setting"`
}

type LaneArg struct {
	Lane string `json:"lane" jsonschema:"lane id, such as l3fa2c1, from list_lanes or submit_task"`
}

type AnswerArg struct {
	Lane   string `json:"lane" jsonschema:"lane id whose worker asked"`
	Answer string `json:"answer" jsonschema:"the user's answer, passed to the worker verbatim"`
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
	TimeoutSeconds int `json:"timeout_seconds,omitempty" jsonschema:"how long to block when nothing is new (default 600, at most 1800)"`
}

type CatchUpArg struct {
	Since    string `json:"since,omitempty" jsonschema:"start of the catch-up: a duration back from now (3h, 2d), a time today (09:00), a date (2026-11-28), a date and time (2026-11-28 09:00) or RFC 3339. Default: the user's last catch-up, or with no earlier catch-up the last 24 hours, or while away the earlier of that and when away mode started. A since later than that default leaves the mark where it is"`
	KeepMark bool   `json:"keep_mark,omitempty" jsonschema:"don't move the user's last-seen mark to now, so the next catch-up covers this time again"`
}

type ModeArg struct {
	Mode         string `json:"mode,omitempty" jsonschema:"present (also back), away (also afk) or quiet; empty reports the current mode"`
	Instructions string `json:"instructions,omitempty" jsonschema:"away mode only: the user's own words on how to answer specific worker questions while away, recorded verbatim. Calling away again with new words replaces them"`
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
		&mcp.ServerOptions{Instructions: instructions + userNotes(c.S, c.now())})
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)}
	change := &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)}
	destroy := &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(false)}

	mcp.AddTool(srv, &mcp.Tool{Name: "submit_task", Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false)},
		Description: "Start a background task (a lane) on a local git repo. A worker does it on its own branch and worktree. For a dev lane (the default), when it is done the kernel delivers the branch by the delivery option: by default it pushes the branch and opens a PR; it never merges. For kind=report the worker investigates or answers a question and finishes with its findings; nothing is committed, pushed or opened. Returns the lane id at once; use needs_attention later for questions and results. Starts the kernel's supervisor if none is running. Before the first submit on a repo in a conversation, call list_memory with the repo: a note there may set delivery or base. The worker's brief carries those notes, so leave them out of task."},
		func(_ context.Context, _ *mcp.CallToolRequest, in RepoTask) (*mcp.CallToolResult, any, error) {
			return text(c.Submit(supervisor.Command{Repo: in.Repo, Task: in.Task, Title: in.Title, Base: in.Base, Kind: in.Kind,
				Delivery: in.Delivery, Checks: in.Checks, NoChecks: in.SkipChecks, Review: in.Review}))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "repo_checks", Annotations: change,
		Description: "Show, or change, the checks the kernel runs on a repo's dev lanes before delivery: saved commands, off, or detected (make, go, node, python), and whether a fresh worker reviews each change. With no setting it only shows them, with what detection finds now. The setting is the user's, kept in the kernel's home, not in the repo; a lane's own setting (submit_task or set_lane_checks) wins over it."},
		func(_ context.Context, _ *mcp.CallToolRequest, in RepoChecksArg) (*mcp.CallToolResult, any, error) {
			return text(RepoChecks(c.Home, in.Repo, RepoChange{Checks: in.Checks, Auto: in.Auto, Off: in.Off,
				TimeoutMinutes: in.TimeoutMinutes, Review: in.Review}))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "set_lane_checks", Annotations: change,
		Description: "Change the checks one dev lane runs before delivery: its own commands, skip_checks, or auto (the repo's), and its review (on, off, or repo). Give at most one checks setting. Works until the lane is done; checks running now are stopped and run again with the new setting, and a review running now stops if the review is turned off. A delivery running now starts over with the new setting, unless it has begun pushing; then it finishes."},
		func(_ context.Context, _ *mcp.CallToolRequest, in LaneChecksArg) (*mcp.CallToolResult, any, error) {
			return text(c.Command(supervisor.CmdSetChecks, in.Lane, supervisor.Command{Checks: in.Checks,
				NoChecks: in.SkipChecks, Auto: in.Auto, Review: in.Review}))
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
			secs := in.TimeoutSeconds
			if secs <= 0 {
				secs = 600
			}
			return text(c.WaitAttention(ctx, time.Duration(min(secs, 1800))*time.Second))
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
		Description: "Answer the open question a lane's worker asked, with the user's reply. The lane is requeued and the worker resumes its conversation with the answer."},
		func(_ context.Context, _ *mcp.CallToolRequest, in AnswerArg) (*mcp.CallToolResult, any, error) {
			return text(c.Command(supervisor.CmdAnswer, in.Lane, supervisor.Command{Answer: in.Answer}))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "steer_lane", Annotations: change,
		Description: "Send new instructions to a lane's worker without stopping it. A running worker is told at once to read them; a queued, parked, paused, failed or cancelled lane gets them in its next run's prompt, and a verifying lane only if verification sends it back. Done and closed lanes refuse them. They take precedence over the original task. show_lane says whether the worker has read them."},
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
	laneCmd(supervisor.CmdCancel, "Cancel a lane: stops its worker or its delivery. A worktree and branch it made are kept, so retry_lane can run it again. A branch or PR a stopped delivery already pushed is left for the user to close.", change)
	laneCmd(supervisor.CmdRetry, "Run a failed or cancelled lane again from its current worktree, with fresh relaunch and verify budgets.", change)
	laneCmd(supervisor.CmdCleanup, "DESTRUCTIVE: removes the lane's worktree and local branch and closes the lane. Refused unless the work is safe: for pr and push lanes, the branch is on origin or already in the base branch (it does not check that a PR merged); for local lanes, the branch is merged into the base branch. A report lane is refused only if its worktree has changes. If the worktree is already gone, the lane closes and the branch is kept. Use after the user says the work merged or they are done with it.", destroy)
	laneCmd(supervisor.CmdDiscard, "DESTRUCTIVE: deletes the lane's worktree and local branch even if the work never landed, and closes the lane. Unpushed work is lost; a pushed branch or open PR is left for the user to close. Works on queued, parked, done, failed and cancelled lanes; cancel a running lane first. Only when the user explicitly asks to throw the work away.", destroy)

	mcp.AddTool(srv, &mcp.Tool{Name: "catch_up", Annotations: change,
		Description: "Catch the user up: what landed (PRs, pushed or local branches, reports), what failed, was cancelled or stopped since the user last caught up, what is running now and for how long, every open worker question with its options and the worker's recommendation, other items that need the user (dead events, silent workers, unread steers), and questions answered meanwhile, each with what to do next. Moves the user's last-seen mark to now unless keep_mark. Use it when the user asks where they left off, what happened while they were away, or for a recap. Starts the kernel's supervisor if none is running."},
		func(_ context.Context, _ *mcp.CallToolRequest, in CatchUpArg) (*mcp.CallToolResult, any, error) {
			return text(c.CatchUpText(in.Since, in.KeepMark))
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "set_mode", Annotations: change,
		Description: "Set or report the user's presence mode, which survives supervisor restarts. away: the user stepped away; worker questions keep their lanes parked until the user answers and the kernel answers nothing. quiet: the user is here but wants to hear only about worker questions, failures and finished work, not routine progress. In both, a silent worker is kept out of the notify command and wait_attention (needs_attention and catch_up still list it). present: back to normal; leaving away mode returns the catch-up for the time away. Without mode it reports the current one."},
		func(_ context.Context, _ *mcp.CallToolRequest, in ModeArg) (*mcp.CallToolResult, any, error) {
			return text(c.SetMode(in.Mode, in.Instructions))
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
		Description: "Record the user's word that notes hold. A worker's unreviewed note becomes the repo's (unconfirmed ones are archived after 14 days), and a note it says is wrong is archived. Any note counts as confirmed today, which keeps an aging note from aging out. tier sets each one's tier, such as pinned."},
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
				ss.Log(ctx, &mcp.LoggingMessageParams{Level: "notice", Logger: "agent-kernel", Data: c.Note(it)})
			}
		}
	}
}
