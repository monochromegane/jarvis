package daemon

import (
	"context"
	"errors"
	"log"

	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

// reopenLost runs before jarvisd watches Rex, so an active task with no session lost it while no jarvisd watched, as in a reboot.
func (s *server) reopenLost(ctx context.Context) {
	sessions, err := rex.Sessions(ctx)
	if err != nil {
		log.Printf("reopen tasks: %v", err)
		return
	}
	live := map[rex.SessionID]bool{}
	for _, se := range sessions {
		live[se.ID] = true
	}
	ts, err := s.store.Active(ctx)
	if err != nil {
		log.Printf("reopen tasks: %v", err)
		return
	}
	for _, t := range ts {
		if live[t.RexSession] {
			continue
		}
		if err := s.reopen(ctx, t); err != nil {
			log.Printf("reopen task %s: %v", t.ID, err)
			continue
		}
		log.Printf("reopened task %s", t.ID)
	}
}

func (s *server) reopen(ctx context.Context, t task.Task) (err error) {
	if len(t.Workspaces) == 0 || len(t.Workspaces[0].Agents) == 0 {
		return errors.New("its first workspace has no agent")
	}
	cmds := map[task.AgentID][]string{}
	for i, ws := range t.Workspaces {
		if ws.Done && i > 0 {
			continue
		}
		for _, a := range ws.Agents {
			if cmds[a.ID], err = s.resumeCmd(t, a); err != nil {
				return err
			}
		}
	}
	first := &t.Workspaces[0]
	created, err := rex.New(ctx, t.Title, first.Dir, cmds[first.Agents[0].ID])
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, rex.Kill(ctx, created.Session))
		}
	}()
	t.RexSession, first.RexWindow, first.Agents[0].RexBlock = created.Session, created.Window, created.Block
	for i := range t.Workspaces {
		ws := &t.Workspaces[i]
		if i > 0 {
			ws.RexWindow = ""
			if ws.Done {
				continue
			}
			if ws.Worktree != nil {
				if ws.RexWindow, _, err = rex.NewWindow(ctx, t.RexSession, windowName(t, *ws), ws.Dir, nil); err != nil {
					return err
				}
			}
		}
		for j := range ws.Agents {
			if i == 0 && j == 0 {
				continue
			}
			if ws.RexWindow, ws.Agents[j].RexBlock, err = runAgent(ctx, t, *ws, cmds[ws.Agents[j].ID]); err != nil {
				return err
			}
		}
	}
	return s.store.Reopen(ctx, t)
}
