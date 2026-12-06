package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepoRegistry(t *testing.T) {
	s := open(t)
	r := &Repo{Name: "web", Path: "/src/web", Origin: "git@x:web.git", Delivery: "local", Base: "dev", CreatedAt: 5}
	if err := InsertRepo(s.DB, r); err != nil {
		t.Fatal(err)
	}
	if err := InsertRepo(s.DB, &Repo{Name: "web", Path: "/other"}); !errors.Is(err, ErrRepoExists) {
		t.Fatalf("same name: %v", err)
	}
	if err := InsertRepo(s.DB, &Repo{Name: "web2", Path: "/src/web"}); !errors.Is(err, ErrRepoExists) {
		t.Fatalf("same path: %v", err)
	}
	for _, bad := range []string{"", "a/b", ".x", "-x", strings.Repeat("a", 65)} {
		if err := InsertRepo(s.DB, &Repo{Name: bad, Path: "/p/" + bad}); err == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	got, err := GetRepo(s.DB, "web")
	if err != nil || *got != (Repo{Name: "web", Path: "/src/web", Origin: "git@x:web.git", Delivery: "local", Base: "dev",
		Config: "{}", CreatedAt: 5}) {
		t.Fatalf("%+v %v", got, err)
	}
	if at, err := RepoAt(s.DB, "/src/web"); err != nil || at.Name != "web" {
		t.Fatalf("%+v %v", at, err)
	}
	if err := SetRepoConfig(s.DB, "/src/web", `{"no_checks":true}`); err != nil {
		t.Fatal(err)
	}
	if name, err := FreeRepoName(s.DB, "web"); err != nil || name != "web-2" {
		t.Fatalf("%q %v", name, err)
	}
	if name, _ := FreeRepoName(s.DB, "my repo!"); name != "my-repo" {
		t.Fatalf("%q", name)
	}
	InsertRepo(s.DB, &Repo{Name: "api", Path: "/src/api"})
	list, err := ListRepos(s.DB)
	if err != nil || len(list) != 2 || list[0].Name != "api" || list[1].Config != `{"no_checks":true}` {
		t.Fatalf("%+v %v", list, err)
	}
	if err := DeleteRepo(s.DB, "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := GetRepo(s.DB, "web"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestRepoWork(t *testing.T) {
	s := open(t)
	for _, l := range []Lane{
		{ID: "l1", Repo: "/src/web", State: "running"},
		{ID: "l2", Repo: "/src/web", State: "closed"},
		{ID: "l3", Repo: "/src/web2", State: "done"},
	} {
		l.Pack, l.Title, l.Task, l.BaseBranch, l.Branch = "dev", "t", "t", "main", "ak/"+l.ID
		if err := InsertLane(s.DB, &l); err != nil {
			t.Fatal(err)
		}
	}
	for _, repo := range []string{"/src/web", "/src/web/sub", "/src/webby"} {
		InsertEvent(s.DB, 1, NewEvent{Source: "captain", Type: "captain.submit", DedupKey: "s" + repo,
			Payload: map[string]string{"repo": repo}})
	}
	lanes, submits, err := RepoWork(s.DB, "/src/web")
	if err != nil || len(lanes) != 1 || lanes[0].ID != "l1" || len(submits) != 2 {
		t.Fatalf("%+v %v %v", lanes, submits, err)
	}
}

func TestMigrateRepoFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, RepoFile)
	os.WriteFile(file, []byte(`{"/src/web": {"checks": ["make test"], "judge": {}}, "/x/web": {"review": true}}`), 0o600)
	s, err := Open(filepath.Join(dir, "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	list, err := ListRepos(s.DB)
	if err != nil || len(list) != 2 {
		t.Fatalf("%+v %v", list, err)
	}
	// Sorted by path, so /src/web takes the name second.
	if list[0].Name != "web" || list[0].Path != "/src/web" || !strings.Contains(list[0].Config, `"judge"`) ||
		list[1].Name != "web-2" || list[1].Path != "/x/web" {
		t.Fatalf("%+v", list)
	}
	// An older supervisor still running reads the file until it restarts.
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("repos.json gone: %v", err)
	}

	// Later opens don't import it again: a removed repo stays removed, and
	// a file an older ak changes adds nothing.
	if err := DeleteRepo(s.DB, "web-2"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(file, []byte(`{"/src/web": {"no_checks": true}, "/x/web": {}, "/new": {}}`), 0o600)
	s2, err := Open(filepath.Join(dir, "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if s2.RepoFileErr != nil {
		t.Fatal(s2.RepoFileErr)
	}
	if r, _ := RepoAt(s2.DB, "/src/web"); r == nil || strings.Contains(r.Config, "no_checks") {
		t.Fatalf("%+v", r)
	}
	for _, p := range []string{"/x/web", "/new"} {
		if r, err := RepoAt(s2.DB, p); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: %+v %v", p, r, err)
		}
	}
}

func TestMigrateRepoFileBad(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, RepoFile), []byte("{"), 0o600)
	s, err := Open(filepath.Join(dir, "ak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.RepoFileErr == nil || !strings.Contains(s.RepoFileErr.Error(), RepoFile) {
		t.Fatalf("%v", s.RepoFileErr)
	}
	if _, err := os.Stat(filepath.Join(dir, RepoFile)); err != nil {
		t.Fatal(err)
	}
}
