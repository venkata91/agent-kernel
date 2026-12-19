package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ParseReview rechecks the event at consumption, even if it did not arrive
// through Declare. No unknown fields or contradictory verdicts are accepted.
func ParseReview(payload []byte, severities bool) (Declaration, error) {
	var d Declaration
	if err := uniqueReviewKeys(json.NewDecoder(bytes.NewReader(payload))); err != nil {
		return d, err
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return d, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return d, errors.New("review must contain exactly one JSON object")
	}
	if d.Kind != Complete || d.NoChange || d.Judgement != nil || len(d.SideFindings) > 0 ||
		len(d.MemoryUsed) > 0 || d.Question != "" || len(d.Options) > 0 || d.Recommendation != "" || d.WaitMinutes != 0 {
		return d, errors.New("a review completion takes only verdict, note and findings")
	}
	if err := validate(&d); err != nil {
		return d, err
	}
	switch d.Verdict {
	case VerdictApprove:
		if len(d.Findings) != 0 {
			return d, errors.New("approve cannot include findings")
		}
	case VerdictChanges:
		if severities && len(d.Findings) == 0 {
			return d, errors.New("changes needs findings with severities")
		}
	default:
		return d, errors.New("review verdict must be approve or changes")
	}
	return d, nil
}

func uniqueReviewKeys(dec *json.Decoder) error {
	token, err := dec.Token()
	if err != nil {
		return err
	}
	delim, container := token.(json.Delim)
	if !container {
		return nil
	}
	keys := map[string]bool{}
	for dec.More() {
		if delim == '{' {
			key, err := dec.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || keys[name] {
				return fmt.Errorf("duplicate or invalid review key %q", key)
			}
			keys[name] = true
		}
		if err := uniqueReviewKeys(dec); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}
