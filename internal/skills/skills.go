// Package skills pins the version of the software-factory-skills pack that
// workers load. A pin names a tag of the pack's repo and the commit it points
// at. Each pinned version is cloned once into AK_HOME/skills/<tag>-<sha12>, and a
// lane keeps the version it first launched with.
package skills

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/venkata91/agent-kernel/internal/adapter/term"
	"github.com/venkata91/agent-kernel/internal/gitenv"
	"github.com/venkata91/agent-kernel/internal/lane"
	"github.com/venkata91/agent-kernel/internal/store"
)

// DefaultRepo is the pack's repo when a pin names none.
const DefaultRepo = "https://github.com/venkata91/software-factory-skills"

// MetaKey holds the current pin in meta, as JSON.
const MetaKey = "skills_pin"

// Plugin is the plugin in the pack that workers load.
const Plugin = "factory-worker"

const ReviewerPlugin = "factory-reviewer"

// Reviewer presence is recorded at pin time. Empty means an older pin did
// not record it, so the clone must still be inspected.
const (
	ReviewerPresent = "present"
	ReviewerAbsent  = "absent"
)

// LanePlugin maps lane kinds to plugins. Judges load no pack.
func LanePlugin(kind string) string {
	switch kind {
	case lane.KindDev:
		return Plugin
	case lane.KindReport, lane.KindReview:
		return ReviewerPlugin
	}
	return ""
}

// Pin is a tag of the pack's repo and the commit it pointed at when pinned.
type Pin struct {
	Repo     string `json:"repo"`
	Tag      string `json:"tag"`
	SHA      string `json:"sha"`
	Reviewer string `json:"reviewer,omitempty"`
}

// Version is how a lane records the pin: tag@sha.
func (p Pin) Version() string { return p.Tag + "@" + p.SHA }

// ParseVersion splits a lane's tag@sha.
func ParseVersion(v string) (tag, sha string, ok bool) {
	tag, sha, ok = strings.Cut(v, "@")
	return tag, sha, ok && tag != "" && sha != ""
}

// Short is a lane's version as people read it, tag@sha7, or none.
func Short(v string) string {
	tag, sha, ok := ParseVersion(v)
	if !ok {
		return "none"
	}
	return tag + "@" + sha[:min(7, len(sha))]
}

// Dir is where a version's clone lives: its tag and the start of its
// commit, so two versions of one tag, from two repos say, each keep their own.
func Dir(home string, p Pin) string {
	return filepath.Join(home, "skills", p.Tag+"-"+p.SHA[:min(12, len(p.SHA))])
}

// PluginDir is the worker plugin inside a version's clone.
func PluginDir(home string, p Pin) string { return filepath.Join(Dir(home, p), "plugins", Plugin) }

// LaneDir selects and validates a plugin from a checked clone. Legacy pins
// with no valid reviewer plugin return no pack for report and review lanes.
// requireReviewer preserves a reviewer version recorded by an earlier run.
func LaneDir(home string, p Pin, kind string, requireReviewer bool) (string, error) {
	plugin := LanePlugin(kind)
	if plugin == "" {
		return "", nil
	}
	reviewer := p.Reviewer
	if requireReviewer {
		reviewer = ReviewerPresent
	}
	dir := filepath.Join(Dir(home, p), "plugins", plugin)
	if plugin == ReviewerPlugin {
		if reviewer == ReviewerAbsent {
			return "", nil
		}
		if _, err := os.Stat(dir); os.IsNotExist(err) && reviewer != ReviewerPresent {
			return "", nil
		} else if err != nil {
			return "", err
		}
	}
	if err := validatePlugin(Dir(home, p), p.Tag, plugin); err != nil {
		var invalid invalidPluginError
		if plugin == ReviewerPlugin && reviewer == "" && errors.As(err, &invalid) {
			return "", nil
		}
		return "", unavailable(p, err)
	}
	return dir, nil
}

// Current reads the pin; ok is false when none is set.
func Current(q store.Q) (p Pin, ok bool, err error) {
	v, ok, err := store.MetaValue(q, MetaKey)
	if err != nil || !ok {
		return p, false, err
	}
	if err := json.Unmarshal([]byte(v), &p); err != nil {
		return p, false, fmt.Errorf("meta %s: %w", MetaKey, err)
	}
	return p, true, nil
}

// tagName keeps a tag to one plain path element.
var tagName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

// PinTag is Fetch then Save.
func PinTag(q store.Q, home, repo, tag string) (Pin, error) {
	p, err := Fetch(home, repo, tag)
	if err != nil {
		return Pin{}, err
	}
	return p, Save(q, p)
}

// Fetch resolves tag in repo ("" is DefaultRepo), clones it if this home has
// no clone yet and checks it holds the worker plugin. It saves nothing.
func Fetch(home, repo, tag string) (Pin, error) {
	if repo == "" {
		repo = DefaultRepo
	}
	if !tagName.MatchString(tag) || strings.Contains(tag, "..") {
		return Pin{}, fmt.Errorf("tag %q isn't a plain tag name", tag)
	}
	repo, err := absRepo(repo)
	if err != nil {
		return Pin{}, err
	}
	sha, err := resolve(repo, tag)
	if err != nil {
		return Pin{}, err
	}
	p := Pin{Repo: repo, Tag: tag, SHA: sha}
	if err := ensure(context.Background(), home, p, true); err != nil {
		return Pin{}, err
	}
	p.Reviewer = ReviewerAbsent
	if _, err := os.Stat(filepath.Join(Dir(home, p), "plugins", ReviewerPlugin)); err == nil {
		p.Reviewer = ReviewerPresent
	} else if !os.IsNotExist(err) {
		return Pin{}, err
	}
	return p, nil
}

// absRepo makes a local repo path absolute, since the supervisor runs git in
// another dir. A URL or an scp-style host:path stays as given.
func absRepo(repo string) (string, error) {
	if strings.Contains(repo, "://") {
		return repo, nil
	}
	if colon := strings.IndexByte(repo, ':'); colon > 0 {
		if slash := strings.IndexByte(repo, '/'); slash < 0 || colon < slash {
			return repo, nil
		}
	}
	return filepath.Abs(repo)
}

// Save makes p the pin.
func Save(q store.Q, p Pin) error {
	b, _ := json.Marshal(p)
	return store.SetMeta(q, MetaKey, string(b))
}

// Unpin clears the pin and returns the one it cleared; ok is false when none
// was set. Clones stay, since lanes that launched with them keep them.
func Unpin(q store.Q) (p Pin, ok bool, err error) {
	if p, ok, err = Current(q); err != nil || !ok {
		return p, ok, err
	}
	return p, true, store.ClearMeta(q, MetaKey)
}

// Check confirms p's clone holds its unchanged commit without touching the network.
// missing is true when there is no clone, which Ensure makes.
func Check(home string, p Pin) (missing bool, err error) {
	dir := Dir(home, p)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return true, nil
	} else if err != nil {
		return false, unavailable(p, err)
	}
	return false, unavailable(p, check(context.Background(), dir, p, false))
}

// Ensure makes sure p's commit is cloned at Dir(home, p), cloning it again
// if the dir is gone.
func Ensure(ctx context.Context, home string, p Pin) error {
	return unavailable(p, ensure(ctx, home, p, false))
}

func unavailable(p Pin, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("skills %s unavailable: %w", Short(p.Version()), err)
}

// ensure clones p if its dir is missing. A pin clones the tag it just
// resolved, and a clone made again for a lane fetches the recorded commit, so
// it works after the tag is gone.
func ensure(ctx context.Context, home string, p Pin, byTag bool) error {
	dir := Dir(home, p)
	if _, err := os.Stat(dir); err == nil {
		return check(ctx, dir, p, byTag)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(dir), "."+p.Tag+".tmp-"+randHex())
	defer os.RemoveAll(tmp)
	clone := cloneCommit
	if byTag {
		clone = cloneTag
	}
	if err := clone(ctx, tmp, p); err != nil {
		return err
	}
	// The clone may come from a repo other than the one pinned, so trust
	// only the commit it holds.
	if head, err := runCtx(ctx, tmp, "rev-parse", "HEAD"); err != nil {
		return err
	} else if head != p.SHA {
		return fmt.Errorf("the clone of %s holds commit %s, not %s", p.Repo, head, p.SHA)
	}
	if byTag {
		if err := validate(tmp, p.Tag); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, dir); err != nil {
		// Another process cloned it first.
		if _, serr := os.Stat(dir); serr == nil {
			return check(ctx, dir, p, byTag)
		}
		return err
	}
	return nil
}

// cloneTag clones p's tag, and fetches p's commit if the tag moved since.
func cloneTag(ctx context.Context, tmp string, p Pin) error {
	if _, err := runCtx(ctx, "", "clone", "--quiet", "--depth", "1", "--branch", p.Tag, "-c", "advice.detachedHead=false",
		p.Repo, tmp); err != nil {
		return err
	}
	head, err := runCtx(ctx, tmp, "rev-parse", "HEAD")
	if err != nil || head == p.SHA {
		return err
	}
	if _, err := runCtx(ctx, tmp, "fetch", "--quiet", "--depth", "1", "origin", p.SHA); err != nil {
		return fmt.Errorf("%s now points at %s, and commit %s can't be fetched: %w", p.Tag, head, p.SHA, err)
	}
	_, err = runCtx(ctx, tmp, "checkout", "--quiet", "--detach", p.SHA)
	return err
}

// cloneCommit fetches p's commit by its sha and checks it out. A server that
// won't serve a commit by sha gets a fetch of its branches and tags instead.
func cloneCommit(ctx context.Context, tmp string, p Pin) error {
	if _, err := runCtx(ctx, "", "init", "--quiet", tmp); err != nil {
		return err
	}
	if _, err := runCtx(ctx, tmp, "remote", "add", "origin", p.Repo); err != nil {
		return err
	}
	if _, err := runCtx(ctx, tmp, "fetch", "--quiet", "--depth", "1", "origin", p.SHA); err != nil {
		if _, ferr := runCtx(ctx, tmp, "fetch", "--quiet", "--tags", "origin"); ferr != nil {
			return fmt.Errorf("commit %s can't be fetched from %s: %w", p.SHA, p.Repo, err)
		}
	}
	_, err := runCtx(ctx, tmp, "checkout", "--quiet", "--detach", p.SHA)
	return err
}

// check confirms an existing clone holds p's commit, with nothing changed,
// added or left in its tree. Pinning also validates both plugins. Launches
// validate only the selected plugin, after any shared clone job finishes.
func check(ctx context.Context, dir string, p Pin, pinning bool) error {
	head, err := runCtx(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if head != p.SHA {
		return fmt.Errorf("%s holds commit %s, not %s: move the dir aside, and the next launch clones it again", dir, head, p.SHA)
	}
	st, err := runCtx(ctx, dir, "status", "--porcelain", "--ignored", "--untracked-files=all")
	if err != nil {
		return err
	}
	if st != "" {
		files := strings.Split(st, "\n")
		more := ""
		if len(files) > 3 {
			files, more = files[:3], fmt.Sprintf(" and %d more", len(files)-3)
		}
		return fmt.Errorf("%s has changes in its tree (%s%s). Workers load these files, so the kernel won't use "+
			"or replace them: move the dir aside, and the next launch clones it again", dir, strings.Join(files, ", "), more)
	}
	if pinning {
		return validate(dir, p.Tag)
	}
	return nil
}

// validate requires the worker plugin and checks the reviewer plugin when present.
func validate(dir, tag string) error {
	if err := validatePlugin(dir, tag, Plugin); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins", ReviewerPlugin)); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	return validatePlugin(dir, tag, ReviewerPlugin)
}

type invalidPluginError string

func (e invalidPluginError) Error() string { return string(e) }

func validatePlugin(dir, tag, plugin string) error {
	skills := filepath.Join(dir, "plugins", plugin, "skills")
	empty := invalidPluginError(fmt.Sprintf("tag %s has no skills in plugins/%s/skills", tag, plugin))
	info, err := os.Stat(skills)
	if os.IsNotExist(err) {
		return empty
	} else if err != nil {
		return err
	} else if !info.IsDir() {
		return empty
	}
	entries, err := os.ReadDir(skills)
	if err != nil {
		return err
	}
	found := false
	for _, entry := range entries {
		p := filepath.Join(skills, entry.Name())
		info, err := os.Stat(p)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			continue
		}
		p = filepath.Join(p, "SKILL.md")
		if _, err := os.Lstat(p); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		found = true
		rest, ok := bytes.CutPrefix(b, []byte("---\n"))
		fm, _, closed := bytes.Cut(rest, []byte("\n---\n"))
		var meta struct{ Name, Description string }
		if !ok || !closed || yaml.Unmarshal(fm, &meta) != nil || meta.Name == "" || meta.Description == "" {
			rel, _ := filepath.Rel(dir, p)
			return invalidPluginError(fmt.Sprintf("tag %s: %s has no frontmatter with a name and a description", tag, rel))
		}
	}
	if !found {
		return empty
	}
	return nil
}

// resolve finds the commit tag points at in repo, peeling an annotated tag.
func resolve(repo, tag string) (string, error) {
	out, err := run("", "ls-remote", "--tags", repo, "refs/tags/"+tag, "refs/tags/"+tag+"^{}")
	if err != nil {
		return "", err
	}
	var sha string
	for _, line := range strings.Split(out, "\n") {
		id, ref, _ := strings.Cut(line, "\t")
		switch ref {
		case "refs/tags/" + tag + "^{}":
			return id, nil
		case "refs/tags/" + tag:
			sha = id
		}
	}
	if sha == "" {
		return "", fmt.Errorf("no tag %s in %s", tag, repo)
	}
	return sha, nil
}

var gitTimeout = 2 * time.Minute

// run runs git without the repo variables a hook may have set and without
// prompting, and returns its trimmed output, or its output in the error.
func run(dir string, args ...string) (string, error) {
	return runCtx(context.Background(), dir, args...)
}

func runCtx(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	// A cancel or timeout kills git's whole group: a transport child left
	// holding the output pipe would otherwise keep Wait blocked.
	cmd := term.Bounded(ctx, "git", args...)
	cmd.Env = append(gitenv.Without(os.Environ(), gitenv.RepoVars()), "GIT_TERMINAL_PROMPT=0")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New("git " + args[0] + ": " + msg)
	}
	return strings.TrimSpace(out.String()), nil
}

func randHex() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}
