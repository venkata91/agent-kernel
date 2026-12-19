package captain

import "github.com/venkata91/agent-kernel/internal/bearings"

// Bearings reads the whole current state without starting a supervisor,
// contacting the forge or advancing the catch-up mark.
func (c *Service) Bearings(repo, since string) (*bearings.Report, error) {
	o := bearings.Options{Now: c.now(), Repo: repo}
	if since != "" {
		at, err := ParseSince(since, o.Now)
		if err != nil {
			return nil, err
		}
		o.Since = &at
	}
	return bearings.Snapshot(c.S, o)
}
