package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/monochromegane/jarvis/internal/daemon/store"
	"github.com/monochromegane/jarvis/internal/ghq"
	"github.com/monochromegane/jarvis/internal/git"
	"github.com/monochromegane/jarvis/internal/profile"
	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

type Config struct {
	Home       string
	ClaudeArgs []string
	PRInterval time.Duration
}

func SocketPath(home string) string { return filepath.Join(home, "jarvisd.sock") }

func ProfilesDir(home string) string { return filepath.Join(home, "profiles") }

type NewTaskRequest struct {
	Request string
	Title   string
	Kind    string
	Refs    []string
	Profile string
}

type NewAgentRequest struct {
	Workspace   string
	CallerBlock rex.BlockID
	Fork        bool
	Profile     string
	Prompt      string
}

type SendRequest struct {
	Agent   string
	Message string
}

type NewWorkspaceRequest struct {
	Task          string
	CallerSession rex.SessionID
	Repo          string
	Branch        string
	PR            string
}

func PrepareHome(home string) error {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(home, 0o700); err != nil {
		return err
	}
	return os.MkdirAll(filepath.Join(home, "tasks"), 0o755)
}

func Run(ctx context.Context, cfg Config) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := PrepareHome(cfg.Home); err != nil {
		return err
	}
	st, err := store.OpenOrReset(filepath.Join(cfg.Home, "jarvis.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	sock := SocketPath(cfg.Home)
	if c, err := net.Dial("unix", sock); err == nil {
		c.Close()
		return fmt.Errorf("a daemon already listens on %s", sock)
	}
	os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}

	s := &server{cfg: cfg, store: st, claudePoll: 200 * time.Millisecond, claudeWait: 30 * time.Second}
	s.reopenLost(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { watch(ctx, st, cancel) })
	wg.Go(func() { s.followPRs(ctx) })
	defer func() {
		cancel()
		wg.Wait()
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /tasks", s.handleNewTask)
	mux.HandleFunc("GET /tasks", s.handleList)
	mux.HandleFunc("POST /tasks/clean", s.handleClean)
	mux.HandleFunc("POST /workspaces", s.handleNewWorkspace)
	mux.HandleFunc("POST /agents", s.handleNewAgent)
	mux.HandleFunc("POST /messages", s.handleSend)
	srv := &http.Server{Handler: mux}
	go func() {
		<-ctx.Done()
		srv.Shutdown(context.Background())
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type server struct {
	cfg                    Config
	store                  *store.Store
	claudePoll, claudeWait time.Duration
	mu                     sync.Mutex
}

func (s *server) handleNewTask(w http.ResponseWriter, r *http.Request) {
	var req NewTaskRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	kind, err := task.ParseKind(req.Kind)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	request := strings.TrimSpace(req.Request)
	title := strings.TrimSpace(req.Title)
	if title == "" {
		if request == "" {
			http.Error(w, "a task with no request needs a title", http.StatusBadRequest)
			return
		}
		title = titleFrom(request)
	}
	refs, err := resolveRefs(r.Context(), req.Refs)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p, err := profile.Load(ProfilesDir(s.cfg.Home), req.Profile)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	l, err := newLaunch(s.cfg.Home, p, title)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	t, err := s.newTask(context.WithoutCancel(r.Context()), request, title, kind, refs, l)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(t)
}

func (s *server) handleList(w http.ResponseWriter, r *http.Request) {
	ts, err := s.store.List(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(ts)
}

func (s *server) handleNewWorkspace(w http.ResponseWriter, r *http.Request) {
	var req NewWorkspaceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	var (
		repo task.Repo
		pr   task.PR
		err  error
	)
	if req.PR != "" {
		if req.Repo != "" || req.Branch != "" {
			err = errors.New("a workspace takes either a worktree and branch or a pull request, not both")
		} else {
			pr, err = task.ParsePR(req.PR)
		}
	} else if repo, err = task.ParseRepo(req.Repo); err == nil {
		err = git.CheckBranchName(ctx, req.Branch)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, code, err := s.callerTask(ctx, req)
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	if t.Phase != task.Active || t.RexSession == "" {
		http.Error(w, fmt.Sprintf("task %s is %s; only an active task takes a new workspace", t.ID, t.Phase), http.StatusBadRequest)
		return
	}
	var ws task.Workspace
	if req.PR != "" {
		ws, err = s.newPRWorkspace(ctx, t, pr)
	} else {
		dir := worktreeDir(t, repo, req.Branch)
		if i := slices.IndexFunc(t.Workspaces, func(ws task.Workspace) bool {
			return ws.Worktree != nil && ws.Dir == dir
		}); i >= 0 {
			http.Error(w, fmt.Sprintf("workspace %s already has a worktree of %s at %s", t.Workspaces[i].ID, t.Workspaces[i].Worktree.Repo, dir), http.StatusConflict)
			return
		}
		var source string
		if source, err = ghq.Find(ctx, repo); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ws, err = s.newWorktree(ctx, t, dir, task.Worktree{Repo: repo, Source: source, Branch: req.Branch})
	}
	if errors.Is(err, store.ErrWorktreeTaken) || errors.Is(err, store.ErrPRTaken) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(ws)
}

func (s *server) callerTask(ctx context.Context, req NewWorkspaceRequest) (task.Task, int, error) {
	if req.Task != "" {
		t, err := s.store.Get(ctx, task.ID(req.Task))
		if errors.Is(err, store.ErrNotFound) {
			return t, http.StatusBadRequest, fmt.Errorf("no task %s", req.Task)
		}
		return t, http.StatusInternalServerError, err
	}
	if req.CallerSession == "" {
		return task.Task{}, http.StatusBadRequest, errors.New("run inside a task's Rex session or pass --task")
	}
	t, err := s.store.ActiveBySession(ctx, req.CallerSession)
	if errors.Is(err, store.ErrNotFound) {
		return t, http.StatusBadRequest, errors.New("this Rex session runs no active task; run inside a task's Rex session or pass --task")
	}
	return t, http.StatusInternalServerError, err
}

func worktreeDir(t task.Task, repo task.Repo, branch string) string {
	return filepath.Join(t.Dir, repo.Name()+"-"+strings.ReplaceAll(branch, "/", "-"))
}

func (s *server) newWorktree(ctx context.Context, t task.Task, dir string, wt task.Worktree) (task.Workspace, error) {
	if err := git.Fetch(ctx, wt.Source); err != nil {
		return task.Workspace{}, err
	}
	base, err := git.DefaultBranch(ctx, wt.Source)
	if err != nil {
		return task.Workspace{}, err
	}
	if err := git.AddWorktree(ctx, wt.Source, dir, wt.Branch, base); err != nil {
		return task.Workspace{}, err
	}
	ws := task.Workspace{ID: task.NewWorkspaceID(), Dir: dir, Worktree: &wt}
	if ws.RexWindow, _, err = rex.NewWindow(ctx, t.RexSession, windowName(t, ws), dir, nil); err != nil {
		return task.Workspace{}, errors.Join(err, git.RemoveWorktree(ctx, wt.Source, dir, wt.Branch))
	}
	if err := s.store.InsertWorkspace(ctx, t.ID, ws); err != nil {
		return task.Workspace{}, errors.Join(err, rex.CloseWindow(ctx, t.RexSession, ws.RexWindow), git.RemoveWorktree(ctx, wt.Source, dir, wt.Branch))
	}
	return ws, nil
}

func (s *server) newPRWorkspace(ctx context.Context, t task.Task, pr task.PR) (task.Workspace, error) {
	ts, err := s.store.List(ctx)
	if err != nil {
		return task.Workspace{}, err
	}
	for _, other := range ts {
		for _, ws := range other.Workspaces {
			if ws.PR != nil && *ws.PR == pr && !ws.Done {
				return task.Workspace{}, fmt.Errorf("%w: %s is in workspace %s of task %s", store.ErrPRTaken, pr, ws.ID, other.ID)
			}
		}
	}
	ws := task.Workspace{ID: task.NewWorkspaceID(), Dir: t.Dir, PR: &pr}
	return ws, s.store.InsertWorkspace(ctx, t.ID, ws)
}

func windowName(t task.Task, ws task.Workspace) string {
	switch {
	case ws.PR != nil:
		return fmt.Sprintf("%s#%d", ws.PR.Repo.Name(), ws.PR.Number)
	case ws.Worktree != nil:
		return ws.Worktree.Repo.Name() + ":" + ws.Worktree.Branch
	}
	return t.Title
}

func (s *server) handleNewAgent(w http.ResponseWriter, r *http.Request) {
	var req NewAgentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	p, err := profile.Load(ProfilesDir(s.cfg.Home), req.Profile)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ts, err := s.store.Active(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	caller, called := findAgent(ts, func(a task.Agent) bool { return req.CallerBlock != "" && a.RexBlock == req.CallerBlock })
	t, ws, found := caller.task, caller.ws, called
	if req.Workspace != "" {
		t, ws, found = findWorkspace(ts, task.WorkspaceID(req.Workspace))
	}
	switch {
	case !found && req.Workspace != "":
		http.Error(w, fmt.Sprintf("no workspace %s in an active task", req.Workspace), http.StatusBadRequest)
		return
	case !found:
		http.Error(w, "run inside a jarvis agent or pass --ws", http.StatusBadRequest)
		return
	case req.Fork && !called:
		http.Error(w, "--fork forks the calling agent; run inside a jarvis agent", http.StatusBadRequest)
		return
	}
	l, err := newLaunch(s.cfg.Home, p, t.Title)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Fork {
		l.agent.ForkedFrom = caller.agent.ClaudeID
	}
	a, err := s.newAgent(ctx, t, ws, l, req.Prompt)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(a)
}

func (s *server) newAgent(ctx context.Context, t task.Task, ws task.Workspace, l launch, prompt string) (task.Agent, error) {
	cmd, err := s.writeLaunch(t.Dir, t.Refs, l, prompt)
	if err != nil {
		return task.Agent{}, err
	}
	a := l.agent
	window, block, err := runAgent(ctx, t, ws, cmd)
	if err != nil {
		return task.Agent{}, errors.Join(err, removeLaunch(t.Dir, a.ID))
	}
	a.RexBlock = block
	if err := s.store.InsertAgent(ctx, ws.ID, window, a); err != nil {
		var undo error
		if ws.RexWindow == "" {
			undo = rex.CloseWindow(ctx, t.RexSession, window)
		} else {
			undo = rex.CloseBlock(ctx, t.RexSession, block)
		}
		return task.Agent{}, errors.Join(err, undo, removeLaunch(t.Dir, a.ID))
	}
	return a, nil
}

func runAgent(ctx context.Context, t task.Task, ws task.Workspace, cmd []string) (rex.WindowID, rex.BlockID, error) {
	if ws.RexWindow == "" {
		return rex.NewWindow(ctx, t.RexSession, windowName(t, ws), ws.Dir, cmd)
	}
	block, err := rex.SplitWindow(ctx, t.RexSession, ws.RexWindow, ws.Dir, cmd)
	return ws.RexWindow, block, err
}

func (s *server) handleSend(w http.ResponseWriter, r *http.Request) {
	var req SendRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		http.Error(w, "empty message", http.StatusBadRequest)
		return
	}
	ts, err := s.store.Active(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	p, found := findAgent(ts, func(a task.Agent) bool { return string(a.ID) == req.Agent })
	t, a := p.task, p.agent
	if !found {
		http.Error(w, fmt.Sprintf("no agent %s in an active task", req.Agent), http.StatusBadRequest)
		return
	}
	switch err := s.deliver(r.Context(), t, a, msg); {
	case errors.Is(err, errClaudeNotStarted):
		http.Error(w, err.Error(), http.StatusGatewayTimeout)
		return
	case errors.As(err, new(blockedError)):
		http.Error(w, err.Error(), http.StatusConflict)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(a)
}

type blockedError struct {
	agent  task.AgentID
	prompt string
}

func (e blockedError) Error() string {
	return fmt.Sprintf("agent %s is waiting at %s in Rex; answer it there first", e.agent, e.prompt)
}

func (s *server) deliver(ctx context.Context, t task.Task, a task.Agent, msg string) error {
	st, err := s.waitClaude(ctx, t.RexSession, a.RexBlock)
	switch {
	case errors.Is(err, errClaudeNotStarted):
		return fmt.Errorf("agent %s's Claude did not start within %s: %w", a.ID, s.claudeWait, err)
	case err != nil:
		return err
	case st.State == "blocked":
		// Claude would take the message's Enter as the prompt's answer and drop the text.
		prompt := "a " + st.Kind + " prompt"
		if st.Msg != "" {
			prompt += " (" + st.Msg + ")"
		}
		return blockedError{a.ID, prompt}
	}
	return rex.Submit(context.WithoutCancel(ctx), t.RexSession, a.RexBlock, msg)
}

type placed struct {
	task  task.Task
	ws    task.Workspace
	agent task.Agent
}

func findAgent(ts []task.Task, match func(task.Agent) bool) (placed, bool) {
	for _, t := range ts {
		for _, ws := range t.Workspaces {
			for _, a := range ws.Agents {
				if match(a) {
					return placed{t, ws, a}, true
				}
			}
		}
	}
	return placed{}, false
}

func findWorkspace(ts []task.Task, id task.WorkspaceID) (task.Task, task.Workspace, bool) {
	for _, t := range ts {
		for _, ws := range t.Workspaces {
			if ws.ID == id {
				return t, ws, true
			}
		}
	}
	return task.Task{}, task.Workspace{}, false
}

var errClaudeNotStarted = errors.New("claude has not published its status")

// Claude drops the Enter of a message sent before it publishes its status.
func (s *server) waitClaude(ctx context.Context, session rex.SessionID, block rex.BlockID) (rex.Status, error) {
	deadline := time.Now().Add(s.claudeWait)
	for {
		st, err := rex.ClaudeStatus(ctx, session, block)
		if err != nil || st.State != "" {
			return st, err
		}
		if time.Now().After(deadline) {
			return rex.Status{}, errClaudeNotStarted
		}
		select {
		case <-ctx.Done():
			return rex.Status{}, ctx.Err()
		case <-time.After(s.claudePoll):
		}
	}
}

func resolveRefs(ctx context.Context, repos []string) ([]task.Ref, error) {
	var refs []task.Ref
	seen := map[task.Repo]bool{}
	for _, s := range repos {
		repo, err := task.ParseRepo(s)
		if err != nil {
			return nil, err
		}
		if seen[repo] {
			return nil, fmt.Errorf("%s is given twice", repo)
		}
		seen[repo] = true
		source, err := ghq.Find(ctx, repo)
		if err != nil {
			return nil, err
		}
		refs = append(refs, task.Ref{Repo: repo, Source: source})
	}
	return refs, nil
}

func (s *server) newTask(ctx context.Context, request, title string, kind task.Kind, refs []task.Ref, l launch) (task.Task, error) {
	now := time.Now()
	id := task.NewID(now)
	dir := filepath.Join(s.cfg.Home, "tasks", string(id))
	cmd, err := s.writeLaunch(dir, refs, l, request)
	if err != nil {
		os.RemoveAll(dir)
		return task.Task{}, err
	}
	created, err := rex.New(ctx, title, dir, cmd)
	if err != nil {
		os.RemoveAll(dir)
		return task.Task{}, err
	}
	agent := l.agent
	agent.RexBlock = created.Block
	t := task.Task{
		ID: id, Title: title, Kind: kind, Phase: task.Active, Request: request, Dir: dir, Refs: refs,
		RexSession: created.Session,
		Workspaces: []task.Workspace{{
			ID: task.NewWorkspaceID(), Dir: dir, RexWindow: created.Window,
			Agents: []task.Agent{agent},
		}},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.store.Insert(ctx, t); err != nil {
		return task.Task{}, errors.Join(err, rex.Kill(ctx, created.Session), os.RemoveAll(dir))
	}
	return s.store.Get(ctx, id)
}

func titleFrom(request string) string {
	line, _, _ := strings.Cut(request, "\n")
	if r := []rune(strings.TrimSpace(line)); len(r) > 40 {
		return string(r[:39]) + "…"
	}
	return strings.TrimSpace(line)
}
