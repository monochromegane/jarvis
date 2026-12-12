package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/monochromegane/jarvis/internal/daemon/store"
	"github.com/monochromegane/jarvis/internal/github"
	"github.com/monochromegane/jarvis/internal/profile"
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

func newTaskServer(t *testing.T, claudeArgs ...string) *server {
	t.Helper()
	home := t.TempDir()
	if err := profile.Install(ProfilesDir(home)); err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenOrReset(filepath.Join(home, "jarvis.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &server{cfg: Config{Home: home, ClaudeArgs: claudeArgs}, store: st}
}

func (s *server) postTask(req NewTaskRequest) *httptest.ResponseRecorder {
	body, _ := json.Marshal(req)
	w := httptest.NewRecorder()
	s.handleNewTask(w, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
	return w
}

func assertNoTask(t *testing.T, s *server) {
	t.Helper()
	ts, err := s.store.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 0 {
		t.Errorf("tasks = %+v, want none", ts)
	}
	if dirs, _ := os.ReadDir(filepath.Join(s.cfg.Home, "tasks")); len(dirs) != 0 {
		t.Errorf("task dirs = %v, want none", dirs)
	}
}

func TestNewTaskRejectsBadRefs(t *testing.T) {
	fakeBin(t, map[string]string{"ghq": `[ "$4" = github.com/owner/cloned ] && echo /src/owner/cloned; exit 0`})
	for name, refs := range map[string][]string{
		"not owner/repo": {"repo"},
		"too deep":       {"host/owner/repo"},
		"no clone":       {"owner/missing"},
		"duplicate":      {"owner/cloned", "owner/cloned"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTaskServer(t)
			w := s.postTask(NewTaskRequest{Request: "read it", Kind: "research", Refs: refs, Profile: "main"})
			if w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusBadRequest, w.Body)
			}
			assertNoTask(t, s)
		})
	}
}

const rexNewCreated = `echo '{"session_id":"session:s","initial_windows":[{"window_id":"window:w","block_ids":["block:b"]}]}'`

func TestNewTaskLaunchesClaudeWithProfile(t *testing.T) {
	argv := filepath.Join(t.TempDir(), "argv")
	fakeBin(t, map[string]string{
		"ghq": `[ "$4" = github.com/owner/cloned ] && echo /src/owner/cloned; exit 0`,
		"rex": `printf '%s\n' "$@" > ` + argv + `
` + rexNewCreated,
	})
	s := newTaskServer(t, "--permission-mode", "auto")
	w := s.postTask(NewTaskRequest{Request: "look into it", Title: "Bob's task", Kind: "dev", Refs: []string{"owner/cloned"}, Profile: "main"})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	var got task.Task
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	recorded, err := s.store.Get(t.Context(), got.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(recorded.Workspaces) != 1 || len(recorded.Workspaces[0].Agents) != 1 {
		t.Fatalf("recorded = %+v, want one workspace with one agent", recorded)
	}
	agent := recorded.Workspaces[0].Agents[0]
	if agent.Profile != "main" {
		t.Errorf("agent profile = %q, want main", agent.Profile)
	}

	settingsFile := filepath.Join(recorded.Dir, ".jarvis", "agents", string(agent.ID)+".json")
	b, _ := os.ReadFile(argv)
	gotArgv := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	wantArgv := []string{"new", "Bob's task", "--window", "Bob's task", "--cwd", recorded.Dir, "--json", "--",
		"claude", "--permission-mode", "auto", "--add-dir", "/src/owner/cloned",
		"--session-id", string(agent.ClaudeID), "--settings", settingsFile,
		"--append-system-prompt-file", filepath.Join(recorded.Dir, ".jarvis", "agents", string(agent.ID)+".md"),
		"--", "look into it"}
	if !reflect.DeepEqual(gotArgv, wantArgv) {
		t.Errorf("rex argv = %q\nwant %q", gotArgv, wantArgv)
	}

	raw, err := os.ReadFile(settingsFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s:\n%s", settingsFile, raw)
	var settings struct {
		Permissions any
		Hooks       map[string][]struct {
			Matcher string
			Hooks   []struct{ Type, Command string }
		}
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	mainProfile, err := profile.Load(ProfilesDir(s.cfg.Home), "main")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(settings.Permissions, mainProfile.Settings["permissions"]) {
		t.Errorf("permissions = %v, want the main profile's %v", settings.Permissions, mainProfile.Settings["permissions"])
	}
	for event, want := range map[string]string{
		"UserPromptSubmit": `jarvis hook --title 'Bob'\''s task' working`,
		"Stop":             `jarvis hook --title 'Bob'\''s task' blocked question`,
		"Notification":     `jarvis hook --title 'Bob'\''s task' blocked permission`,
	} {
		gs := settings.Hooks[event]
		if len(gs) != 1 || len(gs[0].Hooks) != 1 || gs[0].Hooks[0].Type != "command" || gs[0].Hooks[0].Command != want {
			t.Errorf("hooks.%s = %+v, want one command %q", event, gs, want)
		}
	}
	if m := settings.Hooks["Notification"][0].Matcher; m != "permission_prompt" {
		t.Errorf("Notification matcher = %q, want permission_prompt", m)
	}
}

func TestNewTaskWithNoRequestLaunchesIdleClaude(t *testing.T) {
	argv := filepath.Join(t.TempDir(), "argv")
	fakeBin(t, map[string]string{"rex": `printf '%s\n' "$@" > ` + argv + `
` + rexNewCreated})
	s := newTaskServer(t)
	w := s.postTask(NewTaskRequest{Request: " \n ", Title: "Talk first", Kind: "dev", Profile: "main"})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	b, _ := os.ReadFile(argv)
	gotArgv := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if n := slices.Index(gotArgv, "--"); n < 0 || slices.Contains(gotArgv[n+1:], "--") {
		t.Errorf("rex argv = %q, want claude after rex's -- with no prompt after a second --", gotArgv)
	}
	ts, err := s.store.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 1 || ts[0].Title != "Talk first" || ts[0].Request != "" {
		t.Errorf("tasks = %+v, want one titled Talk first with no request", ts)
	}
}

func TestNewTaskWithNoRequestNeedsTitle(t *testing.T) {
	rexLog := filepath.Join(t.TempDir(), "rex")
	fakeBin(t, map[string]string{"rex": `echo "$*" >> ` + rexLog + `
` + rexNewCreated})
	s := newTaskServer(t)
	w := s.postTask(NewTaskRequest{Request: " ", Kind: "research", Profile: "main"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusBadRequest, w.Body)
	}
	assertNoTask(t, s)
	if _, err := os.Stat(rexLog); err == nil {
		t.Errorf("rex was called")
	}
}

func TestNewTaskRejectsBadProfiles(t *testing.T) {
	rexLog := filepath.Join(t.TempDir(), "rex")
	fakeBin(t, map[string]string{"rex": `echo "$*" >> ` + rexLog + `
` + rexNewCreated})
	for name, settings := range map[string]string{
		"":                 "",
		"missing":          "",
		"../profiles/main": "",
		"array":            `[]`,
		"badhooks":         `{"hooks": ["not", "an", "object"]}`,
		"badevent":         `{"hooks": {"Stop": {"not": "an array"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newTaskServer(t)
			if settings != "" {
				dir := filepath.Join(ProfilesDir(s.cfg.Home), name)
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(settings), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			w := s.postTask(NewTaskRequest{Request: "look into it", Kind: "research", Profile: name})
			if w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusBadRequest, w.Body)
			}
			assertNoTask(t, s)
			if _, err := os.Stat(rexLog); err == nil {
				t.Errorf("rex was called")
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
	s := newTaskServer(t)
	w := s.postTask(NewTaskRequest{Request: "look into it", Kind: "research", Profile: "main"})
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusInternalServerError, w.Body)
	}
	assertNoTask(t, s)
}

func TestNewTaskLeavesNoSessionWhenRecordingFails(t *testing.T) {
	rexLog := filepath.Join(t.TempDir(), "rex")
	fakeBin(t, map[string]string{"rex": `echo "$*" >> ` + rexLog + `
[ "$1" = new ] && ` + rexNewCreated + `
exit 0`})
	s := newTaskServer(t)
	s.store.Close()
	w := s.postTask(NewTaskRequest{Request: "look into it", Kind: "research", Profile: "main"})
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusInternalServerError, w.Body)
	}
	b, _ := os.ReadFile(rexLog)
	if calls := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n"); !slices.Contains(calls, "kill session:s") {
		t.Errorf("rex calls = %q, want kill session:s", calls)
	}
	if dirs, _ := os.ReadDir(filepath.Join(s.cfg.Home, "tasks")); len(dirs) != 0 {
		t.Errorf("task dirs = %v, want none", dirs)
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
		"ghq": `[ "$4" = github.com/owner/beacon ] && echo /src/owner/beacon; exit 0`,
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
		"bad pr":          {Task: "t-active", PR: "owner/beacon"},
		"pr and worktree": {Task: "t-active", PR: "owner/beacon#12", Repo: "owner/beacon", Branch: "fix-it"},
		"pr in done task": {Task: "t-done", PR: "owner/beacon#12"},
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
	dir := filepath.Join(f.task.Dir, "beacon-fix-it")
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
	assertCalls(t, f.rexLog, "window new -s session:s beacon:fix-it --cwd "+dir+" --focus=false --json")

	if w := f.post(NewWorkspaceRequest{Task: "t-active", Repo: "owner/beacon", Branch: "fix/more"}); w.Code != http.StatusOK {
		t.Errorf("second worktree of owner/beacon: status = %d, want %d (%s)", w.Code, http.StatusOK, w.Body)
	}
	assertCalls(t, f.gitLog, "-C /src/owner/beacon worktree add --no-track -b fix/more "+filepath.Join(f.task.Dir, "beacon-fix-more")+" origin/main")
	for _, req := range []NewWorkspaceRequest{
		{Task: "t-active", Repo: "other/beacon", Branch: "fix-it"},
		{Task: "t-active", Repo: "owner/beacon", Branch: "fix-more"},
	} {
		if w := f.post(req); w.Code != http.StatusConflict {
			t.Errorf("worktree in a taken directory (%s %s): status = %d, want %d (%s)", req.Repo, req.Branch, w.Code, http.StatusConflict, w.Body)
		}
	}
	if wss := f.workspaces(t); len(wss) != 3 {
		t.Errorf("after rejected worktrees, workspaces = %+v", wss)
	}
}

func TestNewWorkspaceFollowsPullRequestInTaskDirWithNoWindowYet(t *testing.T) {
	f := newWorktreeFixture(t, remoteHeadFromSymbolicRef, windowCreated)
	w := f.post(NewWorkspaceRequest{CallerSession: "session:s", PR: "owner/beacon#12"})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	var got task.Workspace
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	want := task.Workspace{ID: got.ID, Dir: f.task.Dir, PR: &task.PR{Repo: "owner/beacon", Number: 12}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("response = %+v, want %+v", got, want)
	}
	if wss := f.workspaces(t); len(wss) != 2 || !reflect.DeepEqual(wss[1], want) {
		t.Errorf("recorded workspaces = %+v, want the task's own and %+v", wss, want)
	}
	if b, _ := os.ReadFile(f.gitLog); len(b) > 0 {
		t.Errorf("git calls for a pull request workspace:\n%s", b)
	}

	if w := f.post(NewWorkspaceRequest{Task: "t-active", PR: "owner/beacon#12"}); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), string(got.ID)) {
		t.Errorf("same pull request again: status = %d, body %q; want %d naming %s", w.Code, w.Body, http.StatusConflict, got.ID)
	}
	if w := f.post(NewWorkspaceRequest{Task: "t-active", PR: "owner/beacon#13"}); w.Code != http.StatusOK {
		t.Errorf("another pull request of the same repository: status = %d (%s)", w.Code, w.Body)
	}
	if err := f.server.store.SetSeen(t.Context(), got.ID, github.Snapshot{State: github.Closed}, true); err != nil {
		t.Fatal(err)
	}
	if w := f.post(NewWorkspaceRequest{Task: "t-active", PR: "owner/beacon#12"}); w.Code != http.StatusOK {
		t.Errorf("same pull request after its workspace is done: status = %d (%s)", w.Code, w.Body)
	}
	if _, err := os.Stat(f.rexLog); err == nil {
		t.Errorf("rex calls for pull request workspaces:\n%s", readFile(t, f.rexLog))
	}
}

func TestNewWorkspaceBranchesFromRemoteHeadWhenOriginHEADIsUnset(t *testing.T) {
	f := newWorktreeFixture(t, `[ "$3" = symbolic-ref ] && exit 1`, windowCreated)
	if w := f.post(NewWorkspaceRequest{Task: "t-active", Repo: "owner/beacon", Branch: "fix-it"}); w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	assertCalls(t, f.gitLog, "-C /src/owner/beacon worktree add --no-track -b fix-it "+filepath.Join(f.task.Dir, "beacon-fix-it")+" origin/trunk")
}

func TestNewWorkspaceRemovesWorktreeWhenRexFails(t *testing.T) {
	f := newWorktreeFixture(t, remoteHeadFromSymbolicRef, `echo boom >&2; exit 1`)
	w := f.post(NewWorkspaceRequest{Task: "t-active", Repo: "owner/beacon", Branch: "fix-it"})
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusInternalServerError, w.Body)
	}
	dir := filepath.Join(f.task.Dir, "beacon-fix-it")
	assertCalls(t, f.gitLog,
		"-C /src/owner/beacon worktree add --no-track -b fix-it "+dir+" origin/main",
		"-C /src/owner/beacon worktree remove --force "+dir,
		"-C /src/owner/beacon branch -D fix-it")
	if wss := f.workspaces(t); len(wss) != 1 {
		t.Errorf("workspaces = %+v, want only the task's own", wss)
	}
}

type agentFixture struct {
	server       *server
	task         task.Task
	argv, rexLog string
}

const blockSplit = `echo '{"anchor_id":"block:main","block_ids":["block:new"],"split_ids":["split:1"],"revision":4}'`

func newAgentFixture(t *testing.T, split string) agentFixture {
	t.Helper()
	logs := t.TempDir()
	f := agentFixture{argv: filepath.Join(logs, "argv"), rexLog: filepath.Join(logs, "rex")}
	fakeBin(t, map[string]string{"rex": `printf '%s\n' "$@" > ` + f.argv + `
echo "$*" >> ` + f.rexLog + `
[ "$1" = split ] && ` + split})
	f.server = newTaskServer(t, "--permission-mode", "auto")
	home := f.server.cfg.Home
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	dir := filepath.Join(home, "tasks", "t-active")
	f.task = task.Task{
		ID: "t-active", Title: "fix it", Kind: task.Dev, Phase: task.Active, Request: "fix it", Dir: dir,
		Refs: []task.Ref{{Repo: "owner/docs", Source: "/src/owner/docs"}}, RexSession: "session:s",
		Workspaces: []task.Workspace{
			{ID: "w-main", Dir: dir, RexWindow: "window:main",
				Agents: []task.Agent{{ID: "a-main", ClaudeID: "claude-main", RexBlock: "block:main", Profile: "main"}}},
			{ID: "w-beacon", Dir: filepath.Join(dir, "beacon"), RexWindow: "window:beacon",
				Worktree: &task.Worktree{Repo: "owner/beacon", Source: "/src/owner/beacon", Branch: "fix-it"}},
		},
		CreatedAt: now, UpdatedAt: now,
	}
	done := task.Task{ID: "t-done", Title: "done", Kind: task.Dev, Phase: task.Done, Request: "done",
		Dir: filepath.Join(home, "tasks", "t-done"), RexSession: "session:gone",
		Workspaces: []task.Workspace{{ID: "w-done", Dir: filepath.Join(home, "tasks", "t-done"), RexWindow: "window:gone",
			Agents: []task.Agent{{ID: "a-done", ClaudeID: "claude-done", RexBlock: "block:done", Profile: "main"}}}},
		CreatedAt: now, UpdatedAt: now}
	for _, tk := range []task.Task{f.task, done} {
		if err := f.server.store.Insert(t.Context(), tk); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f agentFixture) post(req NewAgentRequest) *httptest.ResponseRecorder {
	body, _ := json.Marshal(req)
	w := httptest.NewRecorder()
	f.server.handleNewAgent(w, httptest.NewRequest(http.MethodPost, "/agents", bytes.NewReader(body)))
	return w
}

func (f agentFixture) started(t *testing.T, req NewAgentRequest) (task.Agent, []string) {
	t.Helper()
	w := f.post(req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	var got task.Agent
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(f.argv)
	return got, strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func (f agentFixture) settingsFile(a task.Agent) string {
	return filepath.Join(f.task.Dir, ".jarvis", "agents", string(a.ID)+".json")
}

func (f agentFixture) promptFile(a task.Agent) string {
	return filepath.Join(f.task.Dir, ".jarvis", "agents", string(a.ID)+".md")
}

func (f agentFixture) assertLedger(t *testing.T, want []task.Task) {
	t.Helper()
	got, err := f.server.store.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ledger = %+v\nwant %+v", got, want)
	}
}

func TestNewAgentForksCallerIntoNamedWorkspace(t *testing.T) {
	f := newAgentFixture(t, blockSplit)
	got, argv := f.started(t, NewAgentRequest{Workspace: "w-beacon", CallerBlock: "block:main", Fork: true, Profile: "shepherd", Prompt: " shepherd the fix "})

	want := task.Agent{ID: got.ID, ClaudeID: got.ClaudeID, RexBlock: "block:new", Profile: "shepherd", ForkedFrom: "claude-main"}
	if !strings.HasPrefix(string(got.ID), "a-") || got.ClaudeID == "" || got.ClaudeID == "claude-main" || got != want {
		t.Errorf("response = %+v, want %+v with a new claude ID", got, want)
	}
	beacon := f.task.Workspaces[1]
	wantArgv := []string{"split", "-s", "session:s", "-w", "window:beacon", "--cwd", beacon.Dir, "--focus=false", "--json", "--",
		"claude", "--permission-mode", "auto", "--add-dir", "/src/owner/docs",
		"--resume", "claude-main", "--fork-session",
		"--session-id", string(got.ClaudeID), "--settings", f.settingsFile(got),
		"--append-system-prompt-file", f.promptFile(got),
		"--", "shepherd the fix"}
	if !reflect.DeepEqual(argv, wantArgv) {
		t.Errorf("rex argv = %q\nwant %q", argv, wantArgv)
	}
	recorded, err := f.server.store.Get(t.Context(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if as := recorded.Workspaces[1].Agents; len(as) != 1 || as[0] != want {
		t.Errorf("w-beacon agents = %+v, want [%+v]", as, want)
	}
	if as := recorded.Workspaces[0].Agents; len(as) != 1 {
		t.Errorf("w-main agents = %+v, want only the caller", as)
	}
	raw, err := os.ReadFile(f.settingsFile(got))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `jarvis hook --title 'fix it' blocked question`) {
		t.Errorf("settings lack the task's jarvis hooks:\n%s", raw)
	}
}

func TestNewAgentDefaultsToCallersWorkspace(t *testing.T) {
	f := newAgentFixture(t, blockSplit)
	got, argv := f.started(t, NewAgentRequest{CallerBlock: "block:main", Profile: "main", Prompt: "  "})

	wantArgv := []string{"split", "-s", "session:s", "-w", "window:main", "--cwd", f.task.Dir, "--focus=false", "--json", "--",
		"claude", "--permission-mode", "auto", "--add-dir", "/src/owner/docs",
		"--session-id", string(got.ClaudeID), "--settings", f.settingsFile(got),
		"--append-system-prompt-file", f.promptFile(got)}
	if !reflect.DeepEqual(argv, wantArgv) {
		t.Errorf("rex argv = %q\nwant %q", argv, wantArgv)
	}
	recorded, err := f.server.store.Get(t.Context(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if as := recorded.Workspaces[0].Agents; len(as) != 2 || as[1] != got || got.ForkedFrom != "" {
		t.Errorf("w-main agents = %+v, want the caller and an unforked %+v", as, got)
	}
}

func TestFirstAgentOpensWindowOfWorkspaceWithNone(t *testing.T) {
	f := newAgentFixture(t, blockSplit)
	pr := task.Workspace{ID: "w-pr", Dir: f.task.Dir, PR: &task.PR{Repo: "owner/beacon", Number: 12}}
	if err := f.server.store.InsertWorkspace(t.Context(), f.task.ID, pr); err != nil {
		t.Fatal(err)
	}
	fakeBin(t, map[string]string{"rex": `printf '%s\n' "$@" > ` + f.argv + `
echo "$*" >> ` + f.rexLog + `
case "$1 $2" in
"window new") ` + windowCreated + ` ;;
split*) ` + blockSplit + ` ;;
esac`})

	reviewer, argv := f.started(t, NewAgentRequest{Workspace: "w-pr", Profile: "reviewer", Prompt: "/pr-explain 12"})
	wantArgv := []string{"window", "new", "-s", "session:s", "beacon#12", "--cwd", f.task.Dir, "--focus=false", "--json", "--",
		"claude", "--permission-mode", "auto", "--add-dir", "/src/owner/docs",
		"--session-id", string(reviewer.ClaudeID), "--settings", f.settingsFile(reviewer),
		"--append-system-prompt-file", f.promptFile(reviewer),
		"--", "/pr-explain 12"}
	if !reflect.DeepEqual(argv, wantArgv) {
		t.Errorf("rex argv = %q\nwant %q", argv, wantArgv)
	}
	if reviewer.RexBlock != "block:new" {
		t.Errorf("agent block = %q, want the new window's block:new", reviewer.RexBlock)
	}

	second, argv := f.started(t, NewAgentRequest{Workspace: "w-pr", Profile: "reviewer"})
	if want := []string{"split", "-s", "session:s", "-w", "window:new"}; !reflect.DeepEqual(argv[:len(want)], want) {
		t.Errorf("second agent: rex argv = %q, want a split of window:new", argv)
	}
	if n := strings.Count(readFile(t, f.rexLog), "window new"); n != 1 {
		t.Errorf("windows opened = %d, want 1", n)
	}
	got, err := f.server.store.Get(t.Context(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	pr.RexWindow, pr.Agents = "window:new", []task.Agent{reviewer, second}
	if !reflect.DeepEqual(got.Workspaces[2], pr) {
		t.Errorf("recorded w-pr = %+v\nwant %+v", got.Workspaces[2], pr)
	}
}

func TestAgentSystemPromptIsProfilePromptThenUserInstructionsReadAtLaunch(t *testing.T) {
	f := newAgentFixture(t, blockSplit)
	home := f.server.cfg.Home
	profilePrompt := strings.TrimSpace(readFile(t, filepath.Join(home, "profiles", "main", "prompt.md")))

	plain, _ := f.started(t, NewAgentRequest{Workspace: "w-main", Profile: "main"})
	if got := readFile(t, f.promptFile(plain)); got != profilePrompt+"\n" {
		t.Errorf("with no instructions, system prompt = %q, want the profile's prompt", got)
	}

	if err := os.MkdirAll(filepath.Join(home, "instructions"), 0o755); err != nil {
		t.Fatal(err)
	}
	instructions := "make is at /opt/tools/bin/make\n"
	if err := os.WriteFile(filepath.Join(home, "instructions", "main.md"), []byte(instructions), 0o644); err != nil {
		t.Fatal(err)
	}
	instructed, _ := f.started(t, NewAgentRequest{Workspace: "w-main", Profile: "main"})
	if got, want := readFile(t, f.promptFile(instructed)), profilePrompt+"\n\n"+instructions; got != want {
		t.Errorf("system prompt = %q\nwant %q", got, want)
	}

	bare := filepath.Join(ProfilesDir(home), "bare")
	if err := os.Mkdir(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bare, "settings.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	unprompted, argv := f.started(t, NewAgentRequest{Workspace: "w-main", Profile: "bare"})
	if slices.Contains(argv, "--append-system-prompt-file") {
		t.Errorf("rex argv = %q, want no system prompt for a profile with no prompt or instructions", argv)
	}
	if _, err := os.Stat(f.promptFile(unprompted)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("system prompt file of a profile with no prompt or instructions: %v, want none", err)
	}
	if err := os.WriteFile(filepath.Join(home, "instructions", "bare.md"), []byte("use gh with --hostname"), 0o644); err != nil {
		t.Fatal(err)
	}
	instructedBare, argv := f.started(t, NewAgentRequest{Workspace: "w-main", Profile: "bare"})
	if !slices.Contains(argv, f.promptFile(instructedBare)) || readFile(t, f.promptFile(instructedBare)) != "use gh with --hostname\n" {
		t.Errorf("rex argv = %q, want a system prompt of only the instructions", argv)
	}
}

func TestNewAgentRejectsBadInput(t *testing.T) {
	for name, req := range map[string]NewAgentRequest{
		"unknown workspace":      {Workspace: "w-missing", CallerBlock: "block:main", Profile: "main"},
		"workspace of done task": {Workspace: "w-done", CallerBlock: "block:main", Profile: "main"},
		"fork without caller":    {Workspace: "w-beacon", Fork: true, Profile: "shepherd"},
		"caller of done task":    {Workspace: "w-beacon", CallerBlock: "block:done", Fork: true, Profile: "shepherd"},
		"no workspace or caller": {Profile: "main"},
		"unknown caller":         {CallerBlock: "block:other", Profile: "main"},
		"bad profile":            {Workspace: "w-beacon", CallerBlock: "block:main", Profile: "missing"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAgentFixture(t, blockSplit)
			before, err := f.server.store.List(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if w := f.post(req); w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusBadRequest, w.Body)
			}
			f.assertLedger(t, before)
			if _, err := os.Stat(f.rexLog); err == nil {
				t.Errorf("rex was called")
			}
		})
	}
}

func TestNewAgentLeavesNothingWhenRexFails(t *testing.T) {
	f := newAgentFixture(t, "echo boom >&2; exit 1")
	before, err := f.server.store.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	w := f.post(NewAgentRequest{Workspace: "w-beacon", CallerBlock: "block:main", Fork: true, Profile: "shepherd", Prompt: "shepherd it"})
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusInternalServerError, w.Body)
	}
	f.assertLedger(t, before)
	if files, _ := os.ReadDir(filepath.Join(f.task.Dir, ".jarvis", "agents")); len(files) != 0 {
		t.Errorf("settings files = %v, want none", files)
	}
}

type sendFixture struct {
	server        *server
	rexLog, stdin string
}

func claudeStatus(state, extra string) string {
	return `{"records":[{"state":"` + state + `"` + extra + `,"app":"claude-code","effective_app":"claude-code","updated_at":"2026-12-06T09:00:00Z","owner":{"pid":1}},` +
		`{"id":"jarvis","state":"working","app":"jarvis","updated_at":"2026-12-06T09:00:00Z"}]}`
}

const claudeNotStarted = `{"records":[{"id":"jarvis","state":"working","app":"jarvis","updated_at":"2026-12-06T09:00:00Z"}]}`

func newSendFixture(t *testing.T, statusPerCallLastRepeats ...string) sendFixture {
	t.Helper()
	realCat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	server := newAgentFixture(t, blockSplit).server
	server.claudePoll, server.claudeWait = time.Millisecond, 5*time.Second
	dir := t.TempDir()
	for i, st := range statusPerCallLastRepeats {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("status.%d", i+1)), []byte(st), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f := sendFixture{server: server, rexLog: filepath.Join(dir, "rex"), stdin: filepath.Join(dir, "stdin")}
	fakeBin(t, map[string]string{"rex": `echo "$*" >> ` + f.rexLog + `
case "$1 $2" in
"block call")
	n=0
	[ -f ` + dir + `/count ] && read n < ` + dir + `/count
	n=$((n + 1))
	echo $n > ` + dir + `/count
	[ $n -gt ` + strconv.Itoa(len(statusPerCallLastRepeats)) + ` ] && n=` + strconv.Itoa(len(statusPerCallLastRepeats)) + `
	exec ` + realCat + ` ` + dir + `/status.$n ;;
"block send") exec ` + realCat + ` > ` + f.stdin + ` ;;
esac`})
	return f
}

func (f sendFixture) post(req SendRequest) *httptest.ResponseRecorder {
	body, _ := json.Marshal(req)
	w := httptest.NewRecorder()
	f.server.handleSend(w, httptest.NewRequest(http.MethodPost, "/messages", bytes.NewReader(body)))
	return w
}

func (f sendFixture) assertRexCalls(t *testing.T, want ...string) {
	t.Helper()
	b, _ := os.ReadFile(f.rexLog)
	if got := strings.Split(strings.TrimSpace(string(b)), "\n"); !reflect.DeepEqual(got, want) {
		t.Errorf("rex calls = %q\nwant %q", got, want)
	}
}

const (
	statusCall = "block call -s session:s -b block:main program_status {}"
	sendCall   = "block send -s session:s -b block:main"
	enterCall  = "block send-key -s session:s -b block:main enter"
)

func TestSendWaitsForClaudeToStart(t *testing.T) {
	f := newSendFixture(t, claudeNotStarted, claudeNotStarted, claudeStatus("idle", ""))
	w := f.post(SendRequest{Agent: "a-main", Message: "  -n rebase onto main\nthen rerun CI \n"})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	f.assertRexCalls(t, statusCall, statusCall, statusCall, sendCall, enterCall)
	if got, _ := os.ReadFile(f.stdin); string(got) != "-n rebase onto main\nthen rerun CI" {
		t.Errorf("sent %q, want the trimmed message", got)
	}
}

func TestSendQueuesBehindWorkingClaude(t *testing.T) {
	f := newSendFixture(t, claudeStatus("working", ""))
	if w := f.post(SendRequest{Agent: "a-main", Message: "also fix the docs"}); w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	f.assertRexCalls(t, statusCall, sendCall, enterCall)
	if got, _ := os.ReadFile(f.stdin); string(got) != "also fix the docs" {
		t.Errorf("sent %q", got)
	}
}

func TestSendRefusesClaudeAtPermissionPrompt(t *testing.T) {
	f := newSendFixture(t, claudeStatus("blocked", `,"kind":"permission","msg":"approve Bash: make test"`))
	w := f.post(SendRequest{Agent: "a-main", Message: "also fix the docs"})
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "permission prompt (approve Bash: make test)") {
		t.Errorf("status = %d (%s), want %d naming the prompt", w.Code, w.Body, http.StatusConflict)
	}
	f.assertRexCalls(t, statusCall)
}

func TestSendGivesUpWhenClaudeNeverStarts(t *testing.T) {
	f := newSendFixture(t, claudeNotStarted)
	f.server.claudeWait = 20 * time.Millisecond
	if w := f.post(SendRequest{Agent: "a-main", Message: "also fix the docs"}); w.Code != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusGatewayTimeout, w.Body)
	}
	if b, _ := os.ReadFile(f.rexLog); strings.Contains(string(b), "block send") {
		t.Errorf("rex sent the message:\n%s", b)
	}
}

func TestSendRejectsBadInput(t *testing.T) {
	for name, req := range map[string]SendRequest{
		"unknown agent":      {Agent: "a-missing", Message: "hi"},
		"agent of done task": {Agent: "a-done", Message: "hi"},
		"empty message":      {Agent: "a-main", Message: " \n "},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSendFixture(t, claudeStatus("idle", ""))
			if w := f.post(req); w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusBadRequest, w.Body)
			}
			if _, err := os.Stat(f.rexLog); err == nil {
				t.Errorf("rex was called")
			}
		})
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
