package captain

import (
	"github.com/venkata91/agent-kernel/internal/store"
)

// maxSessionContext stays under the 10,000 characters Claude Code keeps of a
// hook's additionalContext.
const maxSessionContext = 9000

const sessionHeader = "agent-kernel's plugin adds this at session start, so it holds even when the MCP server's own instructions are missing or short.\n\n"

// SessionContext is what the plugin's SessionStart hook adds to a session:
// the routing rule and the user's notes. A nil s, a kernel home with no
// store yet, gives the rule alone.
func SessionContext(s *store.Store, now int64) string {
	out := sessionHeader + instructions
	if s != nil {
		out += userNotes(s, now, maxSessionContext-len(out), "this session started")
	}
	return out
}
