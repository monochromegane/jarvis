package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

var tabsAt = time.Date(2026, 12, 5, 6, 0, 0, 0, time.UTC)

func working(d time.Duration) rex.Status {
	return rex.Status{State: "working", UpdatedAt: tabsAt.Add(d)}
}

func blocked(d time.Duration) rex.Status {
	return rex.Status{State: "blocked", Kind: "question", UpdatedAt: tabsAt.Add(d)}
}

func workspaceOf(window rex.WindowID, blocks ...rex.BlockID) task.Workspace {
	ws := task.Workspace{RexWindow: window}
	for _, b := range blocks {
		ws.Agents = append(ws.Agents, task.Agent{RexBlock: b})
	}
	return ws
}

type tabStep struct {
	ws    task.Workspace
	block rex.BlockID
	st    rex.Status
	want  string
}

func assertTabSteps(t *testing.T, steps []tabStep) {
	t.Helper()
	tb := newTabs()
	for i, s := range steps {
		label, ok := tb.update(s.ws, "task", s.block, s.st)
		if label != s.want || ok != (s.want != "") {
			t.Errorf("step %d: got %q, %v; want %q", i, label, ok, s.want)
		}
	}
}

func TestTabsConvergeOnNewestStatus(t *testing.T) {
	a, b := workspaceOf("window:a", "block:a"), workspaceOf("window:b", "block:b")
	assertTabSteps(t, []tabStep{
		{a, "block:a", rex.Status{}, "task"},
		{a, "block:a", working(0), ""},
		{a, "block:a", blocked(2 * time.Second), "⏸ task"},
		{a, "block:a", blocked(2 * time.Second), ""},
		{a, "block:a", working(time.Second), ""},
		{b, "block:b", working(time.Second), "task"},
		{a, "block:a", working(3 * time.Second), "task"},
		{a, "block:a", blocked(4 * time.Second), "⏸ task"},
		{a, "block:a", rex.Status{}, "task"},
		{a, "block:a", blocked(3 * time.Second), ""},
	})
}

func TestTabsShowBlockedWhileAnyAgentOfTheWindowIs(t *testing.T) {
	ws := workspaceOf("window:w", "block:a", "block:b")
	assertTabSteps(t, []tabStep{
		{ws, "block:a", blocked(0), "⏸ task"},
		{ws, "block:b", working(time.Second), ""},
		{ws, "block:a", working(2 * time.Second), "task"},
		{ws, "block:b", blocked(3 * time.Second), "⏸ task"},
		{ws, "block:b", rex.Status{}, "task"},
	})
}

func TestStatusEventRenamesWindowOfAgentsWorkspace(t *testing.T) {
	rexLog := filepath.Join(t.TempDir(), "rex")
	fakeBin(t, map[string]string{"rex": `echo "$*" >> ` + rexLog})
	s := newTaskServer(t)
	dir := filepath.Join(s.cfg.Home, "tasks", "t-active")
	for _, tk := range []task.Task{
		{ID: "t-active", Title: "fix it", Kind: task.Dev, Phase: task.Active, Request: "fix it", Dir: dir, RexSession: "session:s",
			Workspaces: []task.Workspace{
				{ID: "w-main", Dir: dir, RexWindow: "window:main",
					Agents: []task.Agent{{ID: "a-main", ClaudeID: "claude-main", RexBlock: "block:main", Profile: "main"}}},
				{ID: "w-beacon", Dir: filepath.Join(dir, "beacon"), RexWindow: "window:beacon",
					Worktree: &task.Worktree{Repo: "owner/beacon", Source: "/src/owner/beacon", Branch: "fix-it"},
					Agents:   []task.Agent{{ID: "a-beacon", ClaudeID: "claude-beacon", RexBlock: "block:beacon", Profile: "main"}}},
			},
			CreatedAt: tabsAt, UpdatedAt: tabsAt},
		{ID: "t-done", Title: "done", Kind: task.Dev, Phase: task.Done, Request: "done", Dir: filepath.Join(s.cfg.Home, "tasks", "t-done"), RexSession: "session:gone",
			Workspaces: []task.Workspace{{ID: "w-done", Dir: filepath.Join(s.cfg.Home, "tasks", "t-done"), RexWindow: "window:gone",
				Agents: []task.Agent{{ID: "a-done", ClaudeID: "claude-done", RexBlock: "block:done", Profile: "main"}}}},
			CreatedAt: tabsAt, UpdatedAt: tabsAt},
	} {
		if err := s.store.Insert(t.Context(), tk); err != nil {
			t.Fatal(err)
		}
	}
	w := &watcher{store: s.store, tabs: newTabs()}
	for _, e := range []rex.Event{
		rex.StatusChanged{Session: "session:s", Block: "block:beacon", Status: blocked(0)},
		rex.StatusChanged{Session: "session:s", Block: "block:main", Status: working(time.Second)},
		rex.StatusChanged{Session: "session:gone", Block: "block:done", Status: blocked(time.Second)},
		rex.StatusChanged{Session: "session:s", Block: "block:other", Status: blocked(time.Second)},
		rex.StatusRemoved{Session: "session:s", Block: "block:beacon"},
	} {
		w.handle(t.Context(), e)
	}
	b, _ := os.ReadFile(rexLog)
	want := []string{
		"window rename -s session:s window:beacon ⏸ beacon:fix-it",
		"window rename -s session:s window:main fix it",
		"window rename -s session:s window:beacon beacon:fix-it",
	}
	if got := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n"); !reflect.DeepEqual(got, want) {
		t.Errorf("rex calls = %q\nwant %q", got, want)
	}
}
