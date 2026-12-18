package store

// Todo is captain work kept outside lanes until the user chooses to act.
// Ready is derived from the current stored blocker state, never a forge call.
type Todo struct {
	ID        int64  `json:"id"`
	Text      string `json:"text"`
	Repo      string `json:"repo,omitempty"`
	Blocker   string `json:"blocker,omitempty"`
	CreatedAt int64  `json:"created_at"`
	DoneAt    int64  `json:"done_at,omitempty"`
	Ready     bool   `json:"ready"`
}

func AddTodo(q Q, text, repo, blocker string, now int64) (int64, error) {
	r, err := q.Exec(`INSERT INTO captain_todos (text, repo, blocker, created_at) VALUES (?,?,?,?)`,
		text, repo, blocker, now)
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

// ListTodos returns oldest first, optionally including completed work.
func ListTodos(q Q, repo string, all bool) ([]Todo, error) {
	rows, err := q.Query(`SELECT t.id, t.text, t.repo, t.blocker, t.created_at, t.done_at,
		(t.blocker = '' OR EXISTS (SELECT 1 FROM lanes l WHERE l.id = t.blocker AND l.state = 'closed')
		OR EXISTS (SELECT 1 FROM forge_prs f WHERE f.pr_url = t.blocker AND f.read_at > 0
			AND CASE WHEN json_valid(f.status) THEN json_extract(f.status, '$.state') = 'MERGED' ELSE 0 END))
		FROM captain_todos t WHERE (? = '' OR t.repo = ?) AND (? OR t.done_at = 0)
		ORDER BY t.created_at, t.id`, repo, repo, all)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Todo{}
	for rows.Next() {
		var t Todo
		if err := rows.Scan(&t.ID, &t.Text, &t.Repo, &t.Blocker, &t.CreatedAt, &t.DoneAt, &t.Ready); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DoneTodo keeps the first completion time on retries.
func DoneTodo(q Q, id, now int64) error {
	r, err := q.Exec(`UPDATE captain_todos SET done_at = CASE WHEN done_at = 0 THEN ? ELSE done_at END WHERE id = ?`,
		now, id)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}
