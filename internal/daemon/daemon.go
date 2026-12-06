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

	s := &server{cfg: cfg, store: st}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /tasks", s.handleNewTask)
	mux.HandleFunc("GET /tasks", s.handleList)
	mux.HandleFunc("POST /workspaces", s.handleNewWorkspace)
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
	cfg   Config
	store *store.Store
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
	if request == "" {
		http.Error(w, "empty request", http.StatusBadRequest)
		return
	}
	refs, err := resolveRefs(r.Context(), req.Refs)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = titleFrom(request)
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
	agentID := task.NewAgentID()
	settingsFile := filepath.Join(dir, ".jarvis", "agents", string(agentID)+".json")
	if err := writeJSON(settingsFile, settings); err != nil {
		os.RemoveAll(dir)
		return task.Task{}, err
	}
	claudeID := newUUID()
	cmd := append([]string{"claude"}, s.cfg.ClaudeArgs...)
	for _, r := range refs {
		cmd = append(cmd, "--add-dir", r.Source)
	}
	cmd = append(cmd, "--session-id", string(claudeID), "--settings", settingsFile)
	if p.PromptFile != "" {
		cmd = append(cmd, "--append-system-prompt-file", p.PromptFile)
	}
	cmd = append(cmd, "--", request)
	created, err := rex.New(ctx, title, dir, cmd)
	if err != nil {
		os.RemoveAll(dir)
		return task.Task{}, err
	}
	t := task.Task{
		ID: id, Title: title, Kind: kind, Phase: task.Active, Request: request, Dir: dir, Refs: refs,
		RexSession: created.Session,
		Workspaces: []task.Workspace{{
			ID: task.NewWorkspaceID(), Dir: dir, RexWindow: created.Window,
			Agents: []task.Agent{{ID: agentID, ClaudeID: claudeID, RexBlock: created.Block, Profile: p.Name}},
		}},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.store.Insert(ctx, t); err != nil {
		return task.Task{}, err
	}
	return s.store.Get(ctx, id)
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
