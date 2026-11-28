package claude

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// Claude Code shows an interactive trust dialog for a directory it has not
// seen, and --dangerously-skip-permissions does not skip it in interactive
// mode. The dialog defaults to "exit", so a kernel cannot answer it; trust
// must be on record before launch.
//
// Trust registers only the worktree's own entry (Claude Code's trust check
// walks up from the working directory to it) and never sets the external
// CLAUDE.md import approval, which stays the user's decision.

// StorePath is the Claude Code config file holding per-project trust.
func StorePath() (string, error) {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir != "" && !filepath.IsAbs(dir) {
		return "", fmt.Errorf("CLAUDE_CONFIG_DIR %q is relative, so the store Claude Code reads is ambiguous", dir)
	}
	if dir == "" {
		dir = os.Getenv("HOME")
	}
	if dir == "" {
		return "", errors.New("neither CLAUDE_CONFIG_DIR nor HOME is set")
	}
	return filepath.Join(dir, ".claude.json"), nil
}

// Trust records hasTrustDialogAccepted for worktree, which must be the top of
// a linked git worktree. Anything else (a primary checkout, a subdirectory, a
// plain directory) is refused, so the kernel only ever trusts the directories
// it created.
func Trust(worktree string) error {
	key, err := linkedWorktree(worktree)
	if err != nil {
		return err
	}
	store, err := StorePath()
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(store); err == nil {
		store = real
	}
	if fi, err := os.Stat(store); err == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", store)
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
			return fmt.Errorf("%s is not owned by this user", store)
		}
	}
	// Claude Code may rewrite the store at any moment. Write only if the file
	// is unchanged since it was read, and confirm the flag survived.
	for i := 0; i < 3; i++ {
		done, err := trustOnce(store, key)
		if err != nil || done {
			return err
		}
	}
	return fmt.Errorf("%s kept changing; trust for %s not recorded", store, key)
}

func linkedWorktree(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	cmd := exec.Command("git", "-C", real, "rev-parse", "--show-toplevel", "--absolute-git-dir", "--git-common-dir")
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); !matches(k, gitRepoVars) {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s is not a git worktree: %w", real, err)
	}
	f := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(f) != 3 {
		return "", fmt.Errorf("unexpected rev-parse output for %s", real)
	}
	common := f[2]
	if !filepath.IsAbs(common) {
		common = filepath.Join(real, common)
	}
	top, _ := filepath.EvalSymlinks(f[0])
	gitDir, _ := filepath.EvalSymlinks(f[1])
	common, _ = filepath.EvalSymlinks(common)
	if top != real {
		return "", fmt.Errorf("%s is not the top of its worktree (%s)", real, top)
	}
	if gitDir == common {
		return "", fmt.Errorf("%s is a primary checkout, not a linked worktree", real)
	}
	return real, nil
}

func trustOnce(store, key string) (bool, error) {
	orig, err := os.ReadFile(store)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	before := sha256.Sum256(orig)
	root := []kv{}
	if len(bytes.TrimSpace(orig)) > 0 {
		if root, err = decodeObject(orig); err != nil {
			return false, fmt.Errorf("%s: %w", store, err)
		}
	}
	projects := []kv{}
	if raw, ok := get(root, "projects"); ok {
		if projects, err = decodeObject(raw); err != nil {
			return false, fmt.Errorf("%s projects: %w", store, err)
		}
	}
	entry := []kv{}
	if raw, ok := get(projects, key); ok {
		if e, err := decodeObject(raw); err == nil {
			entry = e
		}
	}
	entry = set(entry, "hasTrustDialogAccepted", json.RawMessage("true"))
	projects = set(projects, key, encodeObject(entry))
	root = set(root, "projects", encodeObject(projects))

	// Claude Code writes the store two-space indented; match it so a trust
	// write does not reformat the whole file.
	var out bytes.Buffer
	if err := json.Indent(&out, encodeObject(root), "", "  "); err != nil {
		return false, err
	}
	if len(orig) == 0 || bytes.HasSuffix(orig, []byte("\n")) {
		out.WriteByte('\n')
	}

	var rnd [8]byte
	rand.Read(rnd[:])
	tmp := filepath.Join(filepath.Dir(store), ".claude.json.ak-trust."+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	_, werr := f.Write(out.Bytes())
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(tmp)
		return false, werr
	}
	now, err := os.ReadFile(store)
	if (err == nil || os.IsNotExist(err)) && sha256.Sum256(now) != before {
		os.Remove(tmp)
		return false, nil
	}
	if err := os.Rename(tmp, store); err != nil {
		os.Remove(tmp)
		return false, err
	}
	return trusted(store, key), nil
}

func trusted(store, key string) bool {
	data, err := os.ReadFile(store)
	if err != nil {
		return false
	}
	var v struct {
		Projects map[string]struct {
			HasTrustDialogAccepted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	return json.Unmarshal(data, &v) == nil && v.Projects[key].HasTrustDialogAccepted
}

// kv is one member of a JSON object. The store is edited as ordered members
// so keys keep their order and untouched values keep their exact bytes.
type kv struct {
	K string
	V json.RawMessage
}

func decodeObject(data []byte) ([]kv, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("not a JSON object")
	}
	var out []kv
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, kv{tok.(string), v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return out, nil
}

func encodeObject(o []kv) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	b.WriteByte('{')
	for i, m := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		enc.Encode(m.K) // appends a newline, which Indent discards
		b.WriteByte(':')
		var c bytes.Buffer
		json.Compact(&c, m.V)
		b.Write(c.Bytes())
	}
	b.WriteByte('}')
	return b.Bytes()
}

func get(o []kv, k string) (json.RawMessage, bool) {
	for _, m := range o {
		if m.K == k {
			return m.V, true
		}
	}
	return nil, false
}

func set(o []kv, k string, v json.RawMessage) []kv {
	for i := range o {
		if o[i].K == k {
			o[i].V = v
			return o
		}
	}
	return append(o, kv{k, v})
}
