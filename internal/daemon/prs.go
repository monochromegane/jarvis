package daemon

import (
	"context"
	"log"
	"slices"
	"time"

	"github.com/monochromegane/jarvis/internal/github"
	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

const maxPRBackoff = 30 * time.Minute

func (s *server) followPRs(ctx context.Context) {
	backoff := s.cfg.PRInterval
	for {
		resume, err := s.pollPRs(ctx)
		wait := s.cfg.PRInterval
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			backoff = min(2*backoff, maxPRBackoff)
			wait = backoff
			log.Printf("follow pull requests: %v; retrying in %v", err, wait)
		default:
			backoff = s.cfg.PRInterval
			if d := time.Until(resume); d > wait {
				log.Printf("GitHub rate limit is low; next pull request check at %v", resume)
				wait = d
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

type followed struct {
	task task.Task
	ws   task.Workspace
}

func (s *server) pollPRs(ctx context.Context) (time.Time, error) {
	ts, err := s.store.Active(ctx)
	if err != nil {
		return time.Time{}, err
	}
	var tracked, finding []followed
	var prs []task.PR
	var branches []github.Branch
	for _, t := range ts {
		for _, ws := range t.Workspaces {
			switch {
			case ws.Done:
			case ws.PR != nil:
				tracked = append(tracked, followed{t, ws})
				prs = append(prs, *ws.PR)
			case ws.Worktree != nil:
				finding = append(finding, followed{t, ws})
				branches = append(branches, github.Branch{Repo: ws.Worktree.Repo, Name: ws.Worktree.Branch})
			}
		}
	}
	if len(prs)+len(branches) == 0 {
		return time.Time{}, nil
	}
	seen, err := s.store.Seen(ctx)
	if err != nil {
		return time.Time{}, err
	}
	res, err := github.Fetch(ctx, prs, branches)
	if err != nil {
		return time.Time{}, err
	}
	for _, e := range res.Errors {
		log.Printf("follow pull requests: %s", e)
	}
	for i, f := range finding {
		pr, ok := res.Found[branches[i]]
		if !ok || res.PRs[pr].Author != res.Viewer || slices.Contains(prs, pr) {
			continue
		}
		if err := s.recordPR(ctx, f.ws.ID, pr); err != nil {
			log.Printf("record %s on workspace %s: %v", pr, f.ws.ID, err)
			continue
		}
		f.ws.PR = &pr
		seen[f.ws.ID] = github.Snapshot{}
		tracked = append(tracked, f)
	}
	for _, f := range tracked {
		if cur, ok := res.PRs[*f.ws.PR]; ok {
			prev, has := seen[f.ws.ID]
			s.applyPR(ctx, f.task, f.ws, prev, has, cur, res.Viewer)
		}
	}
	if rl := res.RateLimit; rl.Remaining*10 < rl.Limit {
		return rl.ResetAt, nil
	}
	return time.Time{}, nil
}

func (s *server) recordPR(ctx context.Context, ws task.WorkspaceID, pr task.PR) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store.RecordPR(ctx, ws, pr)
}

func (s *server) applyPR(ctx context.Context, t task.Task, ws task.Workspace, prev github.Snapshot, has bool, cur github.Snapshot, viewer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	done := cur.State != github.Open
	if done && ws.Worktree == nil {
		if err := s.store.SetSeen(ctx, ws.ID, cur, true); err != nil {
			log.Printf("finish workspace %s: %v", ws.ID, err)
			return
		}
		if err := rex.CloseWindow(ctx, t.RexSession, ws.RexWindow); err != nil {
			log.Printf("close the window of workspace %s: %v", ws.ID, err)
		}
		return
	}
	if cs := github.Changes(prev, cur, viewer); has && len(cs) > 0 {
		if len(ws.Agents) == 0 {
			log.Printf("workspace %s has no agent to tell that %s changed", ws.ID, ws.PR)
			return
		}
		if err := s.deliver(ctx, t, ws.Agents[len(ws.Agents)-1], github.Describe(*ws.PR, cs)); err != nil {
			log.Printf("tell workspace %s that %s changed: %v", ws.ID, ws.PR, err)
			return
		}
	}
	if err := s.store.SetSeen(ctx, ws.ID, cur, done); err != nil {
		log.Printf("record what workspace %s has seen of %s: %v", ws.ID, ws.PR, err)
	}
}
