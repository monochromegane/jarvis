package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/monochromegane/jarvis/internal/daemon/store"
	"github.com/monochromegane/jarvis/internal/github"
	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

var ctx = context.Background()

func openTemp(t *testing.T) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jarvis.db")
	s, err := store.OpenOrReset(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

func newTask(id task.ID) task.Task {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	return task.Task{
		ID: id, Title: "e2e", Kind: task.Research, Phase: task.Queued,
		Request: "What is 1+1?", Dir: filepath.Join("jarvis", "tasks", string(id)),
		CreatedAt: now, UpdatedAt: now,
	}
}

func started(tk task.Task, n string) task.Task {
	tk.Phase = task.Active
	tk.RexSession = rex.SessionID("session:" + n)
	tk.Workspaces = []task.Workspace{{
		ID: task.WorkspaceID("w-" + n), Dir: tk.Dir, RexWindow: rex.WindowID("window:" + n),
		Agents: []task.Agent{{ID: task.AgentID("a-" + n), ClaudeID: task.ClaudeID("claude-" + n), RexBlock: rex.BlockID("block:" + n), Profile: "main"}},
	}}
	return tk
}

func TestTaskTreeRoundTrip(t *testing.T) {
	s, _ := openTemp(t)
	queued := newTask("t-z-created-first")
	tk := started(newTask("t-a-created-second"), "1")
	tk.CreatedAt = queued.CreatedAt.Add(500 * time.Millisecond)
	tk.UpdatedAt = tk.CreatedAt.Add(time.Minute)
	tk.Refs = []task.Ref{{Repo: "owner/zeta", Source: "/src/zeta"}, {Repo: "owner/alpha", Source: "/src/alpha"}}
	tk.Workspaces = append(tk.Workspaces, task.Workspace{
		ID: "w-2", Dir: "/wt/2", RexWindow: "window:2",
		Agents: []task.Agent{{ID: "a-2", ClaudeID: "claude-2", RexBlock: "block:2", Profile: "main"}, {ID: "a-3", ClaudeID: "claude-3", RexBlock: "block:3", Profile: "shepherd", ForkedFrom: "claude-2"}},
	}, task.Workspace{ID: "w-3", Dir: "/wt/3"})
	for _, x := range []task.Task{queued, tk} {
		if err := s.Insert(ctx, x); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.Get(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, tk) {
		t.Errorf("Get = %+v\nwant %+v", got, tk)
	}
	list, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(list, []task.Task{queued, tk}) {
		t.Errorf("List = %+v", list)
	}
	if _, err := s.Get(ctx, "t-missing"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Get missing: err = %v, want ErrNotFound", err)
	}

	forked := task.Agent{ID: "a-4", ClaudeID: "claude-4", RexBlock: "block:4", Profile: "shepherd", ForkedFrom: "claude-1"}
	if err := s.InsertAgent(ctx, "w-3", "window:3", forked); err != nil {
		t.Fatal(err)
	}
	tk.Workspaces[2].RexWindow, tk.Workspaces[2].Agents = "window:3", []task.Agent{forked}
	if got, err := s.Get(ctx, tk.ID); err != nil || !reflect.DeepEqual(got, tk) {
		t.Errorf("Get after InsertAgent = %+v, %v\nwant %+v", got, err, tk)
	}
}

func TestInsertWithDuplicateRefStoresNothing(t *testing.T) {
	s, _ := openTemp(t)
	tk := started(newTask("t-dup"), "1")
	tk.Refs = []task.Ref{{Repo: "owner/repo", Source: "/a/repo"}, {Repo: "owner/repo", Source: "/b/repo"}}
	if err := s.Insert(ctx, tk); err == nil {
		t.Fatal("Insert with a duplicate ref succeeded")
	}
	if _, err := s.Get(ctx, tk.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Get after failed Insert: err = %v, want ErrNotFound", err)
	}
	if err := s.Insert(ctx, started(newTask("t-next"), "1")); err != nil {
		t.Errorf("Insert reusing the failed task's workspace and agent IDs: %v", err)
	}
}

func TestPullRequestBelongsToOneWorkspace(t *testing.T) {
	s, _ := openTemp(t)
	reviews := started(newTask("t-reviews"), "1")
	if err := s.Insert(ctx, reviews); err != nil {
		t.Fatal(err)
	}
	pr := task.PR{Repo: "owner/beacon", Number: 12}
	first := task.Workspace{ID: "w-pr", Dir: reviews.Dir, RexWindow: "window:pr", PR: &pr}
	if err := s.InsertWorkspace(ctx, reviews.ID, first); err != nil {
		t.Fatal(err)
	}
	other := task.PR{Repo: "owner/beacon", Number: 13}
	if err := s.InsertWorkspace(ctx, reviews.ID, task.Workspace{ID: "w-other", Dir: reviews.Dir, RexWindow: "window:other", PR: &other}); err != nil {
		t.Errorf("second pull request of the same repository: %v", err)
	}
	err := s.InsertWorkspace(ctx, reviews.ID, task.Workspace{ID: "w-again", Dir: reviews.Dir, RexWindow: "window:again", PR: &pr})
	if !errors.Is(err, store.ErrPRTaken) {
		t.Errorf("same pull request twice: err = %v, want ErrPRTaken", err)
	}
	got, err := s.Get(ctx, reviews.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(got.Workspaces); n != 3 || got.Workspaces[1].PR == nil || *got.Workspaces[1].PR != pr {
		t.Errorf("workspaces after inserts = %+v, want the first PR workspace second of 3", got.Workspaces)
	}

	if err := s.SetSeen(ctx, first.ID, github.Snapshot{State: github.Merged}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertWorkspace(ctx, reviews.ID, task.Workspace{ID: "w-again", Dir: reviews.Dir, RexWindow: "window:again", PR: &pr}); err != nil {
		t.Errorf("same pull request after its workspace is done: %v", err)
	}
	got, err = s.Get(ctx, reviews.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ws := got.Workspaces; len(ws) != 4 || !ws[1].Done || ws[3].Done {
		t.Errorf("workspaces = %+v, want the first PR workspace done and the new one not", ws)
	}
}

func TestSeenTracksEachWorkspacesLastSnapshot(t *testing.T) {
	s, _ := openTemp(t)
	tk := started(newTask("t-dev"), "1")
	beacon := task.Worktree{Repo: "owner/beacon", Source: "/src/owner/beacon", Branch: "fix-it"}
	pr := task.PR{Repo: "owner/beacon", Number: 12}
	tk.Workspaces = append(tk.Workspaces,
		task.Workspace{ID: "w-wt", Dir: "/wt", RexWindow: "window:wt", Worktree: &beacon},
		task.Workspace{ID: "w-pr", Dir: tk.Dir, RexWindow: "window:pr", PR: &pr})
	if err := s.Insert(ctx, tk); err != nil {
		t.Fatal(err)
	}
	if seen, err := s.Seen(ctx); err != nil || len(seen) != 0 {
		t.Errorf("Seen before any snapshot = %v, %v; want none", seen, err)
	}

	if err := s.RecordPR(ctx, "w-wt", pr); !errors.Is(err, store.ErrPRTaken) {
		t.Errorf("RecordPR of a pull request another workspace follows: err = %v, want ErrPRTaken", err)
	}
	own := task.PR{Repo: "owner/beacon", Number: 13}
	if err := s.RecordPR(ctx, "w-wt", own); err != nil {
		t.Fatal(err)
	}
	snap := github.Snapshot{State: github.Open, Author: "bob", Head: "abc", ReviewRequested: true,
		Items: []github.Item{{ID: "r1", Kind: github.Review, Author: "alice", State: "APPROVED"}}}
	if err := s.SetSeen(ctx, "w-pr", snap, false); err != nil {
		t.Fatal(err)
	}
	seen, err := s.Seen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[task.WorkspaceID]github.Snapshot{"w-wt": {}, "w-pr": snap}; !reflect.DeepEqual(seen, want) {
		t.Errorf("Seen = %+v\nwant %+v", seen, want)
	}
	got, err := s.Get(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if wt := got.Workspaces[1]; wt.PR == nil || *wt.PR != own || wt.Done {
		t.Errorf("worktree workspace = %+v, want it to follow %s", wt, own)
	}
}

func TestSchemaVersionMismatchRecreates(t *testing.T) {
	s, path := openTemp(t)
	if err := s.Insert(ctx, newTask("t-old")); err != nil {
		t.Fatal(err)
	}
	s.Close()

	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("PRAGMA user_version = 999"); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	s, err = store.OpenOrReset(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	list, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Errorf("after mismatch List = %+v, want empty", list)
	}
	if err := s.Insert(ctx, newTask("t-new")); err != nil {
		t.Errorf("insert into recreated ledger: %v", err)
	}
}

func TestOpenKeepsURIMetacharactersInPath(t *testing.T) {
	dir := t.TempDir()
	for i, name := range []string{"a#1 %20?x", "a#2"} {
		path := filepath.Join(dir, name, "jarvis.db")
		if err := os.Mkdir(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		s, err := store.OpenOrReset(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if list, err := s.List(ctx); err != nil || len(list) != 0 {
			t.Errorf("%s: List = %+v, %v; want a new empty ledger", name, list, err)
		}
		if err := s.Insert(ctx, newTask(task.ID(fmt.Sprintf("t-%d", i)))); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("ledger is not at %s: %v", path, err)
		}
	}
}

func TestIncompatibleUnversionedDBIsRecreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jarvis.db")
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE TABLE tasks (id TEXT)"); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	s, err := store.OpenOrReset(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Insert(ctx, newTask("t-1")); err != nil {
		t.Errorf("insert: %v", err)
	}
}

func TestFinishSessionEndsOnlyItsActiveTasks(t *testing.T) {
	s, _ := openTemp(t)
	closed := started(newTask("t-closed"), "closed")
	other := started(newTask("t-other"), "open")
	queued := newTask("t-queued")
	for i, tk := range []task.Task{closed, other, queued} {
		tk.CreatedAt = tk.CreatedAt.Add(time.Duration(i) * time.Second)
		if err := s.Insert(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}

	later := closed.CreatedAt.Add(time.Hour)
	for range 2 {
		if err := s.FinishSession(ctx, closed.RexSession, later); err != nil {
			t.Fatal(err)
		}
	}

	phases := map[task.ID]task.Phase{}
	list, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range list {
		phases[tk.ID] = tk.Phase
	}
	want := map[task.ID]task.Phase{closed.ID: task.Done, other.ID: task.Active, queued.ID: task.Queued}
	if !reflect.DeepEqual(phases, want) {
		t.Errorf("phases = %v, want %v", phases, want)
	}
	active, err := s.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].ID != other.ID || len(active[0].Workspaces) != 1 {
		t.Errorf("Active = %+v, want only %s with its workspace", active, other.ID)
	}
}

func TestInsertWorkspaceKeepsOneWorktreePerRepoPerTask(t *testing.T) {
	s, _ := openTemp(t)
	a, b := started(newTask("t-a"), "a"), started(newTask("t-b"), "b")
	b.CreatedAt = a.CreatedAt.Add(time.Second)
	for _, tk := range []task.Task{a, b} {
		if err := s.Insert(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}
	beacon := task.Worktree{Repo: "owner/beacon", Source: "/src/owner/beacon", Branch: "fix-it"}
	wt := task.Workspace{ID: "w-wt", Dir: filepath.Join(a.Dir, "beacon"), RexWindow: "window:wt", Worktree: &beacon}
	shell := task.Workspace{ID: "w-shell", Dir: a.Dir, RexWindow: "window:shell",
		Agents: []task.Agent{{ID: "a-shell", ClaudeID: "claude-shell", RexBlock: "block:shell"}}}
	for _, w := range []task.Workspace{wt, shell} {
		if err := s.InsertWorkspace(ctx, a.ID, w); err != nil {
			t.Fatal(err)
		}
	}
	a.Workspaces = append(a.Workspaces, wt, shell)

	again := task.Worktree{Repo: "owner/beacon", Source: "/src/owner/beacon", Branch: "other"}
	err := s.InsertWorkspace(ctx, a.ID, task.Workspace{ID: "w-again", Dir: "/elsewhere", RexWindow: "window:again", Worktree: &again,
		Agents: []task.Agent{{ID: "a-again", ClaudeID: "claude-again", RexBlock: "block:again"}}})
	if !errors.Is(err, store.ErrWorktreeTaken) {
		t.Errorf("second worktree of a repo in one task: err = %v, want ErrWorktreeTaken", err)
	}
	if err := s.InsertWorkspace(ctx, b.ID, task.Workspace{ID: "w-again", Dir: "/elsewhere", RexWindow: "window:again", Worktree: &again}); err != nil {
		t.Errorf("same repo in another task: %v", err)
	}
	b.Workspaces = append(b.Workspaces, task.Workspace{ID: "w-again", Dir: "/elsewhere", RexWindow: "window:again", Worktree: &again})

	list, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(list, []task.Task{a, b}) {
		t.Errorf("List = %+v\nwant %+v", list, []task.Task{a, b})
	}
}

func TestActiveBySession(t *testing.T) {
	s, _ := openTemp(t)
	open, closed := started(newTask("t-open"), "open"), started(newTask("t-closed"), "closed")
	for _, tk := range []task.Task{open, closed} {
		if err := s.Insert(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.FinishSession(ctx, closed.RexSession, closed.CreatedAt.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := s.ActiveBySession(ctx, open.RexSession)
	if err != nil || !reflect.DeepEqual(got, open) {
		t.Errorf("ActiveBySession(open) = %+v, %v; want %+v", got, err, open)
	}
	for _, sess := range []rex.SessionID{closed.RexSession, "session:unknown"} {
		if _, err := s.ActiveBySession(ctx, sess); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("ActiveBySession(%s): err = %v, want ErrNotFound", sess, err)
		}
	}
}
