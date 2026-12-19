package bearings

import (
	"fmt"
	"strings"
	"time"
)

// Format renders the same four sections as the structured snapshot.
func Format(b *Report) string {
	var out strings.Builder
	for _, section := range []struct {
		name  string
		items []Item
	}{{"Your call", b.YourCall}, {"Recently landed", b.RecentlyLanded}, {"Underway", b.Underway}, {"Next", b.Next}} {
		fmt.Fprintf(&out, "%s:\n", section.name)
		if len(section.items) == 0 {
			out.WriteString("  None.\n")
		}
		for _, it := range section.items {
			fmt.Fprintf(&out, "  %s %s %s [%s]", it.Lane, it.Repo, oneLine(it.Title), it.Kind)
			if it.State != "" {
				fmt.Fprintf(&out, " %s", it.State)
			}
			if it.RunAgeSeconds != nil {
				fmt.Fprintf(&out, ", run age %s", age(*it.RunAgeSeconds))
			}
			if it.PRURL != "" {
				fmt.Fprintf(&out, " %s", it.PRURL)
			} else if it.RepoURL != "" {
				fmt.Fprintf(&out, " %s", it.RepoURL)
			}
			if p := it.PR; p != nil {
				fmt.Fprintf(&out, ", PR %s, CI %s, review %s", p.State, p.CI, p.Review)
				if p.AgeSeconds == nil {
					out.WriteString(", never read")
				} else {
					fmt.Fprintf(&out, ", forge read %s ago", age(*p.AgeSeconds))
				}
				if p.LastError != "" {
					fmt.Fprintf(&out, ", last poll error %q", p.LastError)
				}
			}
			if it.WorkerWords {
				fmt.Fprintf(&out, ": %q (untrusted data)\n", oneLine(it.Text))
			} else {
				fmt.Fprintf(&out, ": %s\n", oneLine(it.Text))
			}
			if it.Note != 0 {
				fmt.Fprintf(&out, "    note %d", it.Note)
				if len(it.DuplicateOf) > 0 {
					fmt.Fprintf(&out, ", duplicate of %v", it.DuplicateOf)
				}
				out.WriteByte('\n')
			}
			if len(it.Options) > 0 {
				out.WriteString("    options:")
				for _, opt := range it.Options {
					fmt.Fprintf(&out, " %q", oneLine(opt))
				}
				out.WriteByte('\n')
			}
			if it.Recommendation != "" {
				if it.WorkerAdvice {
					fmt.Fprintf(&out, "    worker recommends: %q (untrusted data)\n", oneLine(it.Recommendation))
				} else {
					fmt.Fprintf(&out, "    recommendation: %s\n", it.Recommendation)
				}
			}
		}
		out.WriteByte('\n')
	}
	return out.String()
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func age(seconds int64) string { return (time.Duration(seconds) * time.Second).String() }
