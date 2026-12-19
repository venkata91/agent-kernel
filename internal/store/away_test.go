package store

import (
	"strings"
	"testing"
)

func TestAwayActionRequiresContextualQuote(t *testing.T) {
	for _, tc := range []struct {
		name, quote string
		valid       bool
	}{
		{"missing", "", false},
		{"blank", " ", false},
		{"one character", "e", false},
		{"fragment", "once", false},
		{"multibyte fragment", "\u518d\u8bd5\u4e00", false},
		{"invented", "Retry every failed lane.", false},
		{"short whole line", "Use hi.", true},
		{"verbatim whitespace", "  Use hi.  ", true},
		{"sentence within a line", "Retry flaky tests once.", true},
		{"multibyte whole line", "\u518d\u8bd5\u4e00\u6b21\u3002", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := open(t)
			p := Presence{Mode: Away, Since: 100,
				Instructions: "  Use hi.  \nRetry flaky tests once. Redrive after gh recovers.\n\u518d\u8bd5\u4e00\u6b21\u3002"}
			if err := StartAway(s.DB, &p); err != nil {
				t.Fatal(err)
			}
			if err := SetPresence(s.DB, p); err != nil {
				t.Fatal(err)
			}
			count := 0
			err := RecordAwayAction(s.DB, 110, AwayAction{Action: "Answered the worker.", Mandate: tc.quote})
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
				count++
			} else if err == nil {
				t.Error("quote accepted")
			} else {
				if !strings.Contains(err.Error(), "whole line or at least 8 characters") {
					t.Errorf("missing quote guidance: %v", err)
				}
				if !strings.Contains(err.Error(), "if the user is back, call set_mode present first") {
					t.Errorf("missing return guidance: %v", err)
				}
			}
			actions, err := AwayActions(s.DB, 0, 120)
			if err != nil {
				t.Fatal(err)
			}
			if len(actions) != count {
				t.Fatalf("refused quote changed the action log: %+v", actions)
			}
			if tc.valid && actions[len(actions)-1].Mandate != tc.quote {
				t.Errorf("quote was not stored verbatim: %+v", actions)
			}
		})
	}
}
