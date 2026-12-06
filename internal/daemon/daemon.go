package daemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/monochromegane/jarvis/internal/daemon/store"
	"github.com/monochromegane/jarvis/internal/ghq"
	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

type Config struct {
	Home       string
	ClaudeArgs []string
}

func SocketPath(home string) string { return filepath.Join(home, "jarvisd.sock") }

type NewTaskRequest struct {
	Request string
	Title   string
	Kind    string
	Refs    []string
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
	t, err := s.newTask(context.WithoutCancel(r.Context()), request, title, kind, refs)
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

func (s *server) newTask(ctx context.Context, request, title string, kind task.Kind, refs []task.Ref) (task.Task, error) {
	now := time.Now()
	id := task.NewID(now)
	dir := filepath.Join(s.cfg.Home, "tasks", string(id))
	settings, err := writeSettings(dir, title)
	if err != nil {
		return task.Task{}, err
	}
	claudeID := newUUID()
	cmd := append([]string{"claude"}, s.cfg.ClaudeArgs...)
	for _, r := range refs {
		cmd = append(cmd, "--add-dir", r.Source)
	}
	// claude's --add-dir is variadic and would take the request as another directory without "--".
	cmd = append(cmd, "--session-id", string(claudeID), "--settings", settings, "--", request)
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
			Agents: []task.Agent{{ID: task.NewAgentID(), ClaudeID: claudeID, RexBlock: created.Block}},
		}},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.store.Insert(ctx, t); err != nil {
		return task.Task{}, err
	}
	return s.store.Get(ctx, id)
}

func writeSettings(dir, title string) (string, error) {
	hookCmd := func(args ...string) []map[string]any {
		cmd := "jarvis hook --title " + shellQuote(title) + " " + strings.Join(args, " ")
		return []map[string]any{{"hooks": []map[string]any{{"type": "command", "command": cmd}}}}
	}
	permission := hookCmd("blocked", "permission")
	permission[0]["matcher"] = "permission_prompt"
	settings := map[string]any{"hooks": map[string]any{
		"UserPromptSubmit": hookCmd("working"),
		"Stop":             hookCmd("blocked", "question"),
		"Notification":     permission,
	}}
	b, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, ".jarvis", "claude-settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	return path, os.WriteFile(path, b, 0o644)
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
