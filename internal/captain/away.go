package captain

import (
	"database/sql"

	"github.com/venkata91/agent-kernel/internal/store"
)

func (c *Service) RecordAwayAction(action, mandate, session string) (string, error) {
	err := c.S.Tx(func(tx *sql.Tx) error {
		return store.RecordAwayAction(tx, c.now(), store.AwayAction{Action: action, Mandate: mandate, Session: session})
	})
	if err != nil {
		return "", err
	}
	return "away action recorded; the return brief will include it with its mandate quote.", nil
}
