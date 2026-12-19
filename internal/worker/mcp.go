package worker

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/venkata91/agent-kernel/internal/store"
)

type ProgressIn struct {
	Note        string `json:"note" jsonschema:"what you are doing now, one short line"`
	WaitMinutes int    `json:"wait_minutes,omitempty" jsonschema:"minutes you expect to work without tool calls (max 120)"`
}

type DecisionIn struct {
	Question       string                `json:"question" jsonschema:"the question only the captain can answer"`
	Options        []string              `json:"options,omitempty" jsonschema:"the choices you see"`
	Recommendation string                `json:"recommendation,omitempty" jsonschema:"the option you recommend and why"`
	ThreadOutcomes []store.ThreadOutcome `json:"thread_outcomes,omitempty" jsonschema:"follow-up rounds: classify every supplied thread. Decision threads need a question, options and recommendation and no reply"`
}

type ReasonIn struct {
	Reason string `json:"reason" jsonschema:"what stops you, and what you need"`
}

type SummaryIn struct {
	Summary        string                `json:"summary" jsonschema:"what you changed, in a few sentences; for a report task, your findings in full; with no_change, why no change is needed"`
	NoChange       bool                  `json:"no_change,omitempty" jsonschema:"set when the task needs no change (already done, or not a real problem) and you committed nothing"`
	MemoryUsed     []int64               `json:"memory_used,omitempty" jsonschema:"ids of the memory notes in your brief that you relied on and found true"`
	SideFindings   []string              `json:"side_findings,omitempty" jsonschema:"problems you saw outside your task and did not fix, one per entry, each in a sentence or two (at most 5)"`
	ThreadOutcomes []store.ThreadOutcome `json:"thread_outcomes,omitempty" jsonschema:"follow-up rounds: a fix or no_change disposition and one-line reply for every supplied thread. Use needs_decision for unresolved scope or authority"`
}

type RememberIn struct {
	Note     string `json:"note" jsonschema:"one fact a later task on this repo should know, in a sentence or two"`
	Until    string `json:"until,omitempty" jsonschema:"when the fact stops holding, if at a known point (a PR landing, say). A label: the kernel does not check it, and archives the note 7 days after it was saved, confirmed or used, whichever is latest"`
	Corrects int64  `json:"corrects,omitempty" jsonschema:"the id of a note about this repo, written by a worker and not pinned, that this one shows is wrong"`
}

type RulingIn struct {
	What string `json:"what" jsonschema:"the call you made, in a sentence"`
	Why  string `json:"why" jsonschema:"why you chose it over the other ways"`
	Cost string `json:"cost" jsonschema:"what it costs if the call is wrong"`
}

type ApproveIn struct {
	Summary string `json:"summary,omitempty" jsonschema:"what you checked, in a few sentences"`
}

type FindingsIn struct {
	Findings string `json:"findings" jsonschema:"what the worker must fix: for each finding, file:line, what is wrong, and why"`
}

type SeverityFindingsIn struct {
	Findings []store.Finding `json:"findings" jsonschema:"every finding, each with its severity"`
}

type VerdictIn struct {
	Subject    JudgeSubject        `json:"subject" jsonschema:"the decision you were given"`
	Items      []store.VerdictItem `json:"items,omitempty" jsonschema:"a disposition for numbered items from your brief"`
	Reason     string              `json:"reason" jsonschema:"why, in at most 300 characters"`
	Confidence string              `json:"confidence" jsonschema:"high, or low if you are unsure"`
}

type AnswerIn struct {
	Subject    JudgeSubject `json:"subject" jsonschema:"the decision you were given"`
	Answer     int          `json:"answer" jsonschema:"the number of the option you pick"`
	Reason     string       `json:"reason" jsonschema:"why, in at most 300 characters"`
	Confidence string       `json:"confidence" jsonschema:"high, or low if you are unsure"`
}

type UndecidedIn struct {
	Subject JudgeSubject `json:"subject" jsonschema:"the decision you were given"`
	Reason  string       `json:"reason,omitempty" jsonschema:"what you could not settle, in at most 300 characters"`
}

// judgeTools describes each action a judge can take.
var judgeTools = map[string]string{
	"fix":      "Send the change back to its worker with the items you mark must_fix.",
	"proceed":  "Send the change on as approved: nothing must be fixed. Mark no item must_fix.",
	"rereview": "Have a fresh reviewer review the same change again.",
	"escalate": "Leave the decision to the captain, with your reason.",
	"wait":     "The worker is busy: look again later.",
	"nudge":    "Remind the idle worker to report.",
	"answer":   "Answer the worker's question with one of its numbered options.",
	"record":   "Add the finding to the captain's list of side findings.",
	"ignore":   "Drop the finding, with your reason.",
}

type Ack struct {
	Accepted bool   `json:"accepted"`
	Event    int64  `json:"event"`
	Next     string `json:"next"`
}

type NoArgs struct{}

type Message struct {
	Seq  int    `json:"seq"`
	Text string `json:"text"`
}

type Messages struct {
	Messages []Message `json:"messages"`
	Next     string    `json:"next"`
}

// NewServer returns the worker MCP server for one run. The token comes from
// the server's environment, not from the model, so every call carries it.
func NewServer(k Kernel, version string) (*mcp.Server, error) {
	// A reviewer gets verdicts in place of complete, and no questions. A
	// server that can't tell fails rather than offer the wrong tools, but a
	// stale run's tools each tell the model to stop.
	role, err := k.Role()
	if err != nil && !errors.Is(err, ErrStale) {
		return nil, err
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "ak", Version: version}, nil)
	declare := func(d Declaration, next string) (*mcp.CallToolResult, Ack, error) {
		id, err := k.Declare(d)
		if err != nil {
			return nil, Ack{}, err
		}
		return nil, Ack{Accepted: true, Event: id, Next: next}, nil
	}
	const endTurn = "End your turn now. The kernel takes it from here."
	if len(role.Judge) > 0 {
		// A judge has its verdict tools and nothing else.
		for _, action := range role.Judge {
			if action == Undecided {
				mcp.AddTool(srv, &mcp.Tool{Name: Undecided, Description: "You can't decide this from what you were given."},
					func(_ context.Context, _ *mcp.CallToolRequest, in UndecidedIn) (*mcp.CallToolResult, Ack, error) {
						return declare(Declaration{Kind: Complete, Judgement: &Judgement{Action: Undecided, Subject: in.Subject,
							Reason: in.Reason}}, endTurn)
					})
				continue
			}
			if action == "answer" {
				mcp.AddTool(srv, &mcp.Tool{Name: action, Description: judgeTools[action]},
					func(_ context.Context, _ *mcp.CallToolRequest, in AnswerIn) (*mcp.CallToolResult, Ack, error) {
						return declare(Declaration{Kind: Complete, Judgement: &Judgement{Action: action, Subject: in.Subject,
							Answer: in.Answer, Reason: in.Reason, Confidence: in.Confidence}}, endTurn)
					})
				continue
			}
			mcp.AddTool(srv, &mcp.Tool{Name: action, Description: judgeTools[action]},
				func(_ context.Context, _ *mcp.CallToolRequest, in VerdictIn) (*mcp.CallToolResult, Ack, error) {
					return declare(Declaration{Kind: Complete, Judgement: &Judgement{Action: action, Subject: in.Subject,
						Items: in.Items, Reason: in.Reason, Confidence: in.Confidence}}, endTurn)
				})
		}
		return srv, nil
	}
	review := role.Review
	mcp.AddTool(srv, &mcp.Tool{Name: Progress, Description: "Report what you are doing now. Use wait_minutes before a long stretch with no tool calls."},
		func(_ context.Context, _ *mcp.CallToolRequest, in ProgressIn) (*mcp.CallToolResult, Ack, error) {
			return declare(Declaration{Kind: Progress, Note: in.Note, WaitMinutes: in.WaitMinutes}, "Carry on.")
		})
	if review {
		mcp.AddTool(srv, &mcp.Tool{Name: "approve", Description: "Approve the change: it does the task and nothing must change."},
			func(_ context.Context, _ *mcp.CallToolRequest, in ApproveIn) (*mcp.CallToolResult, Ack, error) {
				return declare(Declaration{Kind: Complete, Verdict: VerdictApprove, Note: in.Summary}, endTurn)
			})
		if role.Severities {
			mcp.AddTool(srv, &mcp.Tool{Name: "request_changes", Description: "Report your findings, each with its severity. Only blocking ones send the change back."},
				func(_ context.Context, _ *mcp.CallToolRequest, in SeverityFindingsIn) (*mcp.CallToolResult, Ack, error) {
					return declare(Declaration{Kind: Complete, Verdict: VerdictChanges, Findings: in.Findings}, endTurn)
				})
		} else {
			mcp.AddTool(srv, &mcp.Tool{Name: "request_changes", Description: "Send the change back to its worker with the findings it must fix."},
				func(_ context.Context, _ *mcp.CallToolRequest, in FindingsIn) (*mcp.CallToolResult, Ack, error) {
					return declare(Declaration{Kind: Complete, Verdict: VerdictChanges, Note: in.Findings}, endTurn)
				})
		}
		mcp.AddTool(srv, &mcp.Tool{Name: Blocked, Description: "Report that you cannot review (a broken environment, say)."},
			func(_ context.Context, _ *mcp.CallToolRequest, in ReasonIn) (*mcp.CallToolResult, Ack, error) {
				return declare(Declaration{Kind: Blocked, Note: in.Reason}, endTurn)
			})
		return srv, nil
	}
	mcp.AddTool(srv, &mcp.Tool{Name: NeedsDecision, Description: "Ask the captain a question you cannot answer yourself. Your session stops and resumes with the answer."},
		func(_ context.Context, _ *mcp.CallToolRequest, in DecisionIn) (*mcp.CallToolResult, Ack, error) {
			return declare(Declaration{Kind: NeedsDecision, Question: in.Question, Options: in.Options,
				Recommendation: in.Recommendation, ThreadOutcomes: in.ThreadOutcomes}, endTurn)
		})
	mcp.AddTool(srv, &mcp.Tool{Name: Blocked, Description: "Report that you cannot go on (missing access, broken environment)."},
		func(_ context.Context, _ *mcp.CallToolRequest, in ReasonIn) (*mcp.CallToolResult, Ack, error) {
			return declare(Declaration{Kind: Blocked, Note: in.Reason}, endTurn)
		})
	mcp.AddTool(srv, &mcp.Tool{Name: Complete, Description: "Report that the task is finished: your change is committed on the branch and the worktree is clean. " +
		"For a report task, pass your findings as the summary. If the task needs no change, commit nothing and set no_change. " +
		"In a follow-up round, classify every supplied thread in thread_outcomes as fix or no_change, with a one-line reply. " +
		"Use needs_decision for unresolved scope or authority. The kernel posts replies after verifying delivery, never the worker."},
		func(_ context.Context, _ *mcp.CallToolRequest, in SummaryIn) (*mcp.CallToolResult, Ack, error) {
			return declare(Declaration{Kind: Complete, Note: in.Summary, NoChange: in.NoChange, MemoryUsed: in.MemoryUsed,
				SideFindings: in.SideFindings, ThreadOutcomes: in.ThreadOutcomes}, endTurn)
		})
	mcp.AddTool(srv, &mcp.Tool{Name: Fail, Description: "Report that the task cannot be done, and why."},
		func(_ context.Context, _ *mcp.CallToolRequest, in ReasonIn) (*mcp.CallToolResult, Ack, error) {
			return declare(Declaration{Kind: Fail, Note: in.Reason}, endTurn)
		})
	mcp.AddTool(srv, &mcp.Tool{Name: Remember, Description: "Save a fact about this repo for later tasks: how to build or test it, a gotcha, " +
		"a convention, a decision the captain made. One fact per call. Never a secret. Later workers see it only once the user confirms it."},
		func(_ context.Context, _ *mcp.CallToolRequest, in RememberIn) (*mcp.CallToolResult, Ack, error) {
			id, err := k.Propose(Learning{Note: in.Note, Until: in.Until, Corrects: in.Corrects})
			if err != nil {
				return nil, Ack{}, err
			}
			return nil, Ack{Accepted: true, Event: id, Next: "Noted for this repo. Carry on."}, nil
		})
	if role.Dev {
		mcp.AddTool(srv, &mcp.Tool{Name: RulingTool, Description: "Record a call you made on your own when the task or plan was unclear, " +
			"then keep going. One call per ruling. The user sees your rulings when the lane finishes and can undo one."},
			func(_ context.Context, _ *mcp.CallToolRequest, in RulingIn) (*mcp.CallToolResult, Ack, error) {
				id, err := k.Rule(Ruling{What: in.What, Why: in.Why, Cost: in.Cost})
				if err != nil {
					return nil, Ack{}, err
				}
				return nil, Ack{Accepted: true, Event: id, Next: "Ruling noted. Carry on."}, nil
			})
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "read_messages", Description: "Read and acknowledge the captain's messages to you. Call it when agent-kernel says the captain sent you a message."},
		func(_ context.Context, _ *mcp.CallToolRequest, _ NoArgs) (*mcp.CallToolResult, Messages, error) {
			ms, err := k.ReadMessages()
			if err != nil {
				return nil, Messages{}, err
			}
			out := Messages{Messages: ms, Next: "No new messages. Carry on."}
			if len(ms) > 0 {
				out.Next = "Acknowledged. Follow these instructions from the captain; they take precedence over your task where they conflict."
			}
			return nil, out, nil
		})
	return srv, nil
}

// Serve runs the worker MCP server on stdin and stdout.
func Serve(ctx context.Context, k Kernel, version string) error {
	srv, err := NewServer(k, version)
	if err != nil {
		return err
	}
	return srv.Run(ctx, &mcp.StdioTransport{})
}
