package store

import (
	"database/sql"
	"errors"
)

type ClientContext struct {
	Scope      string `json:"scope"`
	Generation int64  `json:"generation"`
	ContextID  string `json:"contextId"`
	Resetting  bool   `json:"resetting"`
}

func (s *Store) ClientContext(agent, scope string) (*ClientContext, error) {
	c := &ClientContext{Scope: scope}
	err := s.db.QueryRow(`SELECT generation,context_id,resetting FROM client_contexts WHERE agent=? AND scope=?`, agent, scope).Scan(&c.Generation, &c.ContextID, &c.Resetting)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}
func (s *Store) SaveClientContext(agent string, c *ClientContext) error {
	_, err := s.db.Exec(`INSERT INTO client_contexts(agent,scope,generation,context_id,resetting) VALUES(?,?,?,?,?) ON CONFLICT(agent,scope) DO UPDATE SET generation=excluded.generation,context_id=excluded.context_id,resetting=excluded.resetting`, agent, c.Scope, c.Generation, c.ContextID, c.Resetting)
	return err
}
func (s *Store) RetireContext(agent, contextID string) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO retired_contexts(agent,context_id) VALUES(?,?)`, agent, contextID)
	return err
}
func (s *Store) ContextRetired(agent, contextID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM retired_contexts WHERE agent=? AND context_id=?`, agent, contextID).Scan(&n)
	return n > 0, err
}
func (s *Store) PurgeContext(agent, contextID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM events WHERE task_id IN (SELECT id FROM tasks WHERE agent=? AND context_id=?)`,
		`DELETE FROM progress_events WHERE task_id IN (SELECT id FROM tasks WHERE agent=? AND context_id=?)`,
		`DELETE FROM messages WHERE agent=? AND task_id IN (SELECT id FROM tasks WHERE agent=? AND context_id=?)`,
		`DELETE FROM tasks WHERE agent=? AND context_id=?`,
		`DELETE FROM context_usage WHERE agent=? AND context_id=?`,
		`DELETE FROM sessions WHERE agent=? AND context_id=?`,
	} {
		args := []any{agent, contextID}
		if q == `DELETE FROM messages WHERE agent=? AND task_id IN (SELECT id FROM tasks WHERE agent=? AND context_id=?)` {
			args = []any{agent, agent, contextID}
		}
		if _, err = tx.Exec(q, args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) ContextManaged(agent, contextID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM client_contexts WHERE agent=? AND context_id=?`, agent, contextID).Scan(&n)
	return n > 0, err
}
