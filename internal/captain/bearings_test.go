package captain

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/venkata91/agent-kernel/internal/bearings"
	"github.com/venkata91/agent-kernel/internal/store"
)

func TestBearingsTool(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	svc := &Service{S: s, User: "test", Clock: func() int64 { return 200000 },
		Ensure: func() (int, error) { t.Fatal("bearings started a supervisor"); return 0, nil }}
	if err := store.MarkSeen(s.DB, "test", 100, 0); err != nil {
		t.Fatal(err)
	}
	c := connect(t, svc)
	r, err := c.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "bearings",
		Arguments: map[string]any{"since": "2h"}})
	if err != nil || r.IsError {
		t.Fatalf("bearings: %+v %v", r, err)
	}
	var b bearings.Report
	raw, err := json.Marshal(r.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &b); err != nil || b.Since != 200000-7200 || b.Underway == nil {
		t.Fatalf("structured bearings: %s %v", raw, err)
	}
	seen, err := store.GetSeen(s.DB, "test")
	if err != nil || seen.At != 100 {
		t.Fatalf("bearings moved catch-up mark: %+v %v", seen, err)
	}
	if out, isErr := c.call("bearings", map[string]any{"since": "invalid"}); !isErr ||
		!strings.Contains(out, "can't read since") {
		t.Fatalf("bad since: %v %s", isErr, out)
	}
	if b, err := svc.Bearings("", "1970-01-01T00:00:00Z"); err != nil || b.Since != 0 {
		t.Fatalf("explicit epoch replaced by default window: %+v %v", b, err)
	}
}
