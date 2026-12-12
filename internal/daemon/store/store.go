package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"

	"github.com/monochromegane/jarvis/internal/github"
	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

const schema = `
CREATE TABLE tasks (
  id          TEXT PRIMARY KEY,
  title       TEXT NOT NULL,
  kind        TEXT NOT NULL CHECK (kind IN ('dev','review','research')),
  phase       TEXT NOT NULL CHECK (phase IN ('queued','active','done','cleaned_up')),
  request     TEXT NOT NULL,
  dir         TEXT NOT NULL,
  rex_session TEXT,
  created_at  TEXT NOT NULL,
  updated_at  TEXT NOT NULL
);
CREATE TABLE refs (
  task_id TEXT NOT NULL REFERENCES tasks(id),
  repo    TEXT NOT NULL,
  source  TEXT NOT NULL,
  PRIMARY KEY (task_id, repo)
);
CREATE TABLE workspaces (
  id         TEXT PRIMARY KEY,
  task_id    TEXT NOT NULL REFERENCES tasks(id),
  dir        TEXT NOT NULL,
  rex_window TEXT NOT NULL,
  repo       TEXT,
  source     TEXT,
  branch     TEXT,
  pr_repo    TEXT,
  pr_number  INTEGER,
  done       INTEGER NOT NULL DEFAULT 0,
  seen       TEXT,
  CHECK ((repo IS NULL) = (source IS NULL) AND (repo IS NULL) = (branch IS NULL)),
  CHECK ((pr_repo IS NULL) = (pr_number IS NULL))
);
CREATE UNIQUE INDEX workspaces_worktree_dir ON workspaces(dir) WHERE repo IS NOT NULL;
CREATE UNIQUE INDEX workspaces_active_pr ON workspaces(pr_repo, pr_number) WHERE done = 0;
CREATE TABLE agents (
  id           TEXT PRIMARY KEY,
  workspace_id TEXT NOT NULL REFERENCES workspaces(id),
  claude_id    TEXT NOT NULL,
  rex_block    TEXT NOT NULL,
  profile      TEXT NOT NULL,
  forked_from  TEXT
);
`

var (
	ErrNotFound      = errors.New("task not found")
	ErrWorktreeTaken = errors.New("another workspace has a worktree in this directory")
	ErrPRTaken       = errors.New("pull request already belongs to a workspace")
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
	db, err := sql.Open("sqlite3", "file:"+(&url.URL{Path: path}).EscapedPath()+"?_foreign_keys=on&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Insert(ctx context.Context, t task.Task) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	exec := func(query string, args ...any) {
		if err == nil {
			_, err = tx.ExecContext(ctx, query, args...)
		}
	}
	exec(`INSERT INTO tasks (id, title, kind, phase, request, dir, rex_session, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Title, t.Kind, t.Phase, t.Request, t.Dir, null(string(t.RexSession)),
		sortableTime(t.CreatedAt), sortableTime(t.UpdatedAt))
	for _, r := range t.Refs {
		exec(`INSERT INTO refs (task_id, repo, source) VALUES (?, ?, ?)`, t.ID, r.Repo, r.Source)
	}
	for _, w := range t.Workspaces {
		if err == nil {
			err = insertWorkspace(ctx, tx, t.ID, w)
		}
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) InsertWorkspace(ctx context.Context, id task.ID, w task.Workspace) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertWorkspace(ctx, tx, id, w); err != nil {
		return err
	}
	return tx.Commit()
}

func insertWorkspace(ctx context.Context, tx *sql.Tx, id task.ID, w task.Workspace) error {
	var repo, source, branch, prRepo sql.NullString
	var prNumber sql.NullInt64
	if wt := w.Worktree; wt != nil {
		repo, source, branch = null(string(wt.Repo)), null(wt.Source), null(wt.Branch)
	}
	if pr := w.PR; pr != nil {
		prRepo, prNumber = null(string(pr.Repo)), sql.NullInt64{Int64: int64(pr.Number), Valid: true}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO workspaces (id, task_id, dir, rex_window, repo, source, branch, pr_repo, pr_number, done)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, w.ID, id, w.Dir, w.RexWindow, repo, source, branch, prRepo, prNumber, w.Done)
	if err := uniqueErr(err); err != nil {
		return err
	}
	for _, a := range w.Agents {
		if err := insertAgent(ctx, tx, w.ID, a); err != nil {
			return err
		}
	}
	return nil
}

func uniqueErr(err error) error {
	var se sqlite3.Error
	if errors.As(err, &se) && se.ExtendedCode == sqlite3.ErrConstraintUnique {
		if strings.Contains(se.Error(), "pr_repo") {
			return ErrPRTaken
		}
		return ErrWorktreeTaken
	}
	return err
}

func (s *Store) RecordPR(ctx context.Context, ws task.WorkspaceID, pr task.PR) error {
	_, err := s.db.ExecContext(ctx, `UPDATE workspaces SET pr_repo = ?, pr_number = ?, seen = '{}' WHERE id = ? AND pr_repo IS NULL`,
		pr.Repo, pr.Number, ws)
	return uniqueErr(err)
}

func (s *Store) Seen(ctx context.Context) (map[task.WorkspaceID]github.Snapshot, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	type row struct {
		ws   task.WorkspaceID
		seen github.Snapshot
	}
	rows, err := query(ctx, tx, `SELECT id, seen FROM workspaces WHERE seen IS NOT NULL`, nil, func(sc scanner) (r row, err error) {
		var raw string
		if err := sc.Scan(&r.ws, &raw); err != nil {
			return r, err
		}
		return r, json.Unmarshal([]byte(raw), &r.seen)
	})
	if err != nil {
		return nil, err
	}
	seen := map[task.WorkspaceID]github.Snapshot{}
	for _, r := range rows {
		seen[r.ws] = r.seen
	}
	return seen, nil
}

func (s *Store) SetSeen(ctx context.Context, ws task.WorkspaceID, seen github.Snapshot, done bool) error {
	raw, err := json.Marshal(seen)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE workspaces SET seen = ?, done = ? WHERE id = ?`, string(raw), done, ws)
	return err
}

// InsertAgent also records window as the workspace's, since the first agent of a workspace with no window opens one.
func (s *Store) InsertAgent(ctx context.Context, ws task.WorkspaceID, window rex.WindowID, a task.Agent) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE workspaces SET rex_window = ? WHERE id = ?`, window, ws); err != nil {
		return err
	}
	if err := insertAgent(ctx, tx, ws, a); err != nil {
		return err
	}
	return tx.Commit()
}

func insertAgent(ctx context.Context, tx *sql.Tx, ws task.WorkspaceID, a task.Agent) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO agents (id, workspace_id, claude_id, rex_block, profile, forked_from) VALUES (?, ?, ?, ?, ?, ?)`,
		a.ID, ws, a.ClaudeID, a.RexBlock, a.Profile, null(string(a.ForkedFrom)))
	return err
}

func (s *Store) Reopen(ctx context.Context, t task.Task) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	exec := func(query string, args ...any) {
		if err == nil {
			_, err = tx.ExecContext(ctx, query, args...)
		}
	}
	exec(`UPDATE tasks SET rex_session = ? WHERE id = ?`, t.RexSession, t.ID)
	for _, w := range t.Workspaces {
		exec(`UPDATE workspaces SET rex_window = ? WHERE id = ?`, w.RexWindow, w.ID)
		for _, a := range w.Agents {
			exec(`UPDATE agents SET rex_block = ? WHERE id = ?`, a.RexBlock, a.ID)
		}
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) FinishSession(ctx context.Context, session rex.SessionID, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET phase = ?, updated_at = ? WHERE rex_session = ? AND phase = ?`,
		task.Done, sortableTime(now), session, task.Active)
	return err
}

func (s *Store) MovePhase(ctx context.Context, id task.ID, from, to task.Phase, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET phase = ?, updated_at = ? WHERE id = ? AND phase = ?`,
		to, sortableTime(now), id, from)
	return err
}

func (s *Store) Get(ctx context.Context, id task.ID) (task.Task, error) {
	ts, err := s.list(ctx, `WHERE id = ?`, id)
	if err != nil {
		return task.Task{}, err
	}
	if len(ts) == 0 {
		return task.Task{}, ErrNotFound
	}
	return ts[0], nil
}

func (s *Store) List(ctx context.Context) ([]task.Task, error) { return s.list(ctx, ``) }

func (s *Store) Active(ctx context.Context) ([]task.Task, error) {
	return s.list(ctx, `WHERE phase = ?`, task.Active)
}

func (s *Store) ActiveBySession(ctx context.Context, session rex.SessionID) (task.Task, error) {
	ts, err := s.list(ctx, `WHERE rex_session = ? AND phase = ?`, session, task.Active)
	if err != nil {
		return task.Task{}, err
	}
	if len(ts) == 0 {
		return task.Task{}, ErrNotFound
	}
	return ts[0], nil
}

func (s *Store) list(ctx context.Context, where string, args ...any) ([]task.Task, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	ts, err := query(ctx, tx, `SELECT id, title, kind, phase, request, dir, rex_session, created_at, updated_at
		FROM tasks `+where+` ORDER BY created_at, id`, args, scanTask)
	if err != nil {
		return nil, err
	}
	type ref struct {
		task task.ID
		task.Ref
	}
	refs, err := query(ctx, tx, `SELECT task_id, repo, source FROM refs ORDER BY rowid`, nil,
		func(row scanner) (r ref, err error) { return r, row.Scan(&r.task, &r.Repo, &r.Source) })
	if err != nil {
		return nil, err
	}
	type workspace struct {
		task task.ID
		task.Workspace
	}
	wss, err := query(ctx, tx, `SELECT task_id, id, dir, rex_window, repo, source, branch, pr_repo, pr_number, done FROM workspaces ORDER BY rowid`, nil,
		func(row scanner) (w workspace, err error) {
			var repo, source, branch, prRepo sql.NullString
			var prNumber sql.NullInt64
			if err := row.Scan(&w.task, &w.ID, &w.Dir, &w.RexWindow, &repo, &source, &branch, &prRepo, &prNumber, &w.Done); err != nil {
				return w, err
			}
			if repo.Valid {
				w.Worktree = &task.Worktree{Repo: task.Repo(repo.String), Source: source.String, Branch: branch.String}
			}
			if prRepo.Valid {
				w.PR = &task.PR{Repo: task.Repo(prRepo.String), Number: int(prNumber.Int64)}
			}
			return w, nil
		})
	if err != nil {
		return nil, err
	}
	type agent struct {
		ws task.WorkspaceID
		task.Agent
	}
	agents, err := query(ctx, tx, `SELECT workspace_id, id, claude_id, rex_block, profile, forked_from FROM agents ORDER BY rowid`, nil,
		func(row scanner) (a agent, err error) {
			var forkedFrom sql.NullString
			err = row.Scan(&a.ws, &a.ID, &a.ClaudeID, &a.RexBlock, &a.Profile, &forkedFrom)
			a.ForkedFrom = task.ClaudeID(forkedFrom.String)
			return a, err
		})
	if err != nil {
		return nil, err
	}

	agentsOf := map[task.WorkspaceID][]task.Agent{}
	for _, a := range agents {
		agentsOf[a.ws] = append(agentsOf[a.ws], a.Agent)
	}
	refsOf := map[task.ID][]task.Ref{}
	for _, r := range refs {
		refsOf[r.task] = append(refsOf[r.task], r.Ref)
	}
	wssOf := map[task.ID][]task.Workspace{}
	for _, w := range wss {
		w.Agents = agentsOf[w.ID]
		wssOf[w.task] = append(wssOf[w.task], w.Workspace)
	}
	for i := range ts {
		ts[i].Refs = refsOf[ts[i].ID]
		ts[i].Workspaces = wssOf[ts[i].ID]
	}
	return ts, nil
}

type scanner interface{ Scan(...any) error }

func query[T any](ctx context.Context, tx *sql.Tx, q string, args []any, scan func(scanner) (T, error)) ([]T, error) {
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanTask(row scanner) (task.Task, error) {
	var (
		t                                 task.Task
		sess                              sql.NullString
		kind, phase, createdAt, updatedAt string
	)
	if err := row.Scan(&t.ID, &t.Title, &kind, &phase, &t.Request, &t.Dir, &sess, &createdAt, &updatedAt); err != nil {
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
	t.RexSession = rex.SessionID(sess.String)
	return t, nil
}

func null(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

func sortableTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }
