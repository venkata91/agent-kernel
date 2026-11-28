package devlane

import (
	"fmt"
	"strings"

	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// afterComplete tells the worker what the kernel does with its branch, so it
// is never promised a PR the lane will not open.
var afterComplete = map[string]string{
	DeliverPR:    "After you report complete, the kernel checks the branch, pushes it and opens the PR.",
	DeliverPush:  "After you report complete, the kernel checks the branch and pushes it. No PR is opened.",
	DeliverLocal: "After you report complete, the kernel checks the branch and leaves it here for the captain to merge. Nothing is pushed and no PR is opened.",
}

// Brief is the prompt a worker starts with, written for the lane's kind.
// answered carries the captain's answers to earlier questions, messages the
// captain's messages no worker has acknowledged, and the lane's Feedback the
// reason the kernel returned the last attempt.
func Brief(l *store.Lane, incarnation int, answered []store.Decision, messages []store.Message) string {
	var b strings.Builder
	report := l.Pack == lane.KindReport
	if report {
		fmt.Fprintf(&b, "You are a worker run by agent-kernel, asked for findings rather than a change. Lane %s, run %d.\n\n", l.ID, incarnation)
	} else {
		fmt.Fprintf(&b, "You are a coding worker run by agent-kernel. Lane %s, run %d.\n\n", l.ID, incarnation)
	}
	fmt.Fprintf(&b, "## Task\n\n%s\n\n", strings.TrimSpace(l.Task))
	complete := "- complete: your change is committed on the branch. Give a short summary, then end your turn. " +
		"If the task needs no change, commit nothing, set no_change and say why."
	if report {
		// No commit, push or PR is ever asked of a report worker.
		complete = "- complete: you have the answer. Pass your findings in full as the summary, then end your turn."
		fmt.Fprintf(&b, `## Workspace

- You are in a git worktree of %s at %s, started from origin/%s, so you can read and run the code.
- Work only inside this worktree. Investigate or answer; do not change the code for the task.
- Your findings are the whole deliverable: the kernel stores the summary you pass to complete and shows it to the captain. Write it for a reader who will not see your session: the answer, the evidence (file:line, commands and their output), and anything you could not settle.
- Do not commit, push or open a PR. Remove any scratch files you create, so the worktree is as you found it.

`, l.Repo, l.Worktree, l.BaseBranch)
	} else {
		fmt.Fprintf(&b, `## Workspace

- You are in a git worktree of %s at %s, on branch %s, started from origin/%s.
- Work only inside this worktree.
- Commit your finished change on %s and leave the worktree clean (no uncommitted or untracked files).
- Do not push, open a PR, or merge. %s
- If the task turns out to need no change (already done, or not a real problem), commit nothing and report complete with no_change, saying why.

`, l.Repo, l.Worktree, l.Branch, l.BaseBranch, l.Branch, afterComplete[modeOf(l)])
	}

	if l.Feedback != "" {
		fmt.Fprintf(&b, "## Returned by the kernel\n\nYour last attempt was not accepted:\n\n%s\n\nFix this, then report complete again.\n\n", quote(l.Feedback))
	}
	if len(answered) > 0 {
		b.WriteString("## Captain's answers\n\n")
		for _, d := range answered {
			fmt.Fprintf(&b, "Q: %s\nA: %s\n\n", d.Question, d.Answer)
		}
	}
	if len(messages) > 0 {
		b.WriteString("## Messages from the captain\n\nCall read_messages first to acknowledge these, then follow them. Where they conflict with the task, they win.\n\n")
		for _, m := range messages {
			fmt.Fprintf(&b, "Message %d:\n\n%s\n\n", m.Seq, quote(m.Text))
		}
	}

	b.WriteString(`## Reporting

Report through the ak MCP tools. If they are unavailable, run the same command as "$AK_BIN" worker <command> (see "$AK_BIN" worker -h).

- progress: a short note on what you are doing now. Pass wait_minutes when you expect a long stretch with no tool calls, such as a slow build.
- needs_decision: a question only the captain can answer, with options and your recommendation. Then end your turn. This session stops, and a new one picks up with the answer.
- blocked: you cannot go on (missing access, broken environment). Say what you need, then end your turn.
` + complete + `
- fail: the task cannot be done. Say why, then end your turn.
- read_messages: read and acknowledge the captain's messages. When agent-kernel types that the captain sent you a message, call it at once and follow what it says.

Every call carries this run's token. If a call says the token is stale, another run has replaced you: stop at once and change nothing.
`)
	return b.String()
}
