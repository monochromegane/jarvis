package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/monochromegane/jarvis/internal/daemon/store"
	"github.com/monochromegane/jarvis/internal/task"
)

func fakeBin(t *testing.T, scripts map[string]string) {
	t.Helper()
	bin := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
}

func TestNewTaskRejectsBadRefs(t *testing.T) {
	fakeBin(t, map[string]string{"ghq": `[ "$4" = owner/cloned ] && echo /src/owner/cloned; exit 0`})
	for name, refs := range map[string][]string{
		"not owner/repo": {"repo"},
		"too deep":       {"host/owner/repo"},
		"no clone":       {"owner/missing"},
		"duplicate":      {"owner/cloned", "owner/cloned"},
	} {
		t.Run(name, func(t *testing.T) {
			body, _ := json.Marshal(NewTaskRequest{Request: "read it", Kind: "research", Refs: refs})
			w := httptest.NewRecorder()
			(&server{}).handleNewTask(w, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
			if w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusBadRequest, w.Body)
			}
		})
	}
}

func TestPrepareHomeRestrictsExistingHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "jarvis")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := PrepareHome(home); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(home)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o700 {
		t.Errorf("home mode = %o, want 700", got)
	}
}

func TestNewTaskLeavesNoTaskWhenRexFails(t *testing.T) {
	fakeBin(t, map[string]string{"rex": "echo boom >&2; exit 1"})
	home := t.TempDir()
	st, err := store.OpenOrReset(filepath.Join(home, "jarvis.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &server{cfg: Config{Home: home}, store: st}

	body, _ := json.Marshal(NewTaskRequest{Request: "look into it", Kind: "research"})
	w := httptest.NewRecorder()
	s.handleNewTask(w, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusInternalServerError, w.Body)
	}
	ts, err := st.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 0 {
		t.Errorf("tasks = %+v, want none", ts)
	}
}

type worktreeFixture struct {
	server         *server
	task           task.Task
	gitLog, rexLog string
}

const (
	remoteHeadFromSymbolicRef = `[ "$3" = symbolic-ref ] && echo origin/main`
	windowCreated             = `echo '{"window_id":"window:new","block_ids":["block:new"],"revision":2}'`
)

func newWorktreeFixture(t *testing.T, remoteHead, windowNew string) worktreeFixture {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	logs := t.TempDir()
	f := worktreeFixture{gitLog: filepath.Join(logs, "git"), rexLog: filepath.Join(logs, "rex")}
	fakeBin(t, map[string]string{
		"ghq": `[ "$4" = owner/beacon ] && echo /src/owner/beacon; exit 0`,
		"git": `echo "$*" >> ` + f.gitLog + `
[ "$1" = check-ref-format ] && exec ` + realGit + ` "$@"
` + remoteHead + `
[ "$3" = ls-remote ] && printf 'ref: refs/heads/trunk\tHEAD\n0123abcd\tHEAD\n'
exit 0`,
		"rex": `echo "$*" >> ` + f.rexLog + `
case "$1 $2" in
"window new") ` + windowNew + ` ;;
esac`,
	})

	home := t.TempDir()
	st, err := store.OpenOrReset(filepath.Join(home, "jarvis.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	active := task.Task{
		ID: "t-active", Title: "fix it", Kind: task.Dev, Phase: task.Active, Request: "fix it",
		Dir: filepath.Join(home, "tasks", "t-active"), RexSession: "session:s",
		Workspaces: []task.Workspace{{ID: "w-active", Dir: filepath.Join(home, "tasks", "t-active"), RexWindow: "window:first",
			Agents: []task.Agent{{ID: "a-active", ClaudeID: "claude-active", RexBlock: "block:first"}}}},
		CreatedAt: now, UpdatedAt: now,
	}
	done := task.Task{ID: "t-done", Title: "done", Kind: task.Dev, Phase: task.Done, Request: "done",
		Dir: filepath.Join(home, "tasks", "t-done"), RexSession: "session:gone", CreatedAt: now, UpdatedAt: now}
	for _, tk := range []task.Task{active, done} {
		if err := st.Insert(t.Context(), tk); err != nil {
			t.Fatal(err)
		}
	}
	f.server, f.task = &server{cfg: Config{Home: home}, store: st}, active
	return f
}

func (f worktreeFixture) post(req NewWorkspaceRequest) *httptest.ResponseRecorder {
	body, _ := json.Marshal(req)
	w := httptest.NewRecorder()
	f.server.handleNewWorkspace(w, httptest.NewRequest(http.MethodPost, "/workspaces", bytes.NewReader(body)))
	return w
}

func (f worktreeFixture) workspaces(t *testing.T) []task.Workspace {
	t.Helper()
	got, err := f.server.store.Get(t.Context(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got.Workspaces
}

func assertCalls(t *testing.T, log string, want ...string) {
	t.Helper()
	b, _ := os.ReadFile(log)
	got := strings.Split(strings.TrimSpace(string(b)), "\n")
	i := 0
	for _, line := range got {
		if i < len(want) && line == want[i] {
			i++
		}
	}
	if i < len(want) {
		t.Errorf("%s calls missing %q in order\ngot:\n%s", filepath.Base(log), want[i], b)
	}
}

func TestNewWorkspaceRejectsBadInput(t *testing.T) {
	for name, req := range map[string]NewWorkspaceRequest{
		"not owner/repo":  {Task: "t-active", Repo: "beacon", Branch: "fix-it"},
		"empty branch":    {Task: "t-active", Repo: "owner/beacon"},
		"invalid branch":  {Task: "t-active", Repo: "owner/beacon", Branch: "bad..name"},
		"no task context": {Repo: "owner/beacon", Branch: "fix-it"},
		"unknown task":    {Task: "t-missing", Repo: "owner/beacon", Branch: "fix-it"},
		"finished task":   {Task: "t-done", Repo: "owner/beacon", Branch: "fix-it"},
		"no clone":        {Task: "t-active", Repo: "owner/missing", Branch: "fix-it"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWorktreeFixture(t, remoteHeadFromSymbolicRef, windowCreated)
			if w := f.post(req); w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusBadRequest, w.Body)
			}
			if got := f.workspaces(t); len(got) != 1 {
				t.Errorf("workspaces = %+v, want only the task's own", got)
			}
		})
	}
}

func TestNewWorkspaceOpensWorktreeInCallersTask(t *testing.T) {
	f := newWorktreeFixture(t, remoteHeadFromSymbolicRef, windowCreated)
	w := f.post(NewWorkspaceRequest{CallerSession: "session:s", Repo: "owner/beacon", Branch: "fix-it"})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	var got task.Workspace
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.task.Dir, "beacon")
	want := task.Workspace{ID: got.ID, Dir: dir, RexWindow: "window:new",
		Worktree: &task.Worktree{Repo: "owner/beacon", Source: "/src/owner/beacon", Branch: "fix-it"}}
	if !strings.HasPrefix(string(got.ID), "w-") || !reflect.DeepEqual(got, want) {
		t.Errorf("response = %+v, want %+v", got, want)
	}
	if wss := f.workspaces(t); len(wss) != 2 || !reflect.DeepEqual(wss[1], want) {
		t.Errorf("recorded workspaces = %+v, want the task's own and %+v", wss, want)
	}
	assertCalls(t, f.gitLog,
		"-C /src/owner/beacon fetch origin",
		"-C /src/owner/beacon worktree add --no-track -b fix-it "+dir+" origin/main")
	assertCalls(t, f.rexLog, "window new -s session:s beacon --cwd "+dir+" --focus=false --json")

	for _, repo := range []string{"owner/beacon", "other/beacon"} {
		if w := f.post(NewWorkspaceRequest{Task: "t-active", Repo: repo, Branch: "fix-more"}); w.Code != http.StatusConflict {
			t.Errorf("second worktree named beacon (%s): status = %d, want %d (%s)", repo, w.Code, http.StatusConflict, w.Body)
		}
	}
	if wss := f.workspaces(t); len(wss) != 2 {
		t.Errorf("after a rejected second worktree, workspaces = %+v", wss)
	}
}

func TestNewWorkspaceBranchesFromRemoteHeadWhenOriginHEADIsUnset(t *testing.T) {
	f := newWorktreeFixture(t, `[ "$3" = symbolic-ref ] && exit 1`, windowCreated)
	if w := f.post(NewWorkspaceRequest{Task: "t-active", Repo: "owner/beacon", Branch: "fix-it"}); w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	assertCalls(t, f.gitLog, "-C /src/owner/beacon worktree add --no-track -b fix-it "+filepath.Join(f.task.Dir, "beacon")+" origin/trunk")
}

func TestNewWorkspaceRemovesWorktreeWhenRexFails(t *testing.T) {
	f := newWorktreeFixture(t, remoteHeadFromSymbolicRef, `echo boom >&2; exit 1`)
	w := f.post(NewWorkspaceRequest{Task: "t-active", Repo: "owner/beacon", Branch: "fix-it"})
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusInternalServerError, w.Body)
	}
	dir := filepath.Join(f.task.Dir, "beacon")
	assertCalls(t, f.gitLog,
		"-C /src/owner/beacon worktree add --no-track -b fix-it "+dir+" origin/main",
		"-C /src/owner/beacon worktree remove --force "+dir,
		"-C /src/owner/beacon branch -D fix-it")
	if wss := f.workspaces(t); len(wss) != 1 {
		t.Errorf("workspaces = %+v, want only the task's own", wss)
	}
}
