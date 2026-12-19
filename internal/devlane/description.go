package devlane

import (
	"fmt"
	"log"
	"strings"
	"unicode/utf8"

	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

const PRBodyCap = 65536

// DescriptionReject runs before checks, review and delivery. A follow-up
// without metadata leaves the existing PR alone.
func DescriptionReject(l *store.Lane) Reject {
	if modeOf(l) != DeliverPR || (l.Pack != "" && l.Pack != lane.KindDev) {
		return Reject{}
	}
	if l.PRURL != "" && l.PRTitle == nil && l.PRBody == nil {
		return Reject{}
	}
	var reasons []string
	if l.PRTitle == nil || strings.TrimSpace(*l.PRTitle) == "" {
		reasons = append(reasons, "pr_title is empty")
	}
	if l.PRBody == nil || strings.TrimSpace(*l.PRBody) == "" {
		reasons = append(reasons, "pr_body is empty")
	}
	bodyForWriting := l.PRBody
	template, err := readPRTemplate(l.Worktree)
	if err != nil {
		log.Printf("lane %s: skipping PR template check: %v", l.ID, err)
	} else if template != nil && l.PRBody != nil {
		text := prTemplateWritingText(*template, *l.PRBody)
		bodyForWriting = &text
	}
	for _, field := range []struct {
		name string
		text *string
	}{{"pr_title", l.PRTitle}, {"pr_body", bodyForWriting}} {
		if field.text == nil {
			continue
		}
		if strings.ContainsRune(*field.text, '\u2014') {
			reasons = append(reasons, field.name+" contains an em-dash (U+2014)")
		}
		if proseSemicolon(*field.text) {
			reasons = append(reasons, field.name+" contains a semicolon in prose")
		}
	}
	if l.PRBody != nil && utf8.RuneCountInString(*l.PRBody)+utf8.RuneCountInString(prFooter(l)) > PRBodyCap {
		reasons = append(reasons, fmt.Sprintf("pr_body exceeds the %d-character cap including the footer", PRBodyCap))
	}
	if err == nil && template != nil && l.PRBody != nil {
		reasons = append(reasons, prTemplateReasons(*template, *l.PRBody)...)
	}
	if len(reasons) == 0 {
		return Reject{}
	}
	return Reject{Feedback: "PR description check failed:\n- " + strings.Join(reasons, "\n- ") +
		"\nRewrite pr_title and pr_body, then report complete again.", Reason: "PR description check failed"}
}

func proseSemicolon(text string) bool {
	// Strip fenced blocks before matching inline spans, whose delimiters
	// must be backtick runs of the same length.
	var prose strings.Builder
	for _, line := range markdownProseLines(text) {
		if strings.TrimSpace(line) == "" {
			if inlineProseSemicolon(prose.String()) {
				return true
			}
			prose.Reset()
			continue
		}
		prose.WriteString(line)
		prose.WriteByte('\n')
	}
	return inlineProseSemicolon(prose.String())
}

func markdownProseLines(text string) []string {
	// Keep line positions so template headings can be matched to the source.
	lines := markdownLines(text)
	var fence byte
	var size int
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmed)
		n := 0
		if len(trimmed) > 0 && (trimmed[0] == '`' || trimmed[0] == '~') {
			for n < len(trimmed) && trimmed[n] == trimmed[0] {
				n++
			}
		}
		if fence != 0 {
			lines[i] = ""
			if indent <= 3 && n >= size && trimmed[0] == fence && strings.TrimSpace(trimmed[n:]) == "" {
				fence = 0
			}
			continue
		}
		if indent <= 3 && n >= 3 && (trimmed[0] == '~' || !strings.Contains(trimmed[n:], "`")) {
			lines[i] = ""
			fence, size = trimmed[0], n
			continue
		}
	}
	return lines
}

func markdownLines(text string) []string {
	return strings.Split(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "\n")
}

func inlineProseSemicolon(s string) bool {
	for i := 0; i < len(s); {
		if s[i] == ';' {
			return true
		}
		if s[i] != '`' {
			if s[i] == '\\' && i+1 < len(s) && (s[i+1] == '`' || s[i+1] == '\\') {
				i++
			}
			i++
			continue
		}
		i = inlineCodeEnd(s, i)
	}
	return false
}

func inlineCodeEnd(s string, start int) int {
	i := start
	for i < len(s) && s[i] == '`' {
		i++
	}
	for j := i; j < len(s); {
		if s[j] == '\n' {
			k := j + 1
			for k < len(s) && (s[k] == ' ' || s[k] == '\t') {
				k++
			}
			if k < len(s) && s[k] == '\n' {
				break
			}
		}
		if s[j] != '`' {
			j++
			continue
		}
		a := j
		for j < len(s) && s[j] == '`' {
			j++
		}
		if j-a == i-start {
			return j
		}
	}
	return i
}

func prFooter(l *store.Lane) string {
	return fmt.Sprintf("\n\nOpened by agent-kernel for lane %s.", l.ID)
}
