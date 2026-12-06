package daemon

import (
	"context"
	"log"
	"os"
	"slices"
	"time"

	"github.com/monochromegane/jarvis/internal/daemon/store"
	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

type watcher struct {
	store *store.Store
	self  rex.SessionID
	exit  context.CancelFunc
	tabs  tabs
}

func watch(ctx context.Context, st *store.Store, exit context.CancelFunc) {
	w := &watcher{store: st, exit: exit}
	if b := os.Getenv("REX_BLOCK"); b == "" {
		log.Print("REX_BLOCK is unset; jarvisd will not exit with its Rex session")
	} else if s, err := rex.BlockSession(ctx, rex.BlockID(b)); err != nil {
		log.Printf("jarvisd will not exit with its Rex session: %v", err)
	} else {
		w.self = s
	}
	delay := time.Second
	for {
		started := time.Now()
		w.tabs = newTabs()
		err := rex.Events(ctx, func() { w.reconcile(ctx) }, func(e rex.Event) { w.handle(ctx, e) })
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			delay = time.Second
		}
		log.Printf("%v; reconnecting in %v", err, delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(2*delay, 30*time.Second)
	}
}

func (w *watcher) reconcile(ctx context.Context) {
	sessions, err := rex.Sessions(ctx)
	if err != nil {
		log.Print(err)
		return
	}
	live := map[rex.SessionID]bool{}
	for _, s := range sessions {
		live[s.ID] = true
	}
	if w.self != "" && !live[w.self] {
		w.exit()
		return
	}
	ts, err := w.store.Active(ctx)
	if err != nil {
		log.Print(err)
		return
	}
	for _, t := range ts {
		if !live[t.RexSession] {
			w.finish(ctx, t.RexSession)
			continue
		}
		for _, ws := range t.Workspaces {
			for _, a := range ws.Agents {
				st, err := rex.ProgramStatus(ctx, t.RexSession, a.RexBlock)
				if err != nil {
					log.Print(err)
					continue
				}
				w.show(ctx, t, ws, a, st)
			}
		}
	}
}

func (w *watcher) handle(ctx context.Context, e rex.Event) {
	switch e := e.(type) {
	case rex.SessionDestroyed:
		if e.Session == w.self {
			w.exit()
			return
		}
		w.finish(ctx, e.Session)
	case rex.StatusChanged:
		w.showBlock(ctx, e.Block, e.Status)
	case rex.StatusRemoved:
		w.showBlock(ctx, e.Block, rex.Status{})
	}
}

func (w *watcher) finish(ctx context.Context, s rex.SessionID) {
	if err := w.store.FinishSession(ctx, s, time.Now()); err != nil {
		log.Print(err)
	}
}

func (w *watcher) showBlock(ctx context.Context, b rex.BlockID, st rex.Status) {
	ts, err := w.store.Active(ctx)
	if err != nil {
		log.Print(err)
		return
	}
	for _, t := range ts {
		for _, ws := range t.Workspaces {
			for _, a := range ws.Agents {
				if a.RexBlock == b {
					w.show(ctx, t, ws, a, st)
				}
			}
		}
	}
}

func (w *watcher) show(ctx context.Context, t task.Task, ws task.Workspace, a task.Agent, st rex.Status) {
	name := t.Title
	if ws.Worktree != nil {
		name = ws.Worktree.Repo.Name()
	}
	label, ok := w.tabs.update(ws, name, a.RexBlock, st)
	if !ok {
		return
	}
	if err := rex.RenameWindow(ctx, t.RexSession, ws.RexWindow, label); err != nil {
		log.Print(err)
		delete(w.tabs.labels, ws.RexWindow)
	}
}

type tabs struct {
	seen    map[rex.BlockID]time.Time
	blocked map[rex.BlockID]bool
	labels  map[rex.WindowID]string
}

func newTabs() tabs {
	return tabs{seen: map[rex.BlockID]time.Time{}, blocked: map[rex.BlockID]bool{}, labels: map[rex.WindowID]string{}}
}

func (t tabs) update(ws task.Workspace, name string, b rex.BlockID, st rex.Status) (string, bool) {
	if !st.UpdatedAt.IsZero() {
		if st.UpdatedAt.Before(t.seen[b]) {
			return "", false
		}
		t.seen[b] = st.UpdatedAt
	}
	t.blocked[b] = st.State == "blocked"
	label := name
	if slices.ContainsFunc(ws.Agents, func(a task.Agent) bool { return t.blocked[a.RexBlock] }) {
		label = "⏸ " + name
	}
	if t.labels[ws.RexWindow] == label {
		return "", false
	}
	t.labels[ws.RexWindow] = label
	return label, true
}
