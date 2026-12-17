package supervisor

import (
	"fmt"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
)

func basePRNotice(q store.Q, l *store.Lane) (string, error) {
	url := devlane.DecodeFollowSeen(l.FollowSeen).BasePRURL
	if url == "" {
		return "", nil
	}
	ls, err := store.ListLanes(q, "")
	if err != nil {
		return "", err
	}
	for _, owner := range ls {
		if owner.PRURL == url && owner.Follow != devlane.FollowOff && owner.FollowEnd == "" &&
			(followed(&owner) || owner.FollowRound != "") {
			return "", nil
		}
	}
	return fmt.Sprintf(". Base PR %s is not followed. Use adopt_pr with repo %s and that PR number to enroll it", url, l.Repo), nil
}
