package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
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
		if ctx.Err() != nil {
			return
		}
		wait := s.cfg.PRInterval
		if err != nil {
			backoff = min(2*backoff, maxPRBackoff)
			wait = backoff
			log.Printf("follow pull requests: %v; retrying in %v", err, wait)
		} else {
			backoff = s.cfg.PRInterval
		}
		if d := time.Until(resume); d > wait {
			log.Printf("GitHub rate limit is low; next pull request check at %v", resume)
			wait = d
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
	type hostQuery struct {
		prs      []task.PR
		branches []github.Branch
	}
	queries := map[string]*hostQuery{}
	query := func(r task.Repo) *hostQuery {
		if queries[r.Host()] == nil {
			queries[r.Host()] = &hostQuery{}
		}
		return queries[r.Host()]
	}
	for _, t := range ts {
		for _, ws := range t.Workspaces {
			switch {
			case ws.Done:
			case ws.PR != nil:
				tracked = append(tracked, followed{t, ws})
				q := query(ws.PR.Repo)
				q.prs = append(q.prs, *ws.PR)
			case ws.Worktree != nil:
				finding = append(finding, followed{t, ws})
				q := query(ws.Worktree.Repo)
				q.branches = append(q.branches, github.Branch{Repo: ws.Worktree.Repo, Name: ws.Worktree.Branch})
			}
		}
	}
	if len(queries) == 0 {
		return time.Time{}, nil
	}
	seen, err := s.store.Seen(ctx)
	if err != nil {
		return time.Time{}, err
	}
	viewers := map[string]string{}
	snapshots := map[task.PR]github.Snapshot{}
	found := map[github.Branch]task.PR{}
	var resume time.Time
	var errs []error
	for _, host := range slices.Sorted(maps.Keys(queries)) {
		res, err := github.Fetch(ctx, host, queries[host].prs, queries[host].branches)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", host, err))
			continue
		}
		for _, e := range res.Errors {
			log.Printf("follow pull requests on %s: %s", host, e)
		}
		viewers[host] = res.Viewer
		maps.Copy(snapshots, res.PRs)
		maps.Copy(found, res.Found)
		if rl := res.RateLimit; rl.Remaining*10 < rl.Limit && rl.ResetAt.After(resume) {
			resume = rl.ResetAt
		}
	}
	for _, f := range finding {
		host := f.ws.Worktree.Repo.Host()
		pr, ok := found[github.Branch{Repo: f.ws.Worktree.Repo, Name: f.ws.Worktree.Branch}]
		if !ok || snapshots[pr].Author != viewers[host] || slices.Contains(queries[host].prs, pr) {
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
		if cur, ok := snapshots[*f.ws.PR]; ok {
			prev, has := seen[f.ws.ID]
			s.applyPR(ctx, f.task, f.ws, prev, has, cur, viewers[f.ws.PR.Repo.Host()])
		}
	}
	return resume, errors.Join(errs...)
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
		if ws.RexWindow == "" {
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
