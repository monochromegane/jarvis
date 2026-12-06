package daemon

import (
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
