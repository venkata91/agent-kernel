package store

import (
	"context"
	"database/sql"
	"errors"
)

// Read runs fn in one deferred read transaction. Unlike Tx it takes no
// SQLite write lock, so a snapshot does not hold up the supervisor.
func (s *Store) Read(fn func(Q) error) error {
	ctx := context.Background()
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// BeginTx uses this store's _txlock=immediate, even for ReadOnly.
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, "ROLLBACK")
	if err := fn(readConn{conn}); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

type readConn struct{ conn *sql.Conn }

func (r readConn) Exec(string, ...any) (sql.Result, error) {
	return nil, errors.New("writes are not allowed in a read transaction")
}

func (r readConn) Query(query string, args ...any) (*sql.Rows, error) {
	return r.conn.QueryContext(context.Background(), query, args...)
}

func (r readConn) QueryRow(query string, args ...any) *sql.Row {
	return r.conn.QueryRowContext(context.Background(), query, args...)
}
