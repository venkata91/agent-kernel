package store

// ReviewModel is one reviewer in the ordered rotation.
type ReviewModel struct {
	Model   string `json:"model" jsonschema:"reviewer model ID, passed unchanged"`
	Harness string `json:"harness,omitempty" jsonschema:"optional reviewer harness; otherwise use the lane or repo reviewer harness"`
	Effort  string `json:"effort,omitempty" jsonschema:"optional reasoning effort supported by the harness"`
}

// ReviewCycle keeps settings and progress together across restarts. Since is
// the history offset when delivery or a lane retry last reset the review budget,
// never a worker bounce.
type ReviewCycle struct {
	Models       []ReviewModel `json:"models,omitempty"`
	Rounds       int           `json:"rounds,omitempty"`
	History      []ReviewRound `json:"history,omitempty"`
	Since        int           `json:"since,omitempty"`
	Extra        int           `json:"extra,omitempty"`
	Pending      bool          `json:"pending,omitempty"`
	QuestionHead string        `json:"question_head,omitempty"`
	OverrideHead string        `json:"override_head,omitempty"`
	Retry        bool          `json:"retry,omitempty"`
	Next         int           `json:"next,omitempty"`
	Started      int           `json:"started,omitempty"`
	Optional     []Finding     `json:"optional,omitempty"`
}

type ReviewRound struct {
	Lane     string    `json:"lane"`
	Model    string    `json:"model"`
	Harness  string    `json:"harness"`
	Effort   string    `json:"effort,omitempty"`
	Head     string    `json:"head"`
	Verdict  string    `json:"verdict"`
	Blocking int       `json:"blocking"`
	Findings []Finding `json:"findings,omitempty"`
	Reason   string    `json:"reason,omitempty"`
}
