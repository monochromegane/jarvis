package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"time"

	"github.com/mattn/go-sqlite3"

	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

const schema = `
CREATE TABLE tasks (
  id          TEXT PRIMARY KEY,
  parent_id   TEXT REFERENCES tasks(id),
  title       TEXT NOT NULL,
  kind        TEXT NOT NULL CHECK (kind IN ('dev','review','research')),
  phase       TEXT NOT NULL CHECK (phase IN ('queued','active','done','cleaned_up')),
  request     TEXT NOT NULL,
  dir         TEXT NOT NULL,
  rex_session TEXT, rex_window TEXT, rex_block TEXT,
  claude_id   TEXT,
  created_at  TEXT NOT NULL,
  updated_at  TEXT NOT NULL
);
CREATE TABLE artifacts (
  key     TEXT PRIMARY KEY,
  task_id TEXT NOT NULL REFERENCES tasks(id),
  kind    TEXT NOT NULL CHECK (kind IN ('pr','issue'))
);
CREATE TABLE repo_mounts (
  task_id TEXT NOT NULL REFERENCES tasks(id),
  name    TEXT NOT NULL,
  source  TEXT NOT NULL,
  mode    TEXT NOT NULL CHECK (mode IN ('readonly','worktree')),
  branch  TEXT,
  PRIMARY KEY (task_id, name)
);
`

var (
	ErrNotFound      = errors.New("task not found")
	ErrArtifactTaken = errors.New("artifact already belongs to a task")
)

var schemaVersion = int32(crc32.ChecksumIEEE([]byte(schema)))

type Store struct{ db *sql.DB }

func OpenOrReset(path string) (*Store, error) {
	db, err := open(path)
	if err != nil {
		return nil, err
	}
	var v int32
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		db.Close()
		return nil, err
	}
	if v == schemaVersion {
		return &Store{db}, nil
	}
	db.Close()
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if db, err = open(path); err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema + fmt.Sprintf("PRAGMA user_version = %d;", schemaVersion)); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	return &Store{db}, nil
}

func open(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite3", "file:"+path+"?_foreign_keys=on&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Insert(ctx context.Context, t task.Task) error {
	var ref task.SessionRef
	if t.Session != nil {
		ref = *t.Session
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO tasks
		(id, parent_id, title, kind, phase, request, dir, rex_session, rex_window, rex_block, claude_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Parent, t.Title, t.Kind, t.Phase, t.Request, t.Dir,
		null(string(ref.RexSession)), null(string(ref.RexWindow)), null(string(ref.RexBlock)), null(string(ref.ClaudeID)),
		sortableTime(t.CreatedAt), sortableTime(t.UpdatedAt)); err != nil {
		return err
	}
	for _, m := range t.Repos {
		if _, err := tx.ExecContext(ctx, `INSERT INTO repo_mounts (task_id, name, source, mode) VALUES (?, ?, ?, ?)`,
			t.ID, m.Name, m.Source, m.Mode); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Activate(ctx context.Context, id task.ID, ref task.SessionRef, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE tasks SET phase = ?, rex_session = ?, rex_window = ?, rex_block = ?, claude_id = ?, updated_at = ? WHERE id = ?`,
		task.Active, ref.RexSession, ref.RexWindow, ref.RexBlock, ref.ClaudeID, sortableTime(now), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) FinishSession(ctx context.Context, session rex.SessionID, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET phase = ?, updated_at = ? WHERE rex_session = ? AND phase = ?`,
		task.Done, sortableTime(now), session, task.Active)
	return err
}

func (s *Store) AddArtifact(ctx context.Context, id task.ID, a task.Artifact) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO artifacts (key, task_id, kind) VALUES (?, ?, ?)`, a.Key(), id, a.Kind)
	var se sqlite3.Error
	if errors.As(err, &se) && se.ExtendedCode == sqlite3.ErrConstraintPrimaryKey {
		return ErrArtifactTaken
	}
	return err
}

const columns = `id, parent_id, title, kind, phase, request, dir, rex_session, rex_window, rex_block, claude_id, created_at, updated_at`

func (s *Store) Get(ctx context.Context, id task.ID) (task.Task, error) {
	t, err := scan(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM tasks WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return task.Task{}, ErrNotFound
	}
	if err != nil {
		return task.Task{}, err
	}
	repos, err := s.repos(ctx, `WHERE task_id = ?`, id)
	if err != nil {
		return task.Task{}, err
	}
	t.Repos = repos[id]
	return t, nil
}

func (s *Store) List(ctx context.Context) ([]task.Task, error) { return s.list(ctx, ``) }

func (s *Store) Active(ctx context.Context) ([]task.Task, error) {
	return s.list(ctx, `WHERE phase = ?`, task.Active)
}

func (s *Store) list(ctx context.Context, where string, args ...any) ([]task.Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM tasks `+where+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ts []task.Task
	for rows.Next() {
		t, err := scan(rows)
		if err != nil {
			return nil, err
		}
		ts = append(ts, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	repos, err := s.repos(ctx, ``)
	if err != nil {
		return nil, err
	}
	for i := range ts {
		ts[i].Repos = repos[ts[i].ID]
	}
	return ts, nil
}

func (s *Store) repos(ctx context.Context, where string, args ...any) (map[task.ID][]task.RepoMount, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT task_id, name, source, mode FROM repo_mounts `+where+` ORDER BY rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	repos := map[task.ID][]task.RepoMount{}
	for rows.Next() {
		var (
			id   task.ID
			m    task.RepoMount
			mode string
		)
		if err := rows.Scan(&id, &m.Name, &m.Source, &mode); err != nil {
			return nil, err
		}
		if m.Mode, err = task.ParseRepoMode(mode); err != nil {
			return nil, err
		}
		repos[id] = append(repos[id], m)
	}
	return repos, rows.Err()
}

func scan(row interface{ Scan(...any) error }) (task.Task, error) {
	var (
		t                                 task.Task
		parent, sess, win, blk, claude    sql.NullString
		kind, phase, createdAt, updatedAt string
	)
	if err := row.Scan(&t.ID, &parent, &t.Title, &kind, &phase, &t.Request, &t.Dir, &sess, &win, &blk, &claude, &createdAt, &updatedAt); err != nil {
		return task.Task{}, err
	}
	var err error
	if t.Kind, err = task.ParseKind(kind); err != nil {
		return task.Task{}, err
	}
	if t.Phase, err = task.ParsePhase(phase); err != nil {
		return task.Task{}, err
	}
	if t.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt); err != nil {
		return task.Task{}, err
	}
	if t.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt); err != nil {
		return task.Task{}, err
	}
	if parent.Valid {
		p := task.ID(parent.String)
		t.Parent = &p
	}
	if sess.Valid {
		t.Session = &task.SessionRef{
			RexSession: rex.SessionID(sess.String),
			RexWindow:  rex.WindowID(win.String),
			RexBlock:   rex.BlockID(blk.String),
			ClaudeID:   task.ClaudeID(claude.String),
		}
	}
	return t, nil
}

func null(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

func sortableTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }
