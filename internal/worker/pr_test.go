package worker

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/venkata91/agent-kernel/internal/store"
)

func TestCompletePRMetadata(t *testing.T) {
	for _, delivery := range []string{"pr", "push", "local", "none"} {
		t.Run(delivery, func(t *testing.T) {
			s, l, r := setup(t)
			l.Delivery = delivery
			if _, err := s.DB.Exec(`UPDATE lanes SET delivery = ? WHERE id = ?`, delivery, l.ID); err != nil {
				t.Fatal(err)
			}
			if delivery == "none" {
				l.Pack = "report"
				_, err := s.DB.Exec(`UPDATE lanes SET pack = 'report' WHERE id = ?`, l.ID)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := store.SaveLane(s.DB, l, 1); err != nil {
				t.Fatal(err)
			}
			_, err := Declare(s, 1, r.Token, Declaration{Kind: Complete, Note: "done"})
			if delivery == "pr" && (err == nil || !strings.Contains(err.Error(), "pr_title")) {
				t.Fatalf("missing metadata: %v", err)
			}
			if delivery == "pr" {
				title := "Write PR descriptions"
				if _, err := Declare(s, 1, r.Token, Declaration{Kind: Complete, PRTitle: &title}); err == nil {
					t.Fatal("accepted a title without a body")
				}
			}
			if delivery != "pr" && err != nil {
				t.Fatal(err)
			}

			var d Declaration
			if err := json.Unmarshal([]byte(`{"kind":"complete","note":"done","pr_title":"Write PRs for reviewers","pr_body":"Workers write the description."}`), &d); err != nil {
				t.Fatal(err)
			}
			_, err = Declare(s, 2, r.Token, d)
			if delivery == "pr" && err != nil {
				t.Fatal(err)
			}
			if delivery != "pr" && err == nil {
				t.Fatal("accepted PR metadata for a lane that opens no PR")
			}
		})
	}
}

func TestFollowCompletePRMetadataIsOptional(t *testing.T) {
	s, l, r := setup(t)
	l.PRURL = "https://example.invalid/pull/1"
	if _, err := s.DB.Exec(`UPDATE lanes SET delivery = 'pr' WHERE id = ?`, l.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveLane(s.DB, l, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := Declare(s, 1, r.Token, Declaration{Kind: Complete, Note: "fix committed"}); err != nil {
		t.Fatal(err)
	}
}
