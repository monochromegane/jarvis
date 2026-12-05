package daemon

import (
	"testing"
	"time"

	"github.com/monochromegane/jarvis/internal/rex"
)

func TestTabsConvergeOnNewestStatus(t *testing.T) {
	at := time.Date(2026, 12, 5, 6, 0, 0, 0, time.UTC)
	working := func(d time.Duration) rex.Status { return rex.Status{State: "working", UpdatedAt: at.Add(d)} }
	blocked := func(d time.Duration) rex.Status {
		return rex.Status{State: "blocked", Kind: "question", UpdatedAt: at.Add(d)}
	}
	tb := tabs{seen: map[rex.BlockID]time.Time{}, labels: map[rex.BlockID]string{}}
	steps := []struct {
		block rex.BlockID
		st    rex.Status
		want  string
	}{
		{"block:a", rex.Status{}, "task"},
		{"block:a", working(0), ""},
		{"block:a", blocked(2 * time.Second), "⏸ task"},
		{"block:a", blocked(2 * time.Second), ""},
		{"block:a", working(time.Second), ""},
		{"block:b", working(time.Second), "task"},
		{"block:a", working(3 * time.Second), "task"},
		{"block:a", blocked(4 * time.Second), "⏸ task"},
		{"block:a", rex.Status{}, "task"},
		{"block:a", blocked(3 * time.Second), ""},
	}
	for i, s := range steps {
		label, ok := tb.update(s.block, "task", s.st)
		if label != s.want || ok != (s.want != "") {
			t.Errorf("step %d: got %q, %v; want %q", i, label, ok, s.want)
		}
	}
}
