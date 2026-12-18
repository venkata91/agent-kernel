package captain

import (
	"errors"
	"fmt"
	"strings"

	"github.com/venkata91/agent-kernel/internal/memory"
	"github.com/venkata91/agent-kernel/internal/store"
)

type TodoAddArg struct {
	Text    string `json:"text" jsonschema:"the open work to keep"`
	Repo    string `json:"repo,omitempty" jsonschema:"local checkout path or known repo key; omit for cross-repo work"`
	Blocker string `json:"blocker,omitempty" jsonschema:"lane id, PR URL, or free text describing what this waits on"`
}

type TodoListArg struct {
	Repo string `json:"repo,omitempty" jsonschema:"only todos for this checkout or known repo key"`
	All  bool   `json:"all,omitempty" jsonschema:"include completed todos"`
}

type TodoDoneArg struct {
	ID int64 `json:"id" jsonschema:"todo id from list_todos"`
}

func (c *Service) todoRepo(repo string) (string, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return "", nil
	}
	items, err := store.ListTodos(c.S.DB, "", true)
	if err != nil {
		return "", err
	}
	for _, item := range items {
		if item.Repo == repo {
			return repo, nil
		}
	}
	return c.memoryRepo(repo)
}

func (c *Service) AddTodo(repo, text, blocker string) (string, error) {
	text, err := memory.CheckText(text)
	if err != nil {
		return "", err
	}
	blocker = strings.TrimSpace(blocker)
	if blocker != "" {
		if blocker, err = memory.CheckText(blocker); err != nil {
			return "", fmt.Errorf("blocker: %w", err)
		}
	}
	repo, err = c.todoRepo(repo)
	if err != nil {
		return "", err
	}
	id, err := store.AddTodo(c.S.DB, text, repo, blocker, c.now())
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("saved todo #%d. %s shows open work; no lane was started.", id, c.tool("list_todos")), nil
}

func (c *Service) ListTodos(repo string, all bool) (string, error) {
	repo, err := c.todoRepo(repo)
	if err != nil {
		return "", err
	}
	items, err := store.ListTodos(c.S.DB, repo, all)
	if err != nil {
		return "", err
	}
	if len(items) == 0 {
		if all {
			return "no captain todos.", nil
		}
		return "no open captain todos.", nil
	}
	return formatTodos(items), nil
}

func formatTodos(items []store.Todo) string {
	var b strings.Builder
	for _, item := range items {
		state := "waiting"
		switch {
		case item.DoneAt != 0:
			state = fmt.Sprintf("done at %d", item.DoneAt)
		case item.Ready:
			state = "ready"
		}
		fmt.Fprintf(&b, "- #%d (%s; created at %d)", item.ID, state, item.CreatedAt)
		if item.Repo != "" {
			fmt.Fprintf(&b, " repo %q", item.Repo)
		}
		fmt.Fprintf(&b, " %s\n", item.Text)
		if item.Blocker != "" {
			fmt.Fprintf(&b, "  blocker: %s\n", item.Blocker)
		}
	}
	return b.String()
}

func (c *Service) DoneTodo(id int64) (string, error) {
	if id <= 0 {
		return "", errors.New("give a positive todo id from list_todos")
	}
	if err := store.DoneTodo(c.S.DB, id, c.now()); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", fmt.Errorf("no todo #%d: %s shows the saved todos", id, c.tool("list_todos"))
		}
		return "", err
	}
	return fmt.Sprintf("done todo #%d; kept in %s with all.", id, c.tool("list_todos")), nil
}
