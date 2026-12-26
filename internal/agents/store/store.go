package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	p := filepath.Join(dir, "gateway.db")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	f.Close()
	if err = os.Chmod(p, 0600); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", p)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000;
CREATE TABLE IF NOT EXISTS client_contexts (agent TEXT NOT NULL, scope TEXT NOT NULL, generation INTEGER NOT NULL, context_id TEXT NOT NULL, resetting INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(agent,scope));
CREATE TABLE IF NOT EXISTS retired_contexts (agent TEXT NOT NULL, context_id TEXT NOT NULL, PRIMARY KEY(agent,context_id));
CREATE TABLE IF NOT EXISTS tasks (agent TEXT NOT NULL, id TEXT PRIMARY KEY, context_id TEXT NOT NULL, body BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS messages (agent TEXT NOT NULL, id TEXT NOT NULL, hash TEXT NOT NULL, task_id TEXT NOT NULL, PRIMARY KEY(agent,id));
CREATE TABLE IF NOT EXISTS sessions (agent TEXT NOT NULL, context_id TEXT NOT NULL, native_id TEXT NOT NULL, PRIMARY KEY(agent,context_id));
CREATE INDEX IF NOT EXISTS native_sessions ON sessions(agent,native_id);
CREATE TABLE IF NOT EXISTS context_usage(agent TEXT NOT NULL, context_id TEXT NOT NULL, tokens INTEGER NOT NULL, window_size INTEGER NOT NULL, PRIMARY KEY(agent,context_id));
CREATE TABLE IF NOT EXISTS events (seq INTEGER PRIMARY KEY AUTOINCREMENT, task_id TEXT NOT NULL, body BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS task_agent ON tasks(agent);
CREATE TABLE IF NOT EXISTS progress_events (seq INTEGER PRIMARY KEY AUTOINCREMENT, task_id TEXT NOT NULL, body BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS progress_task_seq ON progress_events(task_id,seq);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Get(agent string, id a2a.TaskID) (*a2a.Task, error) {
	var body []byte
	err := s.db.QueryRow(`SELECT body FROM tasks WHERE agent=? AND id=?`, agent, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, a2a.ErrTaskNotFound
	}
	if err != nil {
		return nil, err
	}
	var t a2a.Task
	err = json.Unmarshal(body, &t)
	return &t, err
}

func (s *Store) All(agent string) ([]*a2a.Task, error) {
	rows, err := s.db.Query(`SELECT body FROM tasks WHERE agent=? ORDER BY rowid DESC`, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []*a2a.Task{}
	for rows.Next() {
		var b []byte
		if err = rows.Scan(&b); err != nil {
			return nil, err
		}
		var t a2a.Task
		if err = json.Unmarshal(b, &t); err != nil {
			return nil, err
		}
		result = append(result, &t)
	}
	return result, rows.Err()
}

func (s *Store) Duplicate(agent, id, hash string) (*a2a.Task, error) {
	var oldHash, task string
	err := s.db.QueryRow(`SELECT hash,task_id FROM messages WHERE agent=? AND id=?`, agent, id).Scan(&oldHash, &task)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if oldHash != hash {
		return nil, fmt.Errorf("message ID reused with different content: %w", a2a.ErrInvalidParams)
	}
	return s.Get(agent, a2a.TaskID(task))
}

// Accept atomically registers the message and stores the task before native dispatch.
func (s *Store) Accept(agent, messageID, hash string, task *a2a.Task) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO messages(agent,id,hash,task_id) VALUES(?,?,?,?)`, agent, messageID, hash, task.ID); err != nil {
		return err
	}
	if err = save(tx, agent, task, task); err != nil {
		return err
	}
	return tx.Commit()
}

func save(tx *sql.Tx, agent string, t *a2a.Task, event a2a.Event) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO tasks(agent,id,context_id,body) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET body=excluded.body`, agent, t.ID, t.ContextID, b); err != nil {
		return err
	}
	b, err = json.Marshal(a2a.StreamResponse{Event: event})
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO events(task_id,body) VALUES(?,?)`, t.ID, b)
	return err
}

func (s *Store) Save(agent string, task *a2a.Task, event a2a.Event) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = save(tx, agent, task, event); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Session(agent, contextID string) (string, error) {
	var id string
	err := s.db.QueryRow(`SELECT native_id FROM sessions WHERE agent=? AND context_id=?`, agent, contextID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
func (s *Store) SaveSession(agent, contextID, id string) error {
	_, err := s.db.Exec(`INSERT INTO sessions(agent,context_id,native_id) VALUES(?,?,?) ON CONFLICT(agent,context_id) DO UPDATE SET native_id=excluded.native_id`, agent, contextID, id)
	return err
}

// A process restart does not prove a native task completed. Never redispatch it automatically.
func (s *Store) MarkInterrupted(agent string) error {
	tasks, err := s.All(agent)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if !t.Status.State.Terminal() {
			now := time.Now().UTC()
			t.Status = a2a.TaskStatus{State: a2a.TaskStateFailed, Timestamp: &now, Message: a2a.NewMessageForTask(a2a.MessageRoleAgent, t, a2a.NewTextPart("Gateway restarted; native execution outcome is unconfirmed. The request was not resent. Start a new task in this context after checking the native session."))}
			if err = s.Save(agent, t, t); err != nil {
				return err
			}
		}
	}
	return nil
}

// Progress rows are append-only and independent of the HTTP observer lifetime.
type ProgressRow struct {
	Seq   int64           `json:"seq"`
	Event json.RawMessage `json:"event"`
}

func (s *Store) AppendProgress(taskID a2a.TaskID, body []byte) (int64, error) {
	result, err := s.db.Exec(`INSERT INTO progress_events(task_id,body) VALUES(?,?)`, taskID, body)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}
func (s *Store) Progress(taskID a2a.TaskID, after int64, limit int) ([]ProgressRow, bool, error) {
	rows, err := s.db.Query(`SELECT seq,body FROM progress_events WHERE task_id=? AND seq>? ORDER BY seq LIMIT ?`, taskID, after, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	result := []ProgressRow{}
	bytes := 0
	limited := false
	for rows.Next() {
		var row ProgressRow
		if err = rows.Scan(&row.Seq, &row.Event); err != nil {
			return nil, false, err
		}
		if len(result) > 0 && bytes+len(row.Event) > 4<<20 {
			limited = true
			break
		}
		bytes += len(row.Event)
		result = append(result, row)
	}
	if err = rows.Err(); err != nil {
		return nil, false, err
	}
	more := limited || len(result) > limit
	if len(result) > limit {
		result = result[:limit]
	}
	return result, more, nil
}

func (s *Store) ContextForSession(agent, id string) (string, error) {
	var contextID string
	err := s.db.QueryRow("SELECT context_id FROM sessions WHERE agent=? AND native_id=?", agent, id).Scan(&contextID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return contextID, err
}

func (s *Store) SaveUsage(agent, id string, tokens, window int64) error {
	_, err := s.db.Exec("INSERT OR REPLACE INTO context_usage(agent,context_id,tokens,window_size) VALUES(?,?,?,?)", agent, id, tokens, window)
	return err
}

func (s *Store) Usage(agent, id string) (int64, int64) {
	var tokens, window int64
	_ = s.db.QueryRow("SELECT tokens,window_size FROM context_usage WHERE agent=? AND context_id=?", agent, id).Scan(&tokens, &window)
	return tokens, window
}
