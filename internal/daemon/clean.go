package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/monochromegane/jarvis/internal/daemon/store"
	"github.com/monochromegane/jarvis/internal/git"
	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

type CleanRequest struct {
	Tasks []string
	Done  bool
	Force bool
}

type CleanOutcome string

const (
	Cleaned      CleanOutcome = "cleaned"
	AlreadyClean CleanOutcome = "already clean"
	Refused      CleanOutcome = "refused"
	Failed       CleanOutcome = "failed"
)

type CleanResult struct {
	Task    task.ID
	Outcome CleanOutcome
	Reason  string
}

func (s *server) handleClean(w http.ResponseWriter, r *http.Request) {
	var req CleanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.Tasks) == 0 && !req.Done {
		http.Error(w, "name a task or pass --done", http.StatusBadRequest)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	var ids []task.ID
	for _, id := range req.Tasks {
		if !slices.Contains(ids, task.ID(id)) {
			ids = append(ids, task.ID(id))
		}
	}
	if req.Done {
		ts, err := s.store.List(ctx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, t := range ts {
			if t.Phase == task.Done && !slices.Contains(ids, t.ID) {
				ids = append(ids, t.ID)
			}
		}
	}
	results := []CleanResult{}
	for _, id := range ids {
		res := CleanResult{Task: id}
		var err error
		if res.Outcome, err = s.clean(ctx, id, req.Force); err != nil {
			res.Reason = err.Error()
		}
		results = append(results, res)
	}
	json.NewEncoder(w).Encode(results)
}

func (s *server) clean(ctx context.Context, id task.ID, force bool) (CleanOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.store.Get(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return Refused, fmt.Errorf("no task %s", id)
	}
	if err != nil {
		return Failed, err
	}
	switch t.Phase {
	case task.CleanedUp:
		return AlreadyClean, nil
	case task.Queued:
		return Refused, errors.New("a queued task has nothing to clean")
	}
	tasksDir := filepath.Join(s.cfg.Home, "tasks")
	if rel, err := filepath.Rel(tasksDir, t.Dir); err != nil || rel == "." || !filepath.IsLocal(rel) {
		return Refused, fmt.Errorf("its directory %s is not under %s", t.Dir, tasksDir)
	}
	if !force {
		if outcome, err := unsavedWork(ctx, t); err != nil {
			return outcome, err
		}
	}
	if t.Phase == task.Active {
		if err := closeSession(ctx, t.RexSession); err != nil {
			return Failed, err
		}
		if err := s.store.MovePhase(ctx, t.ID, task.Active, task.Done, time.Now()); err != nil {
			return Failed, err
		}
		if t, err = s.store.Get(ctx, id); err != nil {
			return Failed, err
		}
		if !force {
			if outcome, err := unsavedWork(ctx, t); err != nil {
				return outcome, fmt.Errorf("its session is closed and the task is now done, but %w", err)
			}
		}
	}
	for _, ws := range t.Workspaces {
		if wt := ws.Worktree; wt != nil {
			if err := git.RemoveWorktree(ctx, wt.Source, ws.Dir, wt.Branch); err != nil {
				return Failed, err
			}
		}
	}
	if err := os.RemoveAll(t.Dir); err != nil {
		return Failed, err
	}
	if err := s.store.MovePhase(ctx, t.ID, task.Done, task.CleanedUp, time.Now()); err != nil {
		return Failed, err
	}
	return Cleaned, nil
}

func unsavedWork(ctx context.Context, t task.Task) (CleanOutcome, error) {
	for _, ws := range t.Workspaces {
		wt := ws.Worktree
		if wt == nil {
			continue
		}
		if _, err := os.Stat(ws.Dir); err == nil {
			dirty, err := git.Dirty(ctx, ws.Dir)
			if err != nil {
				return Failed, err
			}
			if dirty {
				return Refused, fmt.Errorf("worktree %s has uncommitted changes; --force discards them", ws.Dir)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return Failed, err
		}
		n, err := git.CommitsOnNoRemote(ctx, wt.Source, wt.Branch)
		if err != nil {
			return Failed, err
		}
		if n > 0 {
			return Refused, fmt.Errorf("branch %s of %s has %d commits on no remote; --force deletes them", wt.Branch, wt.Repo, n)
		}
	}
	repo, err := unrecordedRepo(t)
	if err != nil {
		return Failed, err
	}
	if repo != "" {
		return Refused, fmt.Errorf("%s is a git checkout jarvis did not create; --force deletes it", repo)
	}
	return "", nil
}

func unrecordedRepo(t task.Task) (string, error) {
	skip := map[string]bool{filepath.Join(t.Dir, ".jarvis"): true}
	for _, ws := range t.Workspaces {
		if ws.Worktree != nil {
			skip[filepath.Clean(ws.Dir)] = true
		}
	}
	var repo string
	err := filepath.WalkDir(t.Dir, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.IsDir() && skip[path] {
			return filepath.SkipDir
		}
		if d.Name() == ".git" {
			repo = filepath.Dir(path)
			return filepath.SkipAll
		}
		return nil
	})
	return repo, err
}

func closeSession(ctx context.Context, session rex.SessionID) error {
	sessions, err := rex.Sessions(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(sessions, func(s rex.Session) bool { return s.ID == session }) {
		return nil
	}
	return rex.Kill(ctx, session)
}
