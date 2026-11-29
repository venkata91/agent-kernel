package worker

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

type ProgressIn struct {
	Note        string `json:"note" jsonschema:"what you are doing now, one short line"`
	WaitMinutes int    `json:"wait_minutes,omitempty" jsonschema:"minutes you expect to work without tool calls (max 120)"`
}

type DecisionIn struct {
	Question       string   `json:"question" jsonschema:"the question only the captain can answer"`
	Options        []string `json:"options,omitempty" jsonschema:"the choices you see"`
	Recommendation string   `json:"recommendation,omitempty" jsonschema:"the option you recommend and why"`
}

type ReasonIn struct {
	Reason string `json:"reason" jsonschema:"what stops you, and what you need"`
}

type SummaryIn struct {
	Summary    string  `json:"summary" jsonschema:"what you changed, in a few sentences; for a report task, your findings in full; with no_change, why no change is needed"`
	NoChange   bool    `json:"no_change,omitempty" jsonschema:"set when the task needs no change (already done, or not a real problem) and you committed nothing"`
	MemoryUsed []int64 `json:"memory_used,omitempty" jsonschema:"ids of the memory notes in your brief that you relied on and found true"`
}

type RememberIn struct {
	Note     string `json:"note" jsonschema:"one fact a later task on this repo should know, in a sentence or two"`
	Until    string `json:"until,omitempty" jsonschema:"when the fact stops holding, if at a known point (a PR landing, say). A label: the kernel does not check it, and archives the note 7 days after it was saved, confirmed or used, whichever is latest"`
	Corrects int64  `json:"corrects,omitempty" jsonschema:"the id of a note about this repo, written by a worker and not pinned, that this one shows is wrong"`
}

type ApproveIn struct {
	Summary string `json:"summary,omitempty" jsonschema:"what you checked, in a few sentences"`
}

type FindingsIn struct {
	Findings string `json:"findings" jsonschema:"what the worker must fix: for each finding, file:line, what is wrong, and why"`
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
func NewServer(s *store.Store, token, version string, clock func() int64) *mcp.Server {
	if clock == nil {
		clock = func() int64 { return time.Now().Unix() }
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "ak", Version: version}, nil)
	// A reviewer gets verdicts in place of complete, and no questions.
	review := false
	if r, err := CurrentRun(s.DB, token); err == nil {
		if l, err := store.GetLane(s.DB, r.LaneID); err == nil {
			review = l.Pack == lane.KindReview
		}
	}
	declare := func(d Declaration, next string) (*mcp.CallToolResult, Ack, error) {
		id, err := Declare(s, clock(), token, d)
		if err != nil {
			return nil, Ack{}, err
		}
		return nil, Ack{Accepted: true, Event: id, Next: next}, nil
	}
	const endTurn = "End your turn now. The kernel takes it from here."
	mcp.AddTool(srv, &mcp.Tool{Name: Progress, Description: "Report what you are doing now. Use wait_minutes before a long stretch with no tool calls."},
		func(_ context.Context, _ *mcp.CallToolRequest, in ProgressIn) (*mcp.CallToolResult, Ack, error) {
			return declare(Declaration{Kind: Progress, Note: in.Note, WaitMinutes: in.WaitMinutes}, "Carry on.")
		})
	if review {
		mcp.AddTool(srv, &mcp.Tool{Name: "approve", Description: "Approve the change: it does the task and nothing must change."},
			func(_ context.Context, _ *mcp.CallToolRequest, in ApproveIn) (*mcp.CallToolResult, Ack, error) {
				return declare(Declaration{Kind: Complete, Verdict: VerdictApprove, Note: in.Summary}, endTurn)
			})
		mcp.AddTool(srv, &mcp.Tool{Name: "request_changes", Description: "Send the change back to its worker with the findings it must fix."},
			func(_ context.Context, _ *mcp.CallToolRequest, in FindingsIn) (*mcp.CallToolResult, Ack, error) {
				return declare(Declaration{Kind: Complete, Verdict: VerdictChanges, Note: in.Findings}, endTurn)
			})
		mcp.AddTool(srv, &mcp.Tool{Name: Blocked, Description: "Report that you cannot review (a broken environment, say)."},
			func(_ context.Context, _ *mcp.CallToolRequest, in ReasonIn) (*mcp.CallToolResult, Ack, error) {
				return declare(Declaration{Kind: Blocked, Note: in.Reason}, endTurn)
			})
		return srv
	}
	mcp.AddTool(srv, &mcp.Tool{Name: NeedsDecision, Description: "Ask the captain a question you cannot answer yourself. Your session stops and resumes with the answer."},
		func(_ context.Context, _ *mcp.CallToolRequest, in DecisionIn) (*mcp.CallToolResult, Ack, error) {
			return declare(Declaration{Kind: NeedsDecision, Question: in.Question, Options: in.Options,
				Recommendation: in.Recommendation}, endTurn)
		})
	mcp.AddTool(srv, &mcp.Tool{Name: Blocked, Description: "Report that you cannot go on (missing access, broken environment)."},
		func(_ context.Context, _ *mcp.CallToolRequest, in ReasonIn) (*mcp.CallToolResult, Ack, error) {
			return declare(Declaration{Kind: Blocked, Note: in.Reason}, endTurn)
		})
	mcp.AddTool(srv, &mcp.Tool{Name: Complete, Description: "Report that the task is finished: your change is committed on the branch and the worktree is clean. " +
		"For a report task, pass your findings as the summary. If the task needs no change, commit nothing and set no_change."},
		func(_ context.Context, _ *mcp.CallToolRequest, in SummaryIn) (*mcp.CallToolResult, Ack, error) {
			return declare(Declaration{Kind: Complete, Note: in.Summary, NoChange: in.NoChange, MemoryUsed: in.MemoryUsed}, endTurn)
		})
	mcp.AddTool(srv, &mcp.Tool{Name: Fail, Description: "Report that the task cannot be done, and why."},
		func(_ context.Context, _ *mcp.CallToolRequest, in ReasonIn) (*mcp.CallToolResult, Ack, error) {
			return declare(Declaration{Kind: Fail, Note: in.Reason}, endTurn)
		})
	mcp.AddTool(srv, &mcp.Tool{Name: Remember, Description: "Save a fact about this repo for later tasks: how to build or test it, a gotcha, " +
		"a convention, a decision the captain made. One fact per call. Never a secret. Later workers see it as unreviewed until the user confirms it."},
		func(_ context.Context, _ *mcp.CallToolRequest, in RememberIn) (*mcp.CallToolResult, Ack, error) {
			id, err := Propose(s, clock(), token, Learning{Note: in.Note, Until: in.Until, Corrects: in.Corrects})
			if err != nil {
				return nil, Ack{}, err
			}
			return nil, Ack{Accepted: true, Event: id, Next: "Noted for this repo. Carry on."}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "read_messages", Description: "Read and acknowledge the captain's messages to you. Call it when agent-kernel says the captain sent you a message."},
		func(_ context.Context, _ *mcp.CallToolRequest, _ NoArgs) (*mcp.CallToolResult, Messages, error) {
			ms, err := ReadMessages(s, clock(), token)
			if err != nil {
				return nil, Messages{}, err
			}
			out := Messages{Messages: []Message{}, Next: "No new messages. Carry on."}
			for _, m := range ms {
				out.Messages = append(out.Messages, Message{Seq: m.Seq, Text: m.Text})
			}
			if len(ms) > 0 {
				out.Next = "Acknowledged. Follow these instructions from the captain; they take precedence over your task where they conflict."
			}
			return nil, out, nil
		})
	return srv
}

// Serve runs the worker MCP server on stdin and stdout.
func Serve(ctx context.Context, s *store.Store, token, version string) error {
	return NewServer(s, token, version, nil).Run(ctx, &mcp.StdioTransport{})
}
