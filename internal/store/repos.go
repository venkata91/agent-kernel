package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Repo is one entry in the repo registry.
type Repo struct {
	Name      string
	Path      string // the checkout's top level
	Origin    string
	Managed   bool   // the kernel cloned Path and removes it with the entry
	Delivery  string // the only delivery a dev lane may use; "" for any
	Base      string // default base branch; "" for origin's default
	Config    string // devlane.RepoConfig as JSON
	CreatedAt int64
	// Account is the gh login the kernel's GitHub calls and git pushes run
	// as, "" for gh's active one. Its own column, not in Config, so an ak
	// from before accounts that rewrites Config can't drop it.
	Account string
}

const repoCols = `name, path, origin, managed, delivery, base, config, created_at, account`

var repoNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidRepoName reports whether name can name a repo. A name has no slash,
// so a submit can tell it from a path.
func ValidRepoName(name string) bool { return repoNameRe.MatchString(name) }

var ErrRepoExists = errors.New("repo already registered")

func InsertRepo(q Q, r *Repo) error {
	if !ValidRepoName(r.Name) {
		return fmt.Errorf("bad repo name %q: use letters, digits, '.', '_' and '-', starting with a letter or digit", r.Name)
	}
	if r.Config == "" {
		r.Config = "{}"
	}
	res, err := q.Exec(`INSERT INTO repos (`+repoCols+`) VALUES (?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		r.Name, r.Path, r.Origin, r.Managed, r.Delivery, r.Base, r.Config, r.CreatedAt, r.Account)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrRepoExists
	}
	return nil
}

func scanRepo(row interface{ Scan(...any) error }) (*Repo, error) {
	var r Repo
	err := row.Scan(&r.Name, &r.Path, &r.Origin, &r.Managed, &r.Delivery, &r.Base, &r.Config, &r.CreatedAt, &r.Account)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &r, err
}

// GetRepo returns the repo named name, or ErrNotFound.
func GetRepo(q Q, name string) (*Repo, error) {
	return scanRepo(q.QueryRow(`SELECT `+repoCols+` FROM repos WHERE name = ?`, name))
}

// RepoAt returns the repo whose checkout is at path, or ErrNotFound.
func RepoAt(q Q, path string) (*Repo, error) {
	return scanRepo(q.QueryRow(`SELECT `+repoCols+` FROM repos WHERE path = ?`, path))
}

// RepoOf is where a directory sits in the registry.
type RepoOf struct {
	// LaneRepo is the repo of the lane whose worktree the directory is, ""
	// when it is no live lane's worktree. Lane is that repo's registration,
	// nil when it has none.
	LaneRepo string
	Lane     *Repo
	// Repo is the registration at the directory itself, nil when none.
	Repo *Repo
}

// Owner is the registration whose settings apply in the directory: its
// lane's repo's when it is a lane worktree, whether or not the worktree was
// registered itself too, else its own. nil when neither is registered.
func (o RepoOf) Owner() *Repo {
	if o.LaneRepo != "" {
		return o.Lane
	}
	return o.Repo
}

// ResolveRepo finds dir in the registry: first as the worktree of a lane
// whose worktree isn't removed, then as a registered checkout. Paths match
// with symlinks resolved on both sides, so a path through a symlink, such as
// a worktree under a symlinked AK_HOME as stored, and git's resolved top
// level name the same directory. Lanes of different repos at one dir are an
// error.
func ResolveRepo(q Q, dir string) (RepoOf, error) {
	var of RepoOf
	// Exact paths first, as the kernel mostly passes them; the resolving
	// scan only on a miss.
	laneRepos, err := laneReposAt(q, dir, `SELECT DISTINCT repo, worktree FROM lanes
		WHERE worktree = ? AND worktree_state != 'removed'`, dir)
	if err == nil && len(laneRepos) == 0 {
		laneRepos, err = laneReposAt(q, dir, `SELECT DISTINCT repo, worktree FROM lanes
			WHERE worktree != '' AND worktree_state != 'removed'`)
	}
	if err != nil {
		return of, err
	}
	for _, r := range laneRepos {
		if of.LaneRepo == "" {
			of.LaneRepo = r
		} else if r != of.LaneRepo && realPath(r) != realPath(of.LaneRepo) {
			return of, fmt.Errorf("lanes of more than one repo have worktree %s", dir)
		}
	}
	if of.Repo, err = repoAtPath(q, dir); err != nil {
		return of, err
	}
	if of.LaneRepo != "" {
		of.Lane, err = repoAtPath(q, of.LaneRepo)
	}
	return of, err
}

// laneReposAt runs query for lanes' repo and worktree rows, and returns
// the repos of those whose worktree is dir.
func laneReposAt(q Q, dir, query string, args ...any) ([]string, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var d string
	var repos []string
	for rows.Next() {
		var repo, wt string
		if err := rows.Scan(&repo, &wt); err != nil {
			return nil, err
		}
		if wt != dir {
			if d == "" {
				d = realPath(dir)
			}
			if realPath(wt) != d {
				continue
			}
		}
		repos = append(repos, repo)
	}
	return repos, rows.Err()
}

// repoAtPath is the repo registered at path, or nil: one registered as path
// itself first, else one whose path resolves to the same directory.
func repoAtPath(q Q, path string) (*Repo, error) {
	r, err := RepoAt(q, path)
	if !errors.Is(err, ErrNotFound) {
		return r, err
	}
	repos, err := ListRepos(q)
	if err != nil {
		return nil, err
	}
	real := realPath(path)
	for i := range repos {
		if realPath(repos[i].Path) == real {
			return &repos[i], nil
		}
	}
	return nil, nil
}

// realPath is p absolute, with symlinks resolved when it exists.
func realPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// ListRepos returns every registered repo by name.
func ListRepos(q Q) ([]Repo, error) {
	rows, err := q.Query(`SELECT ` + repoCols + ` FROM repos ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// UpdateRepo renames the repo named name and sets its delivery and base.
func UpdateRepo(q Q, name, newName, delivery, base string) error {
	if !ValidRepoName(newName) {
		return fmt.Errorf("bad repo name %q", newName)
	}
	if newName != name {
		if _, err := GetRepo(q, newName); err == nil {
			return fmt.Errorf("name %s: %w", newName, ErrRepoExists)
		}
	}
	_, err := q.Exec(`UPDATE repos SET name = ?, delivery = ?, base = ? WHERE name = ?`, newName, delivery, base, name)
	return err
}

func DeleteRepo(q Q, name string) error {
	_, err := q.Exec(`DELETE FROM repos WHERE name = ?`, name)
	return err
}

// SetRepoConfig saves the settings of the repo at path.
func SetRepoConfig(q Q, path, config string) error {
	_, err := q.Exec(`UPDATE repos SET config = ? WHERE path = ?`, config, path)
	return err
}

// SetRepoAccount sets the account of the repo at path.
func SetRepoAccount(q Q, path, account string) error {
	_, err := q.Exec(`UPDATE repos SET account = ? WHERE path = ?`, account, path)
	return err
}

func SetRepoOrigin(q Q, name, origin string) error {
	_, err := q.Exec(`UPDATE repos SET origin = ? WHERE name = ?`, origin, name)
	return err
}

// FreeRepoName is a valid name, not yet taken, made from want: want itself,
// else want-2, want-3 and so on.
func FreeRepoName(q Q, want string) (string, error) {
	want = strings.Trim(badNameChars.ReplaceAllString(want, "-"), "-._")
	if len(want) > 56 {
		want = want[:56]
	}
	if want == "" {
		want = "repo"
	}
	for i := 1; ; i++ {
		name := want
		if i > 1 {
			name = fmt.Sprintf("%s-%d", want, i)
		}
		if _, err := GetRepo(q, name); errors.Is(err, ErrNotFound) {
			return name, nil
		} else if err != nil {
			return "", err
		}
	}
}

var badNameChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// RepoWork lists what keeps the repo at path from leaving the registry: its
// lanes that aren't closed, and submits for it the supervisor hasn't handled.
// A submit records the path it was given, which may be under the top level.
func RepoWork(q Q, path string) (lanes []Lane, submits []int64, err error) {
	all, err := ListLanes(q, "")
	if err != nil {
		return nil, nil, err
	}
	for _, l := range all {
		if l.Repo == path && l.State != "closed" {
			lanes = append(lanes, l)
		}
	}
	rows, err := q.Query(`SELECT id FROM events WHERE type = 'captain.submit' AND status IN ('pending', 'claimed')
		AND (json_extract(payload, '$.repo') = ?1 OR substr(json_extract(payload, '$.repo'), 1, length(?1) + 1) = ?1 || '/')`,
		path)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, nil, err
		}
		submits = append(submits, id)
	}
	return lanes, submits, rows.Err()
}

// RepoFile is the file that held each repo's settings before the registry,
// keyed by the checkout's top level.
const RepoFile = "repos.json"

// RepoFileMeta is set in meta once repos.json has been copied into the
// registry, so it's read only once.
const RepoFileMeta = "repo_file_migrated"

// migrateRepoFile copies the settings in dir's repos.json into the registry,
// one entry per repo, named after its directory. The file stays in place: a
// supervisor started before the registry still reads it until it restarts.
// A path already registered keeps its entry.
func (s *Store) migrateRepoFile(dir string) error {
	if done, err := Meta(s.DB, RepoFileMeta); err != nil || done {
		return err
	}
	path := filepath.Join(dir, RepoFile)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	var at int64
	if fi, err := os.Stat(path); err == nil {
		at = fi.ModTime().Unix()
	}
	paths := make([]string, 0, len(m))
	for p := range m {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return s.Tx(func(tx *sql.Tx) error {
		if done, err := Meta(tx, RepoFileMeta); err != nil || done {
			return err
		}
		for _, p := range paths {
			if _, err := RepoAt(tx, p); err == nil {
				continue
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			name, err := FreeRepoName(tx, filepath.Base(p))
			if err != nil {
				return err
			}
			if err := InsertRepo(tx, &Repo{Name: name, Path: p, Config: string(m[p]), CreatedAt: at}); err != nil {
				return err
			}
		}
		return SetMeta(tx, RepoFileMeta, "1")
	})
}
