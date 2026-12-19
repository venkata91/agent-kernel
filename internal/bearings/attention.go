package bearings

import (
	"fmt"

	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
	"github.com/venkata91/agent-kernel/internal/supervisor"
)

func projectCalls(q store.Q, b *Report, views []supervisor.LaneView, ready map[string]bool) error {
	items, _, err := supervisor.AttentionFrom(q, views, b.Now, -1)
	if err != nil {
		return err
	}
	for _, a := range items {
		v := a.Lane
		if v == nil || a.Kind == supervisor.AttnDead && v.State == string(lane.Closed) {
			continue
		}
		// Bearings computes readiness from the stored head and review settings,
		// not an older attention-feed verdict about that PR.
		if a.Kind == supervisor.AttnMergeReady || a.Kind == supervisor.AttnReview && ready[v.ID] {
			continue
		}
		it := baseItem(&v.Lane)
		n := a.Note()
		it.Kind, it.Text, it.WorkerWords = a.Kind, n.Text, n.WorkerWords
		it.At = v.UpdatedAt
		it.Options = []string{"show_lane", "leave open"}
		it.Recommendation = "Inspect the lane before deciding what to do next."
		if it.PR, _, err = prRead(q, &v.Lane, b.Now); err != nil {
			return err
		}
		switch a.Kind {
		case supervisor.AttnQuestion:
			if len(v.Questions) > 0 {
				d := v.Questions[0]
				it.Decision, it.At = d.ID, d.CreatedAt
				it.Options, it.Recommendation = d.Options, d.Recommendation
				it.WorkerAdvice = true
			}
		case supervisor.AttnFailed:
			it.Options = []string{"retry_lane", "leave stopped"}
			it.Recommendation = "Inspect the failure and fix its cause before retrying."
		case supervisor.AttnBlocked, supervisor.AttnStale, supervisor.AttnPaused, supervisor.AttnFollow:
			it.Options = []string{"resume_lane", "leave parked"}
			it.Recommendation = "Inspect the reason before resuming."
		case supervisor.AttnSilent:
			it.Recommendation = "Inspect the worker's activity and any surviving processes before restarting it."
		case supervisor.AttnUnread:
			it.Recommendation = "Check whether the worker received the instructions before steering it again."
		case supervisor.AttnDead:
			it.Event, it.At = a.Event.ID, a.Event.DoneAt
			it.Options = []string{"redrive_event", "leave dead"}
			it.Recommendation = "Fix the event's cause before redriving it."
		case supervisor.AttnReport:
			it.Options = []string{"show_lane", "cleanup_lane", "leave open"}
			it.Recommendation = "Read the findings, then clean up when finished with them."
		}
		b.YourCall = append(b.YourCall, it)
	}
	for _, v := range views {
		if v.ReviewOf != "" || v.JudgeOf != "" || v.State == string(lane.Closed) {
			continue
		}
		for _, d := range v.Questions {
			if d.HeldUntil > b.Now {
				it := baseItem(&v.Lane)
				it.Kind, it.Blocker, it.At = "queued", "judge", d.CreatedAt
				it.Text = fmt.Sprintf("waiting for the kernel's judge for up to %s", age(d.HeldUntil-b.Now))
				b.Next = append(b.Next, it)
			}
		}
	}
	return nil
}
