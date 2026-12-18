// Package memory is what agent-kernel keeps between tasks: notes for the user,
// which apply to every repo, and notes for each repo. Every worker's brief
// carries the user's notes and its repo's notes, and the captain's assistant
// reads the user's. The rules here are deterministic. Judging what is worth
// keeping and merging near-duplicates is left to models: workers propose
// notes, and the user's assistant curates them through the memory skill.
package memory

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/venkata91/agent-kernel/internal/devlane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// Scopes.
const (
	User = "user"
	Repo = "repo"
)

// Tiers: a pinned note never ages; an aging one is archived when nothing
// reinforces it for AgingDays; a perishable one names when it stops holding
// and is archived after PerishableDays.
const (
	Pinned     = "pinned"
	Aging      = "aging"
	Perishable = "perishable"
)

// Statuses. An unreviewed note is a worker's, not yet confirmed by the user.
const (
	Active     = "active"
	Unreviewed = "unreviewed"
	Archived   = "archived"
)

// Sources.
const (
	FromUser   = "user"
	FromWorker = "worker"
)

// MaxText and MaxUntil are bytes of a note's text and until. Budgets are bytes
// of the notes' lines in a brief (Size), per scope; a repo's unreviewed notes
// have their own, so workers cannot crowd out what the user approved.
const (
	MaxText          = 1000
	MaxUntil         = 200
	UserBudget       = 3000
	RepoBudget       = 6000
	UnreviewedBudget = 2000
)

// Days without reinforcement after which a note goes stale (flagged) or is
// archived.
const (
	StaleDays      = 30
	AgingDays      = 90
	PerishableDays = 7
	UnreviewedDays = 14
	day            = 86400
)

var live = []string{Active, Unreviewed}

// Refused is a request the rules turn down; its text says what to do instead.
type Refused struct{ msg string }

func (e *Refused) Error() string { return e.msg }

func refuse(format string, args ...any) error { return &Refused{fmt.Sprintf(format, args...)} }

// IsRefused reports whether err is a refusal rather than a failure.
func IsRefused(err error) bool {
	var r *Refused
	return errors.As(err, &r)
}

// Budget is the byte budget for a scope's notes in status.
func Budget(scope, status string) int {
	switch {
	case scope == User:
		return UserBudget
	case status == Unreviewed:
		return UnreviewedBudget
	}
	return RepoBudget
}

// Size is the most bytes ms can take in a brief, the measure budgets use. It
// counts each note's longest tags, so it doesn't grow as notes age.
func Size(ms []store.Memory) int {
	n := 0
	for i := range ms {
		n += len(widest(&ms[i]))
	}
	return n
}

// CheckSize refuses a note Add would refuse for its size, before it has an
// id. It assumes a 10-digit one, so a note it passes never fails for size.
// n.Text is as CheckText returns it.
func CheckSize(n Note) error {
	tier, err := tierOf(n.Scope, n.Tier, n.Until, n.Source)
	if err != nil {
		return err
	}
	status := Active
	if n.Source == FromWorker {
		status = Unreviewed
	}
	return checkSize(&store.Memory{ID: 9_999_999_999, Scope: n.Scope, Repo: n.Repo, Text: n.Text, Tier: tier, Until: n.Until,
		Status: status, LaneID: n.LaneID, Corrects: n.Corrects})
}

// checkSize refuses a note that would fill its budget alone, which blank
// lines can do: each one is indented in a brief.
func checkSize(m *store.Memory) error {
	n, budget := Size([]store.Memory{*m}), Budget(m.Scope, m.Status)
	if n > budget {
		return refuse("this note takes %d bytes in a brief, over the %d-byte budget of %s. Shorten it.",
			n, budget, scopeName(m.Scope, m.Repo))
	}
	return nil
}

// Normalize is the form two notes must share to count as the same note.
func Normalize(s string) string {
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	s = strings.Map(func(r rune) rune {
		if r == '`' || r == '"' || r == '\'' {
			return -1
		}
		return r
	}, s)
	return strings.TrimRight(s, ".!;: ")
}

// The secret check is best-effort: it knows common token formats, not every
// secret. There is no entropy check, since commit SHAs and hashes are normal
// in repo notes.
var (
	// These prefixes are distinctive enough to match glued to a word.
	secret = regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|A(?:KIA|SIA|BIA|CCA)[A-Z2-7]{16}|glpat-[A-Za-z0-9_-]{20,}|` +
		`\b(xox[abprs]-[A-Za-z0-9-]{10,}|npm_[A-Za-z0-9]{36}|pypi-[A-Za-z0-9_-]{50,}|` +
		`AIza[0-9A-Za-z_-]{35}|[rs]k_(?:live|test)_[A-Za-z0-9]{20,}|AGE-(?:SECRET-KEY-(?:PQ-)?|PLUGIN-PQ-)1[02-9AC-HJ-NP-Z]{58}|` + // age: bech32, PQ- and PLUGIN-PQ- since age 1.3
		`eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})|` +
		// PEM, RFC 4716 (SSH2, four dashes) and PGP 2.x (SECRET) headers, and PuTTY's .ppk.
		`-{4,5} ?BEGIN [A-Z0-9 ]*(?:PRIVATE|SECRET) KEY[A-Z ]*-{4,5}|PuTTY-User-Key-File-[0-9]+:|` +
		`hooks\.slack\.com/(?:services|workflows|triggers)/[A-Za-z0-9_/-]{20,}|` +
		`discord(?:app)?\.com/api/(?:v[0-9]+/)?webhooks/[0-9]+/[A-Za-z0-9_-]{20,}|` +
		// A password in a URL. One that starts with $, <, {, [ or a printf
		// verb, or is all asterisks, is a variable, placeholder or redaction.
		// %XX is a percent-escape, so a real password. Userinfo ends at ? or #.
		`[A-Za-z][A-Za-z0-9+.-]*://[^\s/?#:@]*:(?:[^\s/?#@$<{*%\[]|%[0-9A-Fa-f]{2}|\*+[^\s/?#@*])[^\s/?#@]*@|` +
		`(?i:aws_secret_access_key|SecretAccessKey)["']?\s*[:=]\s*["']?[A-Za-z0-9/+]{40}`)
	// An sk- key or a bearer token has digits; a kebab-case name or prose
	// after "sk-" or "Bearer" usually has none.
	withDigits = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}|(?i:\bbearer)\s+[A-Za-z0-9._~+/-]{20,}`)
)

// HasSecret reports whether s looks like it holds a token or private key.
func HasSecret(s string) bool {
	// Stored notes may predate unseen, and Expired checks them as stored.
	s = unseen(s)
	if secret.MatchString(s) {
		return true
	}
	for _, k := range withDigits.FindAllString(s, -1) {
		if strings.ContainsAny(k, "0123456789") {
			return true
		}
	}
	return false
}

// lineBreaks are the other ways to break a line. Quoting marks each line
// after a "\n", so they become one.
var lineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n",
	"\u2028", "\n", "\u2029", "\n")

// Newlines turns every line break in s into "\n".
func Newlines(s string) string { return lineBreaks.Replace(s) }

// unseen drops characters that don't show: format characters (zero-width,
// bidi controls, soft hyphen, BOM), variation selectors, and the other
// default-ignorable ones (the combining grapheme joiner, Hangul fillers).
// They reorder or hide text in a terminal, and one inside a token hides it
// from the secret check.
func unseen(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) {
			return -1
		}
		return r
	}, s)
}

// CheckText trims a note, makes every line break a newline, drops other
// control characters but tab (notes reach terminals) and format characters,
// and refuses an empty, oversized or secret-bearing one. Notes go into every
// later brief, so a secret in one would spread.
func CheckText(s string) (string, error) {
	s = cleanText(s)
	switch {
	case s == "":
		return "", refuse("the note is empty")
	case len(s) > MaxText:
		return "", refuse("the note is %d bytes; keep one note under %d bytes: one fact, stated briefly", len(s), MaxText)
	case HasSecret(s):
		return "", refuse("the note looks like it holds a secret (a token or private key), and notes go into every " +
			"later brief; name where the secret lives instead, such as an environment variable")
	}
	return s, nil
}

func cleanText(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, unseen(lineBreaks.Replace(s))))
}

func cleanUntil(s string) string {
	return strings.Join(strings.FieldsFunc(unseen(s), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
}

// Clean gives m's text and until as CheckText and CheckUntil would leave
// them, so a note saved before a check existed reads and matches as a new
// one would. It reports whether m changed.
func Clean(m *store.Memory) bool {
	text, until := cleanText(m.Text), cleanUntil(m.Until)
	if text == m.Text && until == m.Until {
		return false
	}
	m.Text, m.Until, m.Norm = text, until, Normalize(text)
	return true
}

// CheckUntil puts an until on one line (it is printed as a tag), drops
// format characters, and refuses a long or secret-bearing one.
func CheckUntil(s string) (string, error) {
	s = cleanUntil(s)
	switch {
	case len(s) > MaxUntil:
		return "", refuse("until is %d bytes; say when the note stops holding in under %d", len(s), MaxUntil)
	case HasSecret(s):
		return "", refuse("until looks like it holds a secret (a token or private key); say when the note stops holding")
	}
	return s, nil
}

var scp = regexp.MustCompile(`^(?:[^@/]+@)?([^:/]+):(.+)$`)

// OriginKey names a repo by its origin URL without scheme, credentials, port
// or .git, so every clone and worktree of one repo shares its notes:
// git@github.com:o/r.git and https://github.com/o/r both give github.com/o/r.
// A local origin is an absolute path; a relative one resolves against top.
func OriginKey(raw, top string) string {
	u := strings.TrimSpace(raw)
	trim := func(p string) string { return strings.TrimSuffix(strings.TrimRight(p, "/"), ".git") }
	if strings.Contains(u, "://") {
		if p, err := url.Parse(u); err == nil {
			if p.Scheme == "file" {
				return trim(filepath.Clean(p.Path))
			}
			return strings.ToLower(p.Hostname()) + "/" + trim(strings.TrimLeft(p.Path, "/"))
		}
	}
	if m := scp.FindStringSubmatch(u); m != nil {
		return strings.ToLower(m[1]) + "/" + trim(strings.TrimLeft(m[2], "/"))
	}
	if !filepath.IsAbs(u) {
		u = filepath.Join(top, u)
	}
	return trim(filepath.Clean(u))
}

// LaneKey is the key of a lane's repo, resolving verified renames since submit.
func LaneKey(q store.Q, l *store.Lane) (string, error) {
	if l.OriginURL != "" {
		return store.MemoryRepo(q, OriginKey(l.OriginURL, l.Repo))
	}
	key, err := RepoKey(l.Repo)
	if err != nil {
		return "", err
	}
	return store.MemoryRepo(q, key)
}

// RepoKey is the key of the repo checked out at dir.
func RepoKey(dir string) (string, error) {
	top, u, err := devlane.Origin(dir)
	if err != nil {
		return "", err
	}
	return OriginKey(u, top), nil
}

// Note is a note to add.
type Note struct {
	Scope string // User or Repo
	Repo  string // the repo key, for Repo
	Text  string
	// Tier defaults to Perishable when Until is set, else Pinned for a user
	// note and Aging for a repo note.
	Tier   string
	Until  string
	Source string // FromUser or FromWorker
	LaneID string
	// Corrects names a note a worker found wrong. Confirming this note
	// archives that one.
	Corrects int64
}

// Result is what a change did.
type Result struct {
	Note store.Memory
	// Existing: the text was already a note, which stands for it.
	Existing bool
	// Archived lists notes the change archived: replaced ones, and older
	// ones archived to keep the scope within its budget.
	Archived []store.Memory
}

func tierOf(scope, tier, until, source string) (string, error) {
	if tier == "" {
		switch {
		case until != "":
			tier = Perishable
		case scope == User:
			tier = Pinned
		default:
			tier = Aging
		}
	}
	switch tier {
	case Pinned, Aging, Perishable:
	default:
		return "", refuse("tier must be pinned, aging or perishable, not %q", tier)
	}
	if tier == Perishable && until == "" {
		return "", refuse("a perishable note needs until: when it stops holding, such as a PR landing")
	}
	if tier != Perishable && until != "" {
		return "", refuse("until applies only to a perishable note")
	}
	if tier == Pinned && source == FromWorker {
		return "", refuse("only the user pins notes")
	}
	return tier, nil
}

func scopeName(scope, repo string) string {
	if scope == User {
		return "user memory"
	}
	return "memory for " + repo
}

// Add records a note. A user's note is active at once; a worker's is
// unreviewed, and only a repo note. A note whose text matches one already
// live in its scope stands for that one instead. A worker can't save the
// text of a note the user forgot or rejected. The user restating a note
// reinforces it, confirms it if it is a worker's, and applies any tier or
// until they give. A worker restating one leaves it as it was, unless its
// time is up: then it is archived and the worker's note is new. Older notes
// are archived to keep the scope in budget; if pinned notes alone fill it,
// Add refuses.
func Add(q store.Q, now int64, n Note) (Result, error) {
	var res Result
	text, err := CheckText(n.Text)
	if err != nil {
		return res, err
	}
	if n.Until, err = CheckUntil(n.Until); err != nil {
		return res, err
	}
	switch n.Scope {
	case User:
		if n.Source == FromWorker {
			return res, refuse("a worker writes repo notes only")
		}
		n.Repo = ""
	case Repo:
		if n.Repo == "" {
			return res, refuse("a repo note needs its repo")
		}
		if n.Repo, err = store.MemoryRepo(q, n.Repo); err != nil {
			return res, err
		}
	default:
		return res, refuse("scope must be user or repo, not %q", n.Scope)
	}
	if n.Source != FromWorker {
		n.Source, n.Corrects = FromUser, 0
	}
	tier, err := tierOf(n.Scope, n.Tier, n.Until, n.Source)
	if err != nil {
		return res, err
	}
	if n.Corrects != 0 {
		// A worker may name a note archived since its brief was written; the
		// correction still stands as a note of its own.
		if old, err := store.GetMemory(q, n.Corrects); err != nil || old.Status == Archived ||
			old.Scope != n.Scope || old.Repo != n.Repo || Protected(old) {
			n.Corrects = 0
		} else {
			n.Corrects = old.ID
		}
	}
	norm := Normalize(text)
	same, err := find(q, n.Scope, n.Repo, norm, nil)
	if err != nil {
		return res, err
	}
	if same != nil && n.Source == FromWorker {
		// Archive a note whose time is up, as the next Curate would, so a
		// worker's restatement doesn't depend on when something last curated.
		if reason := Expired(same, now); reason != "" {
			if err := archive(q, now, same, reason, 0); err != nil {
				return res, err
			}
			same = nil
		}
	}
	if same == nil && n.Source == FromWorker {
		if err := dropped(q, n.Scope, n.Repo, norm); err != nil {
			return res, err
		}
	}
	if same != nil && n.Source == FromWorker {
		// A worker restating a note is not the user's word, so its clock stays.
		return Result{Note: *same, Existing: true}, nil
	}
	before, err := sizes(q, n.Scope, n.Repo)
	if err != nil {
		return res, err
	}
	if same != nil {
		res.Existing = true
		same.ReinforcedAt = now
		same.Reinforced++
		if n.Tier != "" || n.Until != "" {
			same.Tier, same.Until = tier, n.Until
		}
		if same.Status == Unreviewed {
			if res.Archived, err = activate(q, now, same); err != nil {
				return res, err
			}
		}
		if err := store.SaveMemory(q, same); err != nil {
			return res, err
		}
		res.Note = *same
		arch, err := fit(q, now, n.Scope, n.Repo, []int64{same.ID}, before)
		res.Archived = append(res.Archived, arch...)
		return res, err
	}
	status := Active
	if n.Source == FromWorker {
		status = Unreviewed
	}
	m := store.Memory{Scope: n.Scope, Repo: n.Repo, Text: text, Norm: norm, Tier: tier, Until: n.Until, Status: status,
		Source: n.Source, LaneID: n.LaneID, Corrects: n.Corrects, CreatedAt: now, ReinforcedAt: now}
	if err := store.InsertMemory(q, &m); err != nil {
		return res, err
	}
	if err := checkSize(&m); err != nil {
		return res, err
	}
	res.Note = m
	res.Archived, err = fit(q, now, n.Scope, n.Repo, []int64{m.ID}, before)
	return res, err
}

// find returns the live note in a scope with this normalized text, skipping
// the ids in skip.
func find(q store.Q, scope, repo, norm string, skip []int64) (*store.Memory, error) {
	ms, err := store.ListMemory(q, store.MemoryFilter{Scope: scope, Repo: repo, Statuses: live})
	if err != nil {
		return nil, err
	}
	for i := range ms {
		if ms[i].Norm == norm && !has(skip, ms[i].ID) {
			return &ms[i], nil
		}
	}
	return nil, nil
}

// Dropped refuses a worker's note for a repo whose text the user dropped,
// unless a live note says the same.
func Dropped(q store.Q, repo, text string) error {
	norm := Normalize(text)
	if same, err := find(q, Repo, repo, norm, nil); err != nil || same != nil {
		return err
	}
	return dropped(q, Repo, repo, norm)
}

// dropped refuses a worker's note the user forgot or rejected. Only the
// user's word brings one back; a note that aged out may be proposed again.
func dropped(q store.Q, scope, repo, norm string) error {
	gone, err := lastArchived(q, scope, repo, norm)
	if err != nil || gone == nil || !droppedByUser(gone) {
		return err
	}
	return refuse("the user dropped this note as #%d (%s); don't save it again. If you found it holds, "+
		"say so in your report.", gone.ID, gone.ArchiveReason)
}

// lastArchived returns the most recently archived note in a scope with
// this normalized text.
func lastArchived(q store.Q, scope, repo, norm string) (*store.Memory, error) {
	ms, err := store.ListMemory(q, store.MemoryFilter{Scope: scope, Repo: repo, Statuses: []string{Archived}})
	if err != nil {
		return nil, err
	}
	var last *store.Memory
	for i := range ms {
		if ms[i].Norm == norm && (last == nil || ms[i].ArchivedAt >= last.ArchivedAt) {
			last = &ms[i]
		}
	}
	return last, nil
}

// Reasons Forget archives a note with.
const (
	forgotten = "forgotten by the user"
	rejected  = "rejected by the user"
)

func droppedByUser(m *store.Memory) bool {
	return strings.HasPrefix(m.ArchiveReason, forgotten) || strings.HasPrefix(m.ArchiveReason, rejected)
}

func has(ids []int64, id int64) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

func archive(q store.Q, now int64, m *store.Memory, reason string, by int64) error {
	m.Status, m.ArchivedAt, m.ArchiveReason, m.ReplacedBy = Archived, now, reason, by
	return store.SaveMemory(q, m)
}

// fit keeps a scope within its budgets, archiving notes that are not pinned,
// least recently reinforced first, never one in keep. It refuses when that is
// not enough for a budget a note in keep counts against, so the caller's
// transaction rolls back. When pinned notes alone had that budget over before
// the change (sizes, measured by the caller), it refuses only a kept note that
// isn't pinned, which the next Curate would archive, or a change that leaves
// more than the pinned notes were: merging or shortening is how the user gets
// back in. Another budget left over by pinned notes is the user's to fix, as
// in Curate, and doesn't block this change.
func fit(q store.Q, now int64, scope, repo string, keep []int64, before map[string]int) ([]store.Memory, error) {
	statuses := []string{Active}
	if scope == Repo {
		statuses = append(statuses, Unreviewed)
	}
	var out []store.Memory
	for _, st := range statuses {
		arch, over, kept, err := trim(q, now, scope, repo, st, keep)
		if err != nil {
			return nil, err
		}
		out = append(out, arch...)
		if over == 0 || len(kept) == 0 {
			continue
		}
		name, budget, was, after := scopeName(scope, repo), Budget(scope, st), before[st], over+Budget(scope, st)
		switch {
		case was <= budget:
			return nil, refuse("%s is full: its pinned notes and this one come to %d bytes, over its %d-byte budget. "+
				"Merge or forget some notes first.", name, after, budget)
		case slices.ContainsFunc(kept, func(m store.Memory) bool { return m.Tier != Pinned }):
			return nil, refuse("%s is full: its pinned notes alone come to %d bytes, over its %d-byte budget, so a note "+
				"that isn't pinned would be archived at once. Merge or forget some pinned notes first.", name, was, budget)
		case after > was:
			return nil, refuse("%s is full: its pinned notes come to %d bytes, over its %d-byte budget, and this would "+
				"make them %d. Shorten it by %d bytes, or merge or forget some notes first.", name, was, budget, after, after-was)
		}
	}
	return out, nil
}

// sizes measures a scope's pinned notes per status, the part of a budget
// trim can't free, for fit.
func sizes(q store.Q, scope, repo string) (map[string]int, error) {
	out := map[string]int{}
	for _, st := range live {
		ms, err := store.ListMemory(q, store.MemoryFilter{Scope: scope, Repo: repo, Statuses: []string{st}})
		if err != nil {
			return nil, err
		}
		out[st] = Size(slices.DeleteFunc(ms, func(m store.Memory) bool { return m.Tier != Pinned }))
	}
	return out, nil
}

// trim archives notes in one scope and status until they fit their budget,
// and returns them, how many bytes remain over, and the notes in keep that
// have this status.
func trim(q store.Q, now int64, scope, repo, status string, keep []int64) ([]store.Memory, int, []store.Memory, error) {
	ms, err := store.ListMemory(q, store.MemoryFilter{Scope: scope, Repo: repo, Statuses: []string{status}})
	if err != nil {
		return nil, 0, nil, err
	}
	var kept []store.Memory
	for _, m := range ms {
		if has(keep, m.ID) {
			kept = append(kept, m)
		}
	}
	over := Size(ms) - Budget(scope, status)
	if over <= 0 {
		return nil, 0, kept, nil
	}
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].ReinforcedAt < ms[j].ReinforcedAt })
	var out []store.Memory
	for i := range ms {
		m := &ms[i]
		if over <= 0 {
			break
		}
		if m.Tier == Pinned || has(keep, m.ID) {
			continue
		}
		size := Size(ms[i : i+1]) // before archiving changes its tag
		if err := archive(q, now, m, "over budget: least recently reinforced", 0); err != nil {
			return nil, 0, nil, err
		}
		over -= size
		out = append(out, *m)
	}
	return out, max(over, 0), kept, nil
}

// Curate cleans notes saved before a text check existed, archives notes that
// aged out, then keeps every scope within its budget. It is idempotent and
// cheap, so it runs before every read that matters. Pinned notes alone over a
// budget are left for the user.
func Curate(q store.Q, now int64) ([]store.Memory, error) {
	ms, err := store.ListMemory(q, store.MemoryFilter{})
	if err != nil {
		return nil, err
	}
	var out []store.Memory
	scopes := map[[2]string]bool{}
	for i := range ms {
		m := &ms[i]
		// Archived notes too, since list_memory shows them and a dropped
		// one is matched by its norm.
		if Clean(m) {
			if err := store.CleanMemory(q, m); err != nil {
				return nil, err
			}
		}
		if !slices.Contains(live, m.Status) {
			continue
		}
		scopes[[2]string{m.Scope, m.Repo}] = true
		if reason := Expired(m, now); reason != "" {
			if err := archive(q, now, m, reason, 0); err != nil {
				return nil, err
			}
			out = append(out, *m)
		}
	}
	keys := make([][2]string, 0, len(scopes))
	for k := range scopes {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+keys[i][1] < keys[j][0]+keys[j][1] })
	for _, k := range keys {
		for _, st := range live {
			if k[0] == User && st == Unreviewed {
				continue
			}
			arch, _, _, err := trim(q, now, k[0], k[1], st, nil)
			if err != nil {
				return nil, err
			}
			out = append(out, arch...)
		}
	}
	return out, nil
}

// Expired says why a live note should be archived now, or "".
func Expired(m *store.Memory, now int64) string {
	idle := now - m.ReinforcedAt
	switch {
	case strings.TrimSpace(m.Text) == "":
		// Saved before invisible characters were dropped, it held only those.
		return "holds no visible text"
	case HasSecret(m.Text) || HasSecret(m.Until):
		// Saved before the check knew its format. Pinned or not, it would
		// go into every brief.
		return "holds a secret (a token or private key)"
	case m.Tier == Perishable && idle >= PerishableDays*day:
		return fmt.Sprintf("perishable, not reinforced in %d days", PerishableDays)
	case m.Status == Unreviewed && idle >= UnreviewedDays*day:
		return fmt.Sprintf("unreviewed for %d days", UnreviewedDays)
	case m.Tier == Aging && idle >= AgingDays*day:
		return fmt.Sprintf("not reinforced in %d days", AgingDays)
	}
	return ""
}

// Stale reports whether an aging note has gone StaleDays without
// reinforcement: still loaded, but worth checking.
func Stale(m *store.Memory, now int64) bool {
	return m.Status == Active && m.Tier == Aging && now-m.ReinforcedAt >= StaleDays*day
}

// Reinforce records that a worker relied on these notes and they held. Ids
// that are unreviewed, archived, expired, unknown or about another repo are
// skipped: only the user's word keeps an unreviewed note past
// UnreviewedDays, and an expired note is archived as soon as anything
// curates, so whether it came back would depend on when a lane last
// launched. It returns those it reinforced.
func Reinforce(q store.Q, now int64, ids []int64, repo string) ([]int64, error) {
	var done []int64
	var reinforced []int64
	for _, id := range ids {
		if has(done, id) {
			continue
		}
		m, err := store.GetMemory(q, id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if m.Status != Active || m.Scope == Repo && m.Repo != repo || Expired(m, now) != "" {
			continue
		}
		if !has(reinforced, m.ID) {
			m.ReinforcedAt = now
			m.Reinforced++
			if err := store.SaveMemory(q, m); err != nil {
				return nil, err
			}
			reinforced = append(reinforced, m.ID)
		}
		done = append(done, id)
	}
	return done, nil
}

func getLive(q store.Q, id int64) (*store.Memory, error) {
	m, err := store.GetMemory(q, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, refuse("there is no note #%d", id)
	}
	if err != nil {
		return nil, err
	}
	if m.Status == Archived {
		return nil, refuse("note #%d is archived (%s); add its text again to save it as a new note", id, m.ArchiveReason)
	}
	return m, nil
}

// Confirm records the user's word that notes hold: an unreviewed note
// becomes active (and archives a note it corrects), and any note counts as
// reinforced. A tier, if given, applies to each.
func Confirm(q store.Q, now int64, ids []int64, tier string) ([]Result, error) {
	if len(ids) == 0 {
		return nil, refuse("name the notes to confirm by id")
	}
	var err error
	if ids, err = canonicalIDs(q, ids); err != nil {
		return nil, err
	}
	for _, id := range ids {
		m, err := getLive(q, id)
		if err != nil {
			return nil, err
		}
		// Confirming both would archive one of them, depending on order.
		if m.Status == Unreviewed && has(ids, m.Corrects) {
			return nil, refuse("#%d says #%d is wrong; confirm one of them", m.ID, m.Corrects)
		}
		if tier == Perishable && m.Tier != Perishable {
			return nil, refuse("confirming can't give #%d an until; revise it with an until to make it perishable", m.ID)
		}
	}
	var out []Result
	for _, id := range ids {
		m, err := getLive(q, id)
		if err != nil {
			return nil, err
		}
		var res Result
		before, err := sizes(q, m.Scope, m.Repo)
		if err != nil {
			return nil, err
		}
		if tier != "" {
			t, err := tierOf(m.Scope, tier, untilFor(tier, m.Until), FromUser)
			if err != nil {
				return nil, err
			}
			m.Tier, m.Until = t, untilFor(t, m.Until)
		}
		if m.Status == Unreviewed {
			if res.Archived, err = activate(q, now, m); err != nil {
				return nil, err
			}
		}
		m.ReinforcedAt = now
		m.Reinforced++
		if err := store.SaveMemory(q, m); err != nil {
			return nil, err
		}
		// Every note in this call holds, so none of them makes room for another.
		arch, err := fit(q, now, m.Scope, m.Repo, ids, before)
		if err != nil {
			return nil, err
		}
		res.Note, res.Archived = *m, append(res.Archived, arch...)
		out = append(out, res)
	}
	return out, nil
}

// activate makes a worker's note active, archiving the note it says is
// wrong as replaced by it. The caller saves m.
func activate(q store.Q, now int64, m *store.Memory) ([]store.Memory, error) {
	m.Status = Active
	if m.Corrects == 0 {
		return nil, nil
	}
	old, err := store.GetMemory(q, m.Corrects)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	// The user may have pinned the note since the worker named it, and a
	// correction saved before Add refused protected targets may name one.
	if err != nil || old.Status == Archived || Protected(old) {
		return nil, err
	}
	if err := archive(q, now, old, fmt.Sprintf("replaced by #%d", m.ID), m.ID); err != nil {
		return nil, err
	}
	return []store.Memory{*old}, nil
}

// Protected says whether a worker's corrects may not name m: a note the user
// pinned or wrote. Confirming a correction archives its target, and a
// plausible one-line replacement of the user's own rule is easy to approve.
func Protected(m *store.Memory) bool {
	return m.Tier == Pinned || m.Source == FromUser
}

func uniq(ids []int64) []int64 {
	var out []int64
	for _, id := range ids {
		if !has(out, id) {
			out = append(out, id)
		}
	}
	return out
}

func canonicalIDs(q store.Q, ids []int64) ([]int64, error) {
	var out []int64
	for _, id := range ids {
		target, err := store.MemoryID(q, id)
		if err != nil {
			return nil, err
		}
		out = append(out, target)
	}
	return uniq(out), nil
}

// untilFor keeps a note's until only for a perishable tier.
func untilFor(tier, until string) string {
	if tier == Perishable {
		return until
	}
	return ""
}

// Forget archives notes at the user's word. Nothing is deleted: list_memory
// with archived shows them, with why.
func Forget(q store.Q, now int64, ids []int64, why string) ([]store.Memory, error) {
	if len(ids) == 0 {
		return nil, refuse("name the notes to forget by id")
	}
	var err error
	if ids, err = canonicalIDs(q, ids); err != nil {
		return nil, err
	}
	var out []store.Memory
	for _, id := range uniq(ids) {
		m, err := getLive(q, id)
		if err != nil {
			return nil, err
		}
		reason := forgotten
		if m.Status == Unreviewed {
			reason = rejected
		}
		if why = strings.TrimSpace(why); why != "" {
			reason += ": " + why
		}
		if err := archive(q, now, m, reason, 0); err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, nil
}

var tierRank = map[string]int{Perishable: 0, Aging: 1, Pinned: 2}

// Revise replaces notes with one new note: one id corrects it, several
// merge them. The new note is the user's and active; the old ones are
// archived as replaced by it. Tier defaults to the strongest of theirs.
func Revise(q store.Q, now int64, ids []int64, text, tier, until string) (Result, error) {
	var res Result
	text, err := CheckText(text)
	if err != nil {
		return res, err
	}
	if len(ids) == 0 {
		return res, refuse("name the notes to replace by id")
	}
	if ids, err = canonicalIDs(q, ids); err != nil {
		return res, err
	}
	var olds []*store.Memory
	var seen []int64
	reinforced := 0
	for _, id := range ids {
		if has(seen, id) {
			continue
		}
		seen = append(seen, id)
		m, err := getLive(q, id)
		if err != nil {
			return res, err
		}
		if len(olds) > 0 && (m.Scope != olds[0].Scope || m.Repo != olds[0].Repo) {
			return res, refuse("#%d and #%d are in different scopes; merge notes of one scope only", olds[0].ID, m.ID)
		}
		olds = append(olds, m)
		reinforced += m.Reinforced
	}
	scope, repo := olds[0].Scope, olds[0].Repo
	if until, err = CheckUntil(until); err != nil {
		return res, err
	}
	if tier == "" && until == "" {
		for _, m := range olds {
			if tier == "" || tierRank[m.Tier] > tierRank[tier] {
				tier = m.Tier
			}
		}
		for _, m := range olds {
			if until == "" && m.Tier == Perishable {
				until = m.Until
			}
		}
		until = untilFor(tier, until)
	}
	if tier, err = tierOf(scope, tier, until, FromUser); err != nil {
		return res, err
	}
	norm := Normalize(text)
	same, err := find(q, scope, repo, norm, ids)
	if err != nil {
		return res, err
	}
	if same != nil {
		return res, refuse("that text is already note #%d; include #%d in the ids to merge them", same.ID, same.ID)
	}
	before, err := sizes(q, scope, repo)
	if err != nil {
		return res, err
	}
	m := store.Memory{Scope: scope, Repo: repo, Text: text, Norm: norm, Tier: tier, Until: until, Status: Active,
		Source: FromUser, CreatedAt: now, ReinforcedAt: now, Reinforced: reinforced}
	if err := store.InsertMemory(q, &m); err != nil {
		return res, err
	}
	if err := checkSize(&m); err != nil {
		return res, err
	}
	for _, old := range olds {
		if err := archive(q, now, old, fmt.Sprintf("replaced by #%d", m.ID), m.ID); err != nil {
			return res, err
		}
		res.Archived = append(res.Archived, *old)
	}
	arch, err := fit(q, now, scope, repo, []int64{m.ID}, before)
	if err != nil {
		return res, err
	}
	res.Note, res.Archived = m, append(res.Archived, arch...)
	return res, nil
}

// Order sorts notes as briefs and listings show them: pinned first, then
// the most recently reinforced.
func Order(ms []store.Memory) {
	sort.SliceStable(ms, func(i, j int) bool {
		pi, pj := ms[i].Tier == Pinned, ms[j].Tier == Pinned
		if pi != pj {
			return pi
		}
		if ms[i].ReinforcedAt != ms[j].ReinforcedAt {
			return ms[i].ReinforcedAt > ms[j].ReinforcedAt
		}
		return ms[i].ID < ms[j].ID
	})
}
