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
	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

type Config struct {
	Home       string
	JarvisBin  string
	ClaudeArgs []string
}

func SocketPath(home string) string { return filepath.Join(home, "jarvisd.sock") }

type AskRequest struct {
	Request string
	Title   string
	Kind    string
	Repos   []string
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
	mux.HandleFunc("POST /tasks", s.handleAsk)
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

func (s *server) handleAsk(w http.ResponseWriter, r *http.Request) {
	var req AskRequest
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
	repos, err := repoMounts(req.Repos)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = titleFrom(request)
	}
	t, err := s.ask(context.WithoutCancel(r.Context()), request, title, kind, repos)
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

func repoMounts(paths []string) ([]task.RepoMount, error) {
	var repos []task.RepoMount
	seen := map[string]bool{}
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("repo %q is not an absolute path", p)
		}
		fi, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("repo %s is not a directory", p)
		}
		name := filepath.Base(p)
		if seen[name] {
			return nil, fmt.Errorf("two repos are named %q", name)
		}
		seen[name] = true
		repos = append(repos, task.RepoMount{Name: name, Source: filepath.Clean(p), Mode: task.ReadOnly})
	}
	return repos, nil
}

func (s *server) ask(ctx context.Context, request, title string, kind task.Kind, repos []task.RepoMount) (task.Task, error) {
	now := time.Now()
	id := task.NewID(now)
	t := task.Task{
		ID: id, Title: title, Kind: kind, Phase: task.Queued, Request: request, Repos: repos,
		Dir: filepath.Join(s.cfg.Home, "tasks", string(id)), CreatedAt: now, UpdatedAt: now,
	}
	if err := s.store.Insert(ctx, t); err != nil {
		return task.Task{}, err
	}
	settings, err := writeSettings(t.Dir, s.cfg.JarvisBin, title)
	if err != nil {
		return task.Task{}, err
	}
	claudeID := newUUID()
	cmd := append([]string{"claude"}, s.cfg.ClaudeArgs...)
	for _, m := range repos {
		cmd = append(cmd, "--add-dir", m.Source)
	}
	// claude's --add-dir is variadic and would take the request as another directory without "--".
	cmd = append(cmd, "--session-id", string(claudeID), "--settings", settings, "--", request)
	created, err := rex.New(ctx, title, t.Dir, cmd)
	if err != nil {
		return task.Task{}, err
	}
	ref := task.SessionRef{RexSession: created.Session, RexWindow: created.Window, RexBlock: created.Block, ClaudeID: claudeID}
	if err := s.store.Activate(ctx, id, ref, time.Now()); err != nil {
		return task.Task{}, err
	}
	return s.store.Get(ctx, id)
}

func writeSettings(dir, jarvisBin, title string) (string, error) {
	hookCmd := func(args ...string) []map[string]any {
		cmd := shellQuote(jarvisBin) + " hook --title " + shellQuote(title) + " " + strings.Join(args, " ")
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
