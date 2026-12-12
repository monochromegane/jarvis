package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

// The fake rex numbers each call and names what it creates after the number, and lists every session it created as live.
func fakeNumberingRex(t *testing.T, log string) {
	t.Helper()
	dir := t.TempDir()
	count, live := filepath.Join(dir, "count"), filepath.Join(dir, "live")
	fakeBin(t, map[string]string{"rex": `echo "$*" >> ` + log + `
n=0
[ -f ` + count + ` ] && read n < ` + count + `
n=$((n + 1))
echo $n > ` + count + `
case "$1" in
ls)
	printf '{"sessions":[{"session_id":"session:live"}'
	[ -f ` + live + ` ] && while read s; do printf ',{"session_id":"%s"}' "$s"; done < ` + live + `
	echo ']}' ;;
new)
	echo session:$n >> ` + live + `
	echo '{"session_id":"session:'$n'","initial_windows":[{"window_id":"window:'$n'","block_ids":["block:'$n'"]}]}' ;;
window)
	[ "$5" = doomed:b ] && { echo boom >&2; exit 1; }
	echo '{"window_id":"window:'$n'","block_ids":["block:'$n'"]}' ;;
split) echo '{"block_ids":["block:'$n'"]}' ;;
esac`})
}

func TestReopenLostRestoresEachActiveTaskWhoseSessionIsGone(t *testing.T) {
	rexLog := filepath.Join(t.TempDir(), "rex")
	fakeNumberingRex(t, rexLog)
	s := newTaskServer(t, "--permission-mode", "auto")
	home := s.cfg.Home
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	agent := func(id, profile string) task.Agent {
		return task.Agent{ID: task.AgentID("a-" + id), ClaudeID: task.ClaudeID("claude-" + id), RexBlock: rex.BlockID("block:old-" + id), Profile: profile}
	}

	doomedDir := filepath.Join(home, "tasks", "t-doomed")
	doomed := task.Task{ID: "t-doomed", Title: "doomed", Kind: task.Dev, Phase: task.Active, Request: "x", Dir: doomedDir,
		RexSession: "session:gone-doomed", CreatedAt: now, UpdatedAt: now,
		Workspaces: []task.Workspace{
			{ID: "w-doomed-main", Dir: doomedDir, RexWindow: "window:old-doomed", Agents: []task.Agent{agent("doomed", "main")}},
			{ID: "w-doomed-wt", Dir: filepath.Join(doomedDir, "doomed"), RexWindow: "window:old-doomed-wt",
				Worktree: &task.Worktree{Repo: "owner/doomed", Source: "/src/owner/doomed", Branch: "b"}},
		}}

	dir := filepath.Join(home, "tasks", "t-fix")
	forked := agent("fork", "shepherd")
	forked.ForkedFrom = "claude-main"
	fix := task.Task{ID: "t-fix", Title: "fix", Kind: task.Dev, Phase: task.Active, Request: "fix", Dir: dir,
		Refs: []task.Ref{{Repo: "owner/docs", Source: "/src/owner/docs"}}, RexSession: "session:gone",
		CreatedAt: now.Add(time.Minute), UpdatedAt: now.Add(time.Minute),
		Workspaces: []task.Workspace{
			{ID: "w-main", Dir: dir, RexWindow: "window:old-main", Agents: []task.Agent{agent("main", "main"), forked}},
			{ID: "w-beacon", Dir: filepath.Join(dir, "beacon"), RexWindow: "window:old-beacon",
				Worktree: &task.Worktree{Repo: "owner/beacon", Source: "/src/owner/beacon", Branch: "fix-it"},
				Agents:   []task.Agent{agent("shepherd", "shepherd")}},
			{ID: "w-other", Dir: filepath.Join(dir, "other"), RexWindow: "window:old-other",
				Worktree: &task.Worktree{Repo: "owner/other", Source: "/src/owner/other", Branch: "fix-it"}},
			{ID: "w-pr", Dir: dir, RexWindow: "window:old-pr", PR: &task.PR{Repo: "owner/beacon", Number: 12},
				Agents: []task.Agent{agent("reviewer", "reviewer")}},
			{ID: "w-fresh", Dir: dir, PR: &task.PR{Repo: "owner/beacon", Number: 13}},
			{ID: "w-done", Dir: dir, RexWindow: "window:old-done", PR: &task.PR{Repo: "owner/beacon", Number: 11}, Done: true,
				Agents: []task.Agent{agent("old-reviewer", "reviewer")}},
		}}

	keptDir := filepath.Join(home, "tasks", "t-kept")
	kept := task.Task{ID: "t-kept", Title: "kept", Kind: task.Dev, Phase: task.Active, Request: "x", Dir: keptDir,
		RexSession: "session:live", CreatedAt: now.Add(2 * time.Minute), UpdatedAt: now.Add(2 * time.Minute),
		Workspaces: []task.Workspace{{ID: "w-kept", Dir: keptDir, RexWindow: "window:kept", Agents: []task.Agent{agent("kept", "main")}}}}
	finished := task.Task{ID: "t-finished", Title: "finished", Kind: task.Dev, Phase: task.Done, Request: "x",
		Dir: filepath.Join(home, "tasks", "t-finished"), RexSession: "session:gone-finished", CreatedAt: now, UpdatedAt: now,
		Workspaces: []task.Workspace{{ID: "w-finished", Dir: filepath.Join(home, "tasks", "t-finished"), RexWindow: "window:old-finished",
			Agents: []task.Agent{agent("finished", "main")}}}}
	for _, tk := range []task.Task{doomed, fix, kept, finished} {
		if err := s.store.Insert(t.Context(), tk); err != nil {
			t.Fatal(err)
		}
	}
	mainPrompt := filepath.Join(dir, ".jarvis", "agents", "a-main.md")
	if err := os.MkdirAll(filepath.Dir(mainPrompt), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPrompt, []byte("written at launch\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The reviewer never got a message, so Claude saved no conversation for it to resume.
	claudeDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	for _, id := range []string{"doomed", "main", "fork", "shepherd"} {
		f := filepath.Join(claudeDir, "projects", "-tasks-"+id, "claude-"+id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	s.reopenLost(t.Context())

	files := func(id string) string {
		f := filepath.Join(dir, ".jarvis", "agents", "a-"+id)
		return "--settings " + f + ".json --append-system-prompt-file " + f + ".md"
	}
	claude := "claude --permission-mode auto --add-dir /src/owner/docs --resume "
	doomedClaude := "claude --permission-mode auto --resume claude-doomed --settings " + filepath.Join(doomedDir, ".jarvis", "agents", "a-doomed.json") +
		" --append-system-prompt-file " + filepath.Join(doomedDir, ".jarvis", "agents", "a-doomed.md")
	want := []string{
		"ls --json",
		"new doomed --window doomed --cwd " + doomedDir + " --json -- " + doomedClaude,
		"window new -s session:2 doomed:b --cwd " + filepath.Join(doomedDir, "doomed") + " --focus=false --json",
		"kill session:2",
		"new fix --window fix --cwd " + dir + " --json -- " + claude + "claude-main " + files("main"),
		"split -s session:5 -w window:5 --cwd " + dir + " --focus=false --json -- " + claude + "claude-fork " + files("fork"),
		"window new -s session:5 beacon:fix-it --cwd " + filepath.Join(dir, "beacon") + " --focus=false --json",
		"split -s session:5 -w window:7 --cwd " + filepath.Join(dir, "beacon") + " --focus=false --json -- " + claude + "claude-shepherd " + files("shepherd"),
		"window new -s session:5 other:fix-it --cwd " + filepath.Join(dir, "other") + " --focus=false --json",
		"window new -s session:5 beacon#12 --cwd " + dir + " --focus=false --json -- " + strings.Replace(claude, "--resume", "--session-id", 1) + "claude-reviewer " + files("reviewer"),
	}
	if got := strings.Split(strings.TrimSuffix(readFile(t, rexLog), "\n"), "\n"); !reflect.DeepEqual(got, want) {
		t.Errorf("rex calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	fix.RexSession = "session:5"
	reopened := map[task.WorkspaceID]task.Workspace{}
	for _, ws := range fix.Workspaces {
		reopened[ws.ID] = ws
	}
	set := func(id task.WorkspaceID, window string, blocks ...string) {
		ws := reopened[id]
		ws.RexWindow = rex.WindowID(window)
		ws.Agents = append([]task.Agent(nil), ws.Agents...)
		for i, b := range blocks {
			ws.Agents[i].RexBlock = rex.BlockID(b)
		}
		reopened[id] = ws
	}
	set("w-main", "window:5", "block:5", "block:6")
	set("w-beacon", "window:7", "block:8")
	set("w-other", "window:9")
	set("w-pr", "window:10", "block:10")
	set("w-done", "")
	for i, ws := range fix.Workspaces {
		fix.Workspaces[i] = reopened[ws.ID]
	}
	got, err := s.store.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []task.Task{doomed, finished, fix, kept}; !reflect.DeepEqual(got, want) {
		t.Errorf("ledger = %+v\nwant %+v", got, want)
	}

	if got := readFile(t, mainPrompt); got != "written at launch\n" {
		t.Errorf("a-main's own system prompt = %q, want it kept", got)
	}
	for id, profile := range map[string]string{"fork": "shepherd", "reviewer": "reviewer"} {
		want := readFile(t, filepath.Join(home, "profiles", profile, "prompt.md"))
		if got := readFile(t, filepath.Join(dir, ".jarvis", "agents", "a-"+id+".md")); strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("a-%s system prompt = %q, want the %s profile's prompt rebuilt", id, got, profile)
		}
	}

	os.Remove(rexLog)
	s.reopenLost(t.Context())
	if got := readFile(t, rexLog); strings.Contains(got, "new fix") || strings.Contains(got, "session:5") || strings.Contains(got, "new kept") {
		t.Errorf("second run touched a task whose session is live:\n%s", got)
	}
}
