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
	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

type cleanFixture struct {
	server         *server
	source, rexLog string
}

func newCleanFixture(t *testing.T) cleanFixture {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "jarvis", "GIT_AUTHOR_EMAIL": "jarvis@example.com",
		"GIT_COMMITTER_NAME": "jarvis", "GIT_COMMITTER_EMAIL": "jarvis@example.com",
	} {
		t.Setenv(k, v)
	}
	repos := t.TempDir()
	f := cleanFixture{source: filepath.Join(repos, "beacon"), rexLog: filepath.Join(t.TempDir(), "rex")}
	fakeBin(t, map[string]string{
		"git": `exec ` + realGit + ` "$@"`,
		"rex": `echo "$*" >> ` + f.rexLog + `
[ "$1" = ls ] && echo '{"sessions":[{"session_id":"session:live","label":"fix it"}]}'
exit 0`,
	})
	seed := filepath.Join(repos, "seed")
	gitRun(t, repos, "init", "-q", "-b", "main", seed)
	commitFile(t, seed, "README", "beacon")
	gitRun(t, repos, "clone", "-q", "--bare", seed, filepath.Join(repos, "origin.git"))
	gitRun(t, repos, "clone", "-q", filepath.Join(repos, "origin.git"), f.source)

	home := t.TempDir()
	if err := PrepareHome(home); err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenOrReset(filepath.Join(home, "jarvis.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.server = &server{cfg: Config{Home: home}, store: st}
	return f
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func commitFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", name)
	gitRun(t, dir, "commit", "-q", "-m", "add "+name)
}

type worktreeState int

const (
	pushed worktreeState = iota
	unpushed
	dirty
)

func (f cleanFixture) addTask(t *testing.T, id task.ID, phase task.Phase, session string, state worktreeState) task.Task {
	t.Helper()
	dir := filepath.Join(f.server.cfg.Home, "tasks", string(id))
	wtDir := filepath.Join(dir, "beacon")
	branch := string(id) + "-fix"
	gitRun(t, f.source, "worktree", "add", "-q", "--no-track", "-b", branch, wtDir, "origin/main")
	commitFile(t, wtDir, "fix", string(id))
	switch state {
	case pushed:
		gitRun(t, wtDir, "push", "-q", "origin", branch)
	case dirty:
		gitRun(t, wtDir, "push", "-q", "origin", branch)
		if err := os.WriteFile(filepath.Join(wtDir, "notes"), []byte("draft"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	tk := task.Task{
		ID: id, Title: "fix it", Kind: task.Dev, Phase: phase, Request: "fix it", Dir: dir, RexSession: rex.SessionID("session:" + session),
		Workspaces: []task.Workspace{
			{ID: task.WorkspaceID("w-main-" + id), Dir: dir, RexWindow: "window:main",
				Agents: []task.Agent{{ID: task.AgentID("a-" + id), ClaudeID: "claude", RexBlock: "block:main", Profile: "main"}}},
			{ID: task.WorkspaceID("w-beacon-" + id), Dir: wtDir, RexWindow: "window:beacon",
				Worktree: &task.Worktree{Repo: "owner/beacon", Source: f.source, Branch: branch}},
		},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := f.server.store.Insert(t.Context(), tk); err != nil {
		t.Fatal(err)
	}
	return tk
}

func (f cleanFixture) clean(t *testing.T, req CleanRequest) []CleanResult {
	t.Helper()
	body, _ := json.Marshal(req)
	w := httptest.NewRecorder()
	f.server.handleClean(w, httptest.NewRequest(http.MethodPost, "/tasks/clean", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	var rs []CleanResult
	if err := json.NewDecoder(w.Body).Decode(&rs); err != nil {
		t.Fatal(err)
	}
	return rs
}

func assertOutcomes(t *testing.T, got []CleanResult, want map[task.ID]CleanOutcome, order ...task.ID) {
	t.Helper()
	var ids []task.ID
	for _, r := range got {
		ids = append(ids, r.Task)
		if r.Outcome != want[r.Task] {
			t.Errorf("%s: outcome = %s (%s), want %s", r.Task, r.Outcome, r.Reason, want[r.Task])
		}
	}
	if !reflect.DeepEqual(ids, order) {
		t.Errorf("results for %v, want %v", ids, order)
	}
}

func (f cleanFixture) phase(t *testing.T, id task.ID) task.Phase {
	t.Helper()
	tk, err := f.server.store.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Phase
}

func (f cleanFixture) branchExists(t *testing.T, branch string) bool {
	t.Helper()
	return exec.Command("git", "-C", f.source, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).Run() == nil
}

func (f cleanFixture) assertGone(t *testing.T, tk task.Task) {
	t.Helper()
	if p := f.phase(t, tk.ID); p != task.CleanedUp {
		t.Errorf("phase = %s, want %s", p, task.CleanedUp)
	}
	if _, err := os.Stat(tk.Dir); !os.IsNotExist(err) {
		t.Errorf("task dir %s still exists: %v", tk.Dir, err)
	}
	if f.branchExists(t, tk.Workspaces[1].Worktree.Branch) {
		t.Errorf("branch %s still exists", tk.Workspaces[1].Worktree.Branch)
	}
	if list := gitRun(t, f.source, "worktree", "list"); strings.Contains(list, tk.Workspaces[1].Dir) {
		t.Errorf("git still lists the worktree:\n%s", list)
	}
}

func (f cleanFixture) assertUntouched(t *testing.T, tk task.Task) {
	t.Helper()
	if p := f.phase(t, tk.ID); p != tk.Phase {
		t.Errorf("phase = %s, want %s", p, tk.Phase)
	}
	if _, err := os.Stat(filepath.Join(tk.Workspaces[1].Dir, "fix")); err != nil {
		t.Errorf("worktree file: %v", err)
	}
	if !f.branchExists(t, tk.Workspaces[1].Worktree.Branch) {
		t.Errorf("branch %s is gone", tk.Workspaces[1].Worktree.Branch)
	}
}

func TestCleanRemovesDoneTaskAndRerunIsNoop(t *testing.T) {
	f := newCleanFixture(t)
	tk := f.addTask(t, "t-done", task.Done, "gone", pushed)
	if err := os.WriteFile(filepath.Join(tk.Dir, "notes"), []byte("plan"), 0o644); err != nil {
		t.Fatal(err)
	}

	assertOutcomes(t, f.clean(t, CleanRequest{Tasks: []string{"t-done"}}), map[task.ID]CleanOutcome{"t-done": Cleaned}, "t-done")
	f.assertGone(t, tk)
	if b, _ := os.ReadFile(f.rexLog); strings.Contains(string(b), "kill") {
		t.Errorf("rex killed a session of a done task:\n%s", b)
	}

	assertOutcomes(t, f.clean(t, CleanRequest{Tasks: []string{"t-done"}}), map[task.ID]CleanOutcome{"t-done": AlreadyClean}, "t-done")
	f.assertGone(t, tk)
}

func TestCleanRefusesUnsavedWorkUnlessForced(t *testing.T) {
	for name, c := range map[string]struct {
		phase task.Phase
		state worktreeState
	}{
		"dirty done":    {task.Done, dirty},
		"unpushed done": {task.Done, unpushed},
		"dirty active":  {task.Active, dirty},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCleanFixture(t)
			tk := f.addTask(t, "t-x", c.phase, "live", c.state)

			assertOutcomes(t, f.clean(t, CleanRequest{Tasks: []string{"t-x"}}), map[task.ID]CleanOutcome{"t-x": Refused}, "t-x")
			f.assertUntouched(t, tk)
			if b, _ := os.ReadFile(f.rexLog); strings.Contains(string(b), "kill") {
				t.Errorf("rex killed the session of a refused task:\n%s", b)
			}

			assertOutcomes(t, f.clean(t, CleanRequest{Tasks: []string{"t-x"}, Force: true}), map[task.ID]CleanOutcome{"t-x": Cleaned}, "t-x")
			f.assertGone(t, tk)
		})
	}
}

func TestCleanClosesActiveTaskSession(t *testing.T) {
	for name, c := range map[string]struct {
		session  string
		wantKill bool
	}{
		"live session":  {"live", true},
		"ended session": {"gone", false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCleanFixture(t)
			tk := f.addTask(t, "t-active", task.Active, c.session, pushed)

			assertOutcomes(t, f.clean(t, CleanRequest{Tasks: []string{"t-active"}}), map[task.ID]CleanOutcome{"t-active": Cleaned}, "t-active")
			f.assertGone(t, tk)
			b, _ := os.ReadFile(f.rexLog)
			if killed := strings.Contains(string(b), "kill session:live"); killed != c.wantKill {
				t.Errorf("rex calls:\n%s\nwant kill of session:live: %v", b, c.wantKill)
			}
		})
	}
}

func TestCleanDoneCleansEveryDoneTask(t *testing.T) {
	f := newCleanFixture(t)
	a := f.addTask(t, "t-a", task.Done, "gone", pushed)
	b := f.addTask(t, "t-b", task.Done, "gone", unpushed)
	active := f.addTask(t, "t-active", task.Active, "live", pushed)
	c := f.addTask(t, "t-c", task.Done, "gone", pushed)

	assertOutcomes(t, f.clean(t, CleanRequest{Done: true}),
		map[task.ID]CleanOutcome{"t-a": Cleaned, "t-b": Refused, "t-c": Cleaned}, "t-a", "t-b", "t-c")
	f.assertGone(t, a)
	f.assertGone(t, c)
	f.assertUntouched(t, b)
	f.assertUntouched(t, active)
}

func TestCleanConvergesAfterPartialRun(t *testing.T) {
	for name, undo := range map[string]func(t *testing.T, f cleanFixture, tk task.Task){
		"worktree dir deleted": func(t *testing.T, f cleanFixture, tk task.Task) {
			os.RemoveAll(tk.Workspaces[1].Dir)
		},
		"worktree and branch removed": func(t *testing.T, f cleanFixture, tk task.Task) {
			gitRun(t, f.source, "worktree", "remove", tk.Workspaces[1].Dir)
			gitRun(t, f.source, "branch", "-D", tk.Workspaces[1].Worktree.Branch)
		},
		"task dir deleted": func(t *testing.T, f cleanFixture, tk task.Task) {
			gitRun(t, f.source, "worktree", "remove", tk.Workspaces[1].Dir)
			gitRun(t, f.source, "branch", "-D", tk.Workspaces[1].Worktree.Branch)
			os.RemoveAll(tk.Dir)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCleanFixture(t)
			tk := f.addTask(t, "t-done", task.Done, "gone", pushed)
			undo(t, f, tk)
			assertOutcomes(t, f.clean(t, CleanRequest{Tasks: []string{"t-done"}}), map[task.ID]CleanOutcome{"t-done": Cleaned}, "t-done")
			f.assertGone(t, tk)
		})
	}
}

func TestCleanRefusesTasksItCannotClean(t *testing.T) {
	f := newCleanFixture(t)
	outside := t.TempDir()
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	for _, tk := range []task.Task{
		{ID: "t-outside", Title: "x", Kind: task.Dev, Phase: task.Done, Dir: outside, CreatedAt: now, UpdatedAt: now},
		{ID: "t-tasks", Title: "x", Kind: task.Dev, Phase: task.Done, Dir: filepath.Join(f.server.cfg.Home, "tasks"), CreatedAt: now, UpdatedAt: now},
		{ID: "t-escape", Title: "x", Kind: task.Dev, Phase: task.Done, Dir: filepath.Join(f.server.cfg.Home, "tasks", "..", "inbox"), CreatedAt: now, UpdatedAt: now},
		{ID: "t-queued", Title: "x", Kind: task.Dev, Phase: task.Queued, Dir: filepath.Join(f.server.cfg.Home, "tasks", "t-queued"), CreatedAt: now, UpdatedAt: now},
	} {
		if err := f.server.store.Insert(t.Context(), tk); err != nil {
			t.Fatal(err)
		}
	}
	before, err := f.server.store.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	assertOutcomes(t, f.clean(t, CleanRequest{Tasks: []string{"t-outside", "t-tasks", "t-escape", "t-queued", "t-missing"}}),
		map[task.ID]CleanOutcome{"t-outside": Refused, "t-tasks": Refused, "t-escape": Refused, "t-queued": Refused, "t-missing": Refused},
		"t-outside", "t-tasks", "t-escape", "t-queued", "t-missing")
	if after, _ := f.server.store.List(t.Context()); !reflect.DeepEqual(after, before) {
		t.Errorf("ledger = %+v\nwant %+v", after, before)
	}
	for _, dir := range []string{outside, filepath.Join(f.server.cfg.Home, "tasks")} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%s: %v", dir, err)
		}
	}
}

func TestCleanNeedsTasksOrDone(t *testing.T) {
	f := newCleanFixture(t)
	w := httptest.NewRecorder()
	f.server.handleClean(w, httptest.NewRequest(http.MethodPost, "/tasks/clean", strings.NewReader(`{"Force":true}`)))
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusBadRequest, w.Body)
	}
}

func TestCleanRefusesUnrecordedCheckoutUnlessForced(t *testing.T) {
	for name, phase := range map[string]task.Phase{"done": task.Done, "active": task.Active} {
		t.Run(name, func(t *testing.T) {
			f := newCleanFixture(t)
			tk := f.addTask(t, "t-x", phase, "live", pushed)
			checkout := filepath.Join(tk.Dir, "scratch", "beacon")
			gitRun(t, tk.Dir, "init", "-q", checkout)
			if err := os.WriteFile(filepath.Join(tk.Dir, "notes"), []byte("plan"), 0o644); err != nil {
				t.Fatal(err)
			}

			rs := f.clean(t, CleanRequest{Tasks: []string{"t-x"}})
			assertOutcomes(t, rs, map[task.ID]CleanOutcome{"t-x": Refused}, "t-x")
			if !strings.Contains(rs[0].Reason, checkout) {
				t.Errorf("reason %q does not name %s", rs[0].Reason, checkout)
			}
			f.assertUntouched(t, tk)
			if _, err := os.Stat(filepath.Join(checkout, ".git")); err != nil {
				t.Errorf("checkout: %v", err)
			}
			if b, _ := os.ReadFile(f.rexLog); strings.Contains(string(b), "kill") {
				t.Errorf("rex killed the session of a refused task:\n%s", b)
			}

			assertOutcomes(t, f.clean(t, CleanRequest{Tasks: []string{"t-x"}, Force: true}), map[task.ID]CleanOutcome{"t-x": Cleaned}, "t-x")
			f.assertGone(t, tk)
		})
	}
}

func TestCleanSaysSessionClosedWhenWorkAppearsDuringKill(t *testing.T) {
	f := newCleanFixture(t)
	tk := f.addTask(t, "t-active", task.Active, "live", pushed)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	fakeBin(t, map[string]string{
		"git": `exec ` + git + ` "$@"`,
		"rex": `[ "$1" = ls ] && echo '{"sessions":[{"session_id":"session:live","label":"fix it"}]}'
[ "$1" = kill ] && echo draft > ` + filepath.Join(tk.Workspaces[1].Dir, "notes") + `
exit 0`,
	})

	rs := f.clean(t, CleanRequest{Tasks: []string{"t-active"}})
	assertOutcomes(t, rs, map[task.ID]CleanOutcome{"t-active": Refused}, "t-active")
	if !strings.Contains(rs[0].Reason, "session is closed") || !strings.Contains(rs[0].Reason, "now done") {
		t.Errorf("reason %q does not say the session closed and the task is done", rs[0].Reason)
	}
	if p := f.phase(t, tk.ID); p != task.Done {
		t.Errorf("phase = %s, want %s", p, task.Done)
	}
	if _, err := os.Stat(filepath.Join(tk.Workspaces[1].Dir, "notes")); err != nil {
		t.Errorf("uncommitted file: %v", err)
	}

	assertOutcomes(t, f.clean(t, CleanRequest{Tasks: []string{"t-active"}, Force: true}), map[task.ID]CleanOutcome{"t-active": Cleaned}, "t-active")
	f.assertGone(t, tk)
}
