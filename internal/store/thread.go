package store

// ThreadOutcome is a worker's disposition, never a grant of captain authority.
type ThreadOutcome struct {
	Thread         string   `json:"thread" jsonschema:"review thread id from the brief"`
	Action         string   `json:"action" jsonschema:"fix, no_change or decision"`
	Reply          string   `json:"reply,omitempty" jsonschema:"one-line reply for fix or no_change. Never post it yourself"`
	Question       string   `json:"question,omitempty" jsonschema:"decision only: the scope or authority question for the captain"`
	Options        []string `json:"options,omitempty" jsonschema:"decision only: the captain's choices"`
	Recommendation string   `json:"recommendation,omitempty" jsonschema:"decision only: your recommended option and why"`
}
