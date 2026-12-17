package captain

import (
	"fmt"

	"github.com/venkata91/agent-kernel/internal/supervisor"
)

func (c *Service) Adopt(repo string, pr int) (string, error) {
	cmd := supervisor.Command{Repo: repo, PR: pr}
	gh := ""
	if c.Setup != nil {
		gh = c.Setup.GH
	}
	if err := supervisor.CheckAccount(c.S.DB, gh, cmd); err != nil {
		return "", err
	}
	note := c.ensureNote()
	id, ev, err := supervisor.Adopt(c.S, c.now(), cmd)
	if err != nil {
		return "", err
	}
	res, _, err := c.verdict(ev)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s\n%s\nlane %s. Use wait_attention for new questions and follow-up outcomes.", note, res, id), nil
}
