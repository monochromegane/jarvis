package store_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/monochromegane/jarvis/internal/daemon/store"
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

func TestTaskRoundTrip(t *testing.T) {
	s, _ := openTemp(t)
	parent := newTask("t-z-created-first")
	child := newTask("t-a-created-second")
	child.Parent = &parent.ID
	child.CreatedAt = parent.CreatedAt.Add(500 * time.Millisecond)
	for _, tk := range []task.Task{parent, child} {
		if err := s.Insert(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}

	ref := task.SessionRef{RexSession: "session:1", RexWindow: "window:1", RexBlock: "block:1", ClaudeID: "c0ffee"}
	later := child.CreatedAt.Add(time.Minute)
	if err := s.Activate(ctx, child.ID, ref, later); err != nil {
		t.Fatal(err)
	}
	want := child
	want.Phase, want.Session, want.UpdatedAt = task.Active, &ref, later

	got, err := s.Get(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Get = %+v\nwant %+v", got, want)
	}
	list, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(list, []task.Task{parent, want}) {
		t.Errorf("List = %+v", list)
	}
	if _, err := s.Get(ctx, "t-missing"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Get missing: err = %v, want ErrNotFound", err)
	}
}

func TestRepoMountsRoundTrip(t *testing.T) {
	s, _ := openTemp(t)
	bare := newTask("t-bare")
	mounted := newTask("t-mounted")
	mounted.CreatedAt = bare.CreatedAt.Add(time.Second)
	mounted.Repos = []task.RepoMount{
		{Name: "zeta", Source: "/src/zeta", Mode: task.ReadOnly},
		{Name: "alpha", Source: "/src/alpha", Mode: task.ReadOnly},
	}
	for _, tk := range []task.Task{bare, mounted} {
		if err := s.Insert(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.Get(ctx, mounted.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, mounted) {
		t.Errorf("Get = %+v\nwant %+v", got, mounted)
	}
	list, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(list, []task.Task{bare, mounted}) {
		t.Errorf("List = %+v", list)
	}
}

func TestInsertWithDuplicateRepoNameStoresNothing(t *testing.T) {
	s, _ := openTemp(t)
	tk := newTask("t-dup")
	tk.Repos = []task.RepoMount{
		{Name: "repo", Source: "/a/repo", Mode: task.ReadOnly},
		{Name: "repo", Source: "/b/repo", Mode: task.ReadOnly},
	}
	if err := s.Insert(ctx, tk); err == nil {
		t.Fatal("Insert with duplicate repo names succeeded")
	}
	if _, err := s.Get(ctx, tk.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Get after failed Insert: err = %v, want ErrNotFound", err)
	}
}

func TestArtifactKeyUniqueAcrossTasks(t *testing.T) {
	s, _ := openTemp(t)
	for _, id := range []task.ID{"t-a", "t-b"} {
		if err := s.Insert(ctx, newTask(id)); err != nil {
			t.Fatal(err)
		}
	}
	pr := task.Artifact{Kind: task.PR, Repo: "owner/repo", Number: 123}
	if err := s.AddArtifact(ctx, "t-a", pr); err != nil {
		t.Fatal(err)
	}
	if err := s.AddArtifact(ctx, "t-b", pr); !errors.Is(err, store.ErrArtifactTaken) {
		t.Errorf("second owner: err = %v, want ErrArtifactTaken", err)
	}
	issue := task.Artifact{Kind: task.Issue, Repo: "owner/repo", Number: 124}
	if err := s.AddArtifact(ctx, "t-b", issue); err != nil {
		t.Errorf("distinct artifact: %v", err)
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
	closed := task.SessionRef{RexSession: "session:closed", RexWindow: "window:1", RexBlock: "block:1"}
	open := task.SessionRef{RexSession: "session:open", RexWindow: "window:2", RexBlock: "block:2"}
	parent, child, other, queued := newTask("t-parent"), newTask("t-child"), newTask("t-other"), newTask("t-queued")
	child.Parent = &parent.ID
	for i, tk := range []task.Task{parent, child, other, queued} {
		tk.CreatedAt = tk.CreatedAt.Add(time.Duration(i) * time.Second)
		if err := s.Insert(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}
	for id, ref := range map[task.ID]task.SessionRef{parent.ID: closed, child.ID: closed, other.ID: open} {
		if err := s.Activate(ctx, id, ref, parent.CreatedAt); err != nil {
			t.Fatal(err)
		}
	}

	later := parent.CreatedAt.Add(time.Hour)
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
	want := map[task.ID]task.Phase{parent.ID: task.Done, child.ID: task.Done, other.ID: task.Active, queued.ID: task.Queued}
	if !reflect.DeepEqual(phases, want) {
		t.Errorf("phases = %v, want %v", phases, want)
	}
	active, err := s.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].ID != other.ID {
		t.Errorf("Active = %+v, want only %s", active, other.ID)
	}
}
