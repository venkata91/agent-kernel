package supervisor

import (
	"fmt"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

func activePROwner(q store.Q, url string) (*store.Lane, error) {
	ls, err := store.ListLanes(q, "")
	if err != nil {
		return nil, err
	}
	for _, owner := range ls {
		switch lane.State(owner.State) {
		case lane.Closed, lane.Cancelled, lane.Failed:
			continue
		}
		if owner.PRURL == url && owner.Follow != devlane.FollowOff && owner.FollowEnd == "" &&
			(followed(&owner) || owner.FollowRound != "") {
			return &owner, nil
		}
	}
	return nil, nil
}

func basePRNotice(q store.Q, l *store.Lane) (string, error) {
	url := devlane.DecodeFollowSeen(l.FollowSeen).BasePRURL
	if url == "" {
		return "", nil
	}
	owner, err := activePROwner(q, url)
	if err != nil {
		return "", err
	}
	if owner != nil {
		return "", nil
	}
	return fmt.Sprintf(". Base PR %s is not followed. Use adopt_pr with repo %s and that PR number to enroll it", url, l.Repo), nil
}
