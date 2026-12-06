package daemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

	watched := make(chan struct{})
	go func() {
		watch(ctx, st, cancel)
		close(watched)
	}()
	defer func() {
		cancel()
		<-watched
	}()

	s := &server{cfg: cfg, store: st, claudePoll: 200 * time.Millisecond, claudeWait: 30 * time.Second}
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
	settings, err := withHooks(p.Settings, jarvisHooks(title))
	if err != nil {
		http.Error(w, fmt.Sprintf("profile %s: %v", p.Name, err), http.StatusBadRequest)
		return
	}
	t, err := s.newTask(context.WithoutCancel(r.Context()), request, title, kind, refs, p, settings)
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
	repo, err := task.ParseRepo(req.Repo)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := git.CheckBranchName(ctx, req.Branch); err != nil {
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
	if i := slices.IndexFunc(t.Workspaces, func(ws task.Workspace) bool {
		return ws.Worktree != nil && ws.Worktree.Repo.Name() == repo.Name()
	}); i >= 0 {
		http.Error(w, fmt.Sprintf("task %s already has a worktree of %s at %s", t.ID, t.Workspaces[i].Worktree.Repo, t.Workspaces[i].Dir), http.StatusConflict)
		return
	}
	source, err := ghq.Find(ctx, repo)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ws, err := s.newWorktree(ctx, t, task.Worktree{Repo: repo, Source: source, Branch: req.Branch})
	if errors.Is(err, store.ErrWorktreeTaken) {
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

func (s *server) newWorktree(ctx context.Context, t task.Task, wt task.Worktree) (task.Workspace, error) {
	if err := git.Fetch(ctx, wt.Source); err != nil {
		return task.Workspace{}, err
	}
	base, err := git.DefaultBranch(ctx, wt.Source)
	if err != nil {
		return task.Workspace{}, err
	}
	dir := filepath.Join(t.Dir, wt.Repo.Name())
	if err := git.AddWorktree(ctx, wt.Source, dir, wt.Branch, base); err != nil {
		return task.Workspace{}, err
	}
	window, err := rex.NewWindow(ctx, t.RexSession, wt.Repo.Name(), dir)
	if err != nil {
		return task.Workspace{}, errors.Join(err, git.RemoveWorktree(ctx, wt.Source, dir, wt.Branch))
	}
	ws := task.Workspace{ID: task.NewWorkspaceID(), Dir: dir, RexWindow: window, Worktree: &wt}
	if err := s.store.InsertWorkspace(ctx, t.ID, ws); err != nil {
		return task.Workspace{}, errors.Join(err, rex.CloseWindow(ctx, t.RexSession, window), git.RemoveWorktree(ctx, wt.Source, dir, wt.Branch))
	}
	return ws, nil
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
	settings, err := withHooks(p.Settings, jarvisHooks(t.Title))
	if err != nil {
		http.Error(w, fmt.Sprintf("profile %s: %v", p.Name, err), http.StatusBadRequest)
		return
	}
	a := task.Agent{ID: task.NewAgentID(), ClaudeID: newUUID(), Profile: p.Name}
	if req.Fork {
		a.ForkedFrom = caller.agent.ClaudeID
	}
	if a, err = s.newAgent(ctx, t, ws, a, settings, p.PromptFile, req.Prompt); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(a)
}

func (s *server) newAgent(ctx context.Context, t task.Task, ws task.Workspace, a task.Agent, settings map[string]any, promptFile, prompt string) (task.Agent, error) {
	settingsFile := agentSettingsFile(t.Dir, a.ID)
	if err := writeJSON(settingsFile, settings); err != nil {
		return task.Agent{}, err
	}
	cmd := s.claudeCmd(launch{refs: t.Refs, agent: a, settingsFile: settingsFile, promptFile: promptFile, prompt: prompt})
	block, err := rex.SplitWindow(ctx, t.RexSession, ws.RexWindow, ws.Dir, cmd)
	if err != nil {
		return task.Agent{}, errors.Join(err, os.Remove(settingsFile))
	}
	a.RexBlock = block
	if err := s.store.InsertAgent(ctx, ws.ID, a); err != nil {
		return task.Agent{}, errors.Join(err, rex.CloseBlock(ctx, t.RexSession, block), os.Remove(settingsFile))
	}
	return a, nil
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
	st, err := s.waitClaude(r.Context(), t.RexSession, a.RexBlock)
	switch {
	case errors.Is(err, errClaudeNotStarted):
		http.Error(w, fmt.Sprintf("agent %s's Claude did not start within %s", a.ID, s.claudeWait), http.StatusGatewayTimeout)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	case st.State == "blocked":
		// Claude would take the message's Enter as the prompt's answer and drop the text.
		prompt := "a " + st.Kind + " prompt"
		if st.Msg != "" {
			prompt += " (" + st.Msg + ")"
		}
		http.Error(w, fmt.Sprintf("agent %s is waiting at %s in Rex; answer it there first", a.ID, prompt), http.StatusConflict)
		return
	}
	if err := rex.Submit(context.WithoutCancel(r.Context()), t.RexSession, a.RexBlock, msg); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(a)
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

func (s *server) newTask(ctx context.Context, request, title string, kind task.Kind, refs []task.Ref, p profile.Profile, settings map[string]any) (task.Task, error) {
	now := time.Now()
	id := task.NewID(now)
	dir := filepath.Join(s.cfg.Home, "tasks", string(id))
	agent := task.Agent{ID: task.NewAgentID(), ClaudeID: newUUID(), Profile: p.Name}
	settingsFile := agentSettingsFile(dir, agent.ID)
	if err := writeJSON(settingsFile, settings); err != nil {
		os.RemoveAll(dir)
		return task.Task{}, err
	}
	cmd := s.claudeCmd(launch{refs: refs, agent: agent, settingsFile: settingsFile, promptFile: p.PromptFile, prompt: request})
	created, err := rex.New(ctx, title, dir, cmd)
	if err != nil {
		os.RemoveAll(dir)
		return task.Task{}, err
	}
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

func agentSettingsFile(taskDir string, id task.AgentID) string {
	return filepath.Join(taskDir, ".jarvis", "agents", string(id)+".json")
}

type launch struct {
	refs         []task.Ref
	agent        task.Agent
	settingsFile string
	promptFile   string
	prompt       string
}

func (s *server) claudeCmd(l launch) []string {
	cmd := append([]string{"claude"}, s.cfg.ClaudeArgs...)
	for _, r := range l.refs {
		cmd = append(cmd, "--add-dir", r.Source)
	}
	if l.agent.ForkedFrom != "" {
		cmd = append(cmd, "--resume", string(l.agent.ForkedFrom), "--fork-session")
	}
	cmd = append(cmd, "--session-id", string(l.agent.ClaudeID), "--settings", l.settingsFile)
	if l.promptFile != "" {
		cmd = append(cmd, "--append-system-prompt-file", l.promptFile)
	}
	if p := strings.TrimSpace(l.prompt); p != "" {
		cmd = append(cmd, "--", p)
	}
	return cmd
}

func jarvisHooks(title string) map[string][]any {
	group := func(matcher string, args ...string) []any {
		cmd := "jarvis hook --title " + shellQuote(title) + " " + strings.Join(args, " ")
		g := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": cmd}}}
		if matcher != "" {
			g["matcher"] = matcher
		}
		return []any{g}
	}
	return map[string][]any{
		"UserPromptSubmit": group("", "working"),
		"Stop":             group("", "blocked", "question"),
		"Notification":     group("permission_prompt", "blocked", "permission"),
	}
}

// withHooks exists because claude applies only the last --settings it is given.
func withHooks(settings map[string]any, hooks map[string][]any) (map[string]any, error) {
	merged := map[string]any{}
	if h, ok := settings["hooks"]; ok {
		m, ok := h.(map[string]any)
		if !ok {
			return nil, errors.New("hooks must be an object")
		}
		maps.Copy(merged, m)
	}
	for event, groups := range hooks {
		var own []any
		if g, ok := merged[event]; ok {
			if own, ok = g.([]any); !ok {
				return nil, fmt.Errorf("hooks.%s must be an array", event)
			}
		}
		merged[event] = append(slices.Clone(own), groups...)
	}
	out := maps.Clone(settings)
	out["hooks"] = merged
	return out, nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func titleFrom(request string) string {
	line, _, _ := strings.Cut(request, "\n")
	if r := []rune(strings.TrimSpace(line)); len(r) > 40 {
		return string(r[:39]) + "…"
	}
	return strings.TrimSpace(line)
}

func newUUID() task.ClaudeID {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80 // RFC 4122 variant
	return task.ClaudeID(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]))
}
