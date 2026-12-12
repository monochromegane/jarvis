package daemon

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/monochromegane/jarvis/internal/github"
	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

type prFixture struct {
	server             *server
	task               task.Task
	ghLog, rexLog, dir string
	status, sent       string
}

func newPRFixture(t *testing.T, wss ...task.Workspace) prFixture {
	t.Helper()
	realCat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	f := prFixture{ghLog: filepath.Join(dir, "gh"), rexLog: filepath.Join(dir, "rex"), dir: dir,
		status: filepath.Join(dir, "status"), sent: filepath.Join(dir, "sent")}
	fakeBin(t, map[string]string{
		"gh": `echo "$*" >> ` + f.ghLog + `
exec ` + realCat + ` ` + filepath.Join(dir, "reply-") + `"$4"`,
		"rex": `echo "$*" >> ` + f.rexLog + `
case "$1 $2" in
"block call") exec ` + realCat + ` ` + f.status + ` ;;
"block send") ` + realCat + ` >> ` + f.sent + `; echo >> ` + f.sent + ` ;;
esac`,
	})
	f.setStatus(t, "idle", "")
	f.server = newTaskServer(t)
	f.server.claudePoll, f.server.claudeWait = time.Millisecond, time.Second
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	tdir := filepath.Join(f.server.cfg.Home, "tasks", "t-dev")
	f.task = task.Task{ID: "t-dev", Title: "fix it", Kind: task.Dev, Phase: task.Active, Request: "fix it", Dir: tdir,
		RexSession: "session:s", CreatedAt: now, UpdatedAt: now,
		Workspaces: append([]task.Workspace{{ID: "w-main", Dir: tdir, RexWindow: "window:main",
			Agents: []task.Agent{{ID: "a-main", ClaudeID: "claude-main", RexBlock: "block:main", Profile: "main"}}}}, wss...)}
	if err := f.server.store.Insert(t.Context(), f.task); err != nil {
		t.Fatal(err)
	}
	return f
}

func worktreeWorkspace(pr *task.PR) task.Workspace {
	return task.Workspace{ID: "w-wt", Dir: "/tasks/t-dev/beacon", RexWindow: "window:wt", PR: pr,
		Worktree: &task.Worktree{Repo: "owner/beacon", Source: "/src/owner/beacon", Branch: "fix-it"},
		Agents:   []task.Agent{{ID: "a-shepherd", ClaudeID: "claude-shepherd", RexBlock: "block:shepherd", Profile: "shepherd"}}}
}

func reviewWorkspace() task.Workspace {
	return task.Workspace{ID: "w-pr", Dir: "/tasks/t-dev", RexWindow: "window:pr", PR: &task.PR{Repo: "owner/beacon", Number: 12},
		Agents: []task.Agent{{ID: "a-reviewer", ClaudeID: "claude-reviewer", RexBlock: "block:reviewer", Profile: "reviewer"}}}
}

func (f prFixture) setStatus(t *testing.T, state, extra string) {
	t.Helper()
	if err := os.WriteFile(f.status, []byte(claudeStatus(state, extra)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func prNode(number int, s github.Snapshot) map[string]any {
	login := func(l string) map[string]any { return map[string]any{"login": l} }
	comments, reviews, requests := []any{}, []any{}, []any{}
	for _, it := range s.Items {
		switch it.Kind {
		case github.Comment:
			comments = append(comments, map[string]any{"id": it.ID, "author": login(it.Author)})
		case github.Review:
			reviews = append(reviews, map[string]any{"id": it.ID, "state": it.State, "body": "see inline", "author": login(it.Author),
				"comments": map[string]any{"nodes": []any{}}})
		}
	}
	if s.ReviewRequested {
		requests = append(requests, map[string]any{"requestedReviewer": login("me")})
	}
	return map[string]any{"number": number, "state": s.State, "author": login(s.Author), "headRefOid": s.Head,
		"commits":        map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{"state": s.Checks}}}}},
		"reviewRequests": map[string]any{"nodes": requests},
		"reviews":        map[string]any{"nodes": reviews},
		"comments":       map[string]any{"nodes": comments}}
}

func (f prFixture) setReply(t *testing.T, remaining int, aliases map[string]any) {
	t.Helper()
	f.setHostReply(t, "github.com", "me", remaining, time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC), aliases)
}

func (f prFixture) setHostReply(t *testing.T, host, viewer string, remaining int, resetAt time.Time, aliases map[string]any) {
	t.Helper()
	data := map[string]any{"viewer": map[string]any{"login": viewer},
		"rateLimit": map[string]any{"limit": 5000, "remaining": remaining, "resetAt": resetAt}}
	for k, v := range aliases {
		data[k] = v
	}
	b, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "reply-"+host), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func pullRequest(s github.Snapshot) map[string]any {
	return map[string]any{"pullRequest": prNode(12, s)}
}

func (f prFixture) poll(t *testing.T) time.Time {
	t.Helper()
	resume, err := f.server.pollPRs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return resume
}

func (f prFixture) workspace(t *testing.T, id task.WorkspaceID) task.Workspace {
	t.Helper()
	got, err := f.server.store.Get(t.Context(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ws := range got.Workspaces {
		if ws.ID == id {
			return ws
		}
	}
	t.Fatalf("no workspace %s", id)
	return task.Workspace{}
}

func (f prFixture) seen(t *testing.T, id task.WorkspaceID) (github.Snapshot, bool) {
	t.Helper()
	seen, err := f.server.store.Seen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s, ok := seen[id]
	return s, ok
}

func (f prFixture) sentMessages() []string {
	b, _ := os.ReadFile(f.sent)
	if len(b) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func TestPollPRsCallsNoGhWithNothingToFollow(t *testing.T) {
	done := reviewWorkspace()
	done.Done = true
	f := newPRFixture(t, done)
	f.poll(t)
	if _, err := os.Stat(f.ghLog); err == nil {
		t.Errorf("gh was called:\n%s", readFile(t, f.ghLog))
	}
}

func TestPollPRsFindsOwnPullRequestOfWorktreeAndTellsEverythingSinceCreation(t *testing.T) {
	f := newPRFixture(t, worktreeWorkspace(nil))
	cur := github.Snapshot{State: github.Open, Author: "me", Head: "h1", Checks: "FAILURE",
		Items: []github.Item{{ID: "c1", Kind: github.Comment, Author: "alice"}}}
	f.setReply(t, 4999, map[string]any{"b0": map[string]any{"pullRequests": map[string]any{"nodes": []any{prNode(34, cur)}}}})
	f.poll(t)

	ws := f.workspace(t, "w-wt")
	if want := (task.PR{Repo: "owner/beacon", Number: 34}); ws.PR == nil || *ws.PR != want || ws.Done {
		t.Errorf("workspace = %+v, want it to follow %s", ws, want)
	}
	want := []string{"Pull request owner/beacon#34 changed: comment by alice; checks FAILURE."}
	if got := f.sentMessages(); !reflect.DeepEqual(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
	assertCalls(t, f.rexLog, "block send -s session:s -b block:shepherd")
	if got, ok := f.seen(t, "w-wt"); !ok || !reflect.DeepEqual(got, cur) {
		t.Errorf("seen = %+v, %v; want %+v", got, ok, cur)
	}

	w := &watcher{store: f.server.store, tabs: newTabs()}
	w.showBlock(t.Context(), "block:shepherd", rex.Status{State: "working"})
	assertCalls(t, f.rexLog, "window rename -s session:s window:wt beacon#34")
}

func TestPollPRsLeavesOthersPullRequestOnBranchAlone(t *testing.T) {
	f := newPRFixture(t, worktreeWorkspace(nil))
	f.setReply(t, 4999, map[string]any{"b0": map[string]any{"pullRequests": map[string]any{"nodes": []any{
		prNode(35, github.Snapshot{State: github.Open, Author: "stranger", Head: "h1"})}}}})
	f.poll(t)
	if ws := f.workspace(t, "w-wt"); ws.PR != nil {
		t.Errorf("workspace follows %s, a pull request the viewer did not open", ws.PR)
	}
}

func TestPollPRsBaselinesReviewWorkspaceThenTellsReviewerOfNewCommits(t *testing.T) {
	f := newPRFixture(t, reviewWorkspace())
	first := github.Snapshot{State: github.Open, Author: "bob", Head: "h1", Checks: "PENDING", ReviewRequested: true,
		Items: []github.Item{{ID: "c1", Kind: github.Comment, Author: "bob"}}}
	f.setReply(t, 4999, map[string]any{"p0": pullRequest(first)})
	f.poll(t)
	if got := f.sentMessages(); got != nil {
		t.Errorf("sent %q at the baseline, want nothing", got)
	}
	if got, ok := f.seen(t, "w-pr"); !ok || !reflect.DeepEqual(got, first) {
		t.Errorf("seen = %+v, %v; want the baseline %+v", got, ok, first)
	}

	second := first
	second.Head, second.Checks = "h2", "SUCCESS"
	f.setReply(t, 4999, map[string]any{"p0": pullRequest(second)})
	f.poll(t)
	want := []string{"Pull request owner/beacon#12 changed: head updated."}
	if got := f.sentMessages(); !reflect.DeepEqual(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
	assertCalls(t, f.rexLog, "block send -s session:s -b block:reviewer")
	if got, _ := f.seen(t, "w-pr"); !reflect.DeepEqual(got, second) {
		t.Errorf("seen = %+v, want %+v", got, second)
	}
}

func TestPollPRsKeepsSeenUntilBlockedAgentTakesTheMessage(t *testing.T) {
	f := newPRFixture(t, reviewWorkspace())
	first := github.Snapshot{State: github.Open, Author: "bob", Head: "h1"}
	if err := f.server.store.SetSeen(t.Context(), "w-pr", first, false); err != nil {
		t.Fatal(err)
	}
	second := first
	second.ReviewRequested = true
	f.setReply(t, 4999, map[string]any{"p0": pullRequest(second)})
	f.setStatus(t, "blocked", `,"kind":"permission","msg":"approve gh pr review"`)
	f.poll(t)
	if got := f.sentMessages(); got != nil {
		t.Errorf("sent %q to a blocked agent", got)
	}
	if got, _ := f.seen(t, "w-pr"); !reflect.DeepEqual(got, first) {
		t.Errorf("seen = %+v, want it kept at %+v", got, first)
	}

	f.setStatus(t, "idle", "")
	f.poll(t)
	want := []string{"Pull request owner/beacon#12 changed: your review is requested."}
	if got := f.sentMessages(); !reflect.DeepEqual(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
	if got, _ := f.seen(t, "w-pr"); !reflect.DeepEqual(got, second) {
		t.Errorf("seen = %+v, want %+v", got, second)
	}
}

func TestPollPRsClosesMergedReviewWorkspace(t *testing.T) {
	f := newPRFixture(t, reviewWorkspace())
	open := github.Snapshot{State: github.Open, Author: "bob", Head: "h1"}
	if err := f.server.store.SetSeen(t.Context(), "w-pr", open, false); err != nil {
		t.Fatal(err)
	}
	merged := open
	merged.State = github.Merged
	f.setReply(t, 4999, map[string]any{"p0": pullRequest(merged)})
	f.poll(t)
	if ws := f.workspace(t, "w-pr"); !ws.Done {
		t.Errorf("workspace = %+v, want done", ws)
	}
	assertCalls(t, f.rexLog, "window close -s session:s window:pr")
	if got := f.sentMessages(); got != nil {
		t.Errorf("sent %q to a review workspace being closed", got)
	}

	os.Remove(f.ghLog)
	f.poll(t)
	if _, err := os.Stat(f.ghLog); err == nil {
		t.Errorf("gh was called for a done workspace")
	}
}

func TestPollPRsFinishesMergedReviewWorkspaceThatNeverOpenedAWindow(t *testing.T) {
	ws := reviewWorkspace()
	ws.RexWindow, ws.Agents = "", nil
	f := newPRFixture(t, ws)
	f.setReply(t, 4999, map[string]any{"p0": pullRequest(github.Snapshot{State: github.Merged, Author: "bob", Head: "h1"})})
	f.poll(t)
	if ws := f.workspace(t, "w-pr"); !ws.Done {
		t.Errorf("workspace = %+v, want done", ws)
	}
	if b, _ := os.ReadFile(f.rexLog); len(b) > 0 {
		t.Errorf("rex calls for a workspace with no window:\n%s", b)
	}
}

func TestPollPRsTellsWorktreeAgentItsPullRequestMergedThenFinishes(t *testing.T) {
	pr := task.PR{Repo: "owner/beacon", Number: 12}
	f := newPRFixture(t, worktreeWorkspace(&pr))
	open := github.Snapshot{State: github.Open, Author: "me", Head: "h1", Checks: "SUCCESS"}
	if err := f.server.store.SetSeen(t.Context(), "w-wt", open, false); err != nil {
		t.Fatal(err)
	}
	merged := open
	merged.State = github.Merged
	f.setReply(t, 4999, map[string]any{"p0": pullRequest(merged)})
	f.poll(t)
	want := []string{"Pull request owner/beacon#12 changed: merged."}
	if got := f.sentMessages(); !reflect.DeepEqual(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
	if ws := f.workspace(t, "w-wt"); !ws.Done {
		t.Errorf("workspace = %+v, want done", ws)
	}
	if strings.Contains(readFile(t, f.rexLog), "window close") {
		t.Errorf("closed the window of a worktree workspace")
	}
}

func TestPollPRsPausesUntilRateLimitResets(t *testing.T) {
	f := newPRFixture(t, reviewWorkspace())
	f.setReply(t, 499, map[string]any{"p0": pullRequest(github.Snapshot{State: github.Open, Author: "bob", Head: "h1"})})
	if got, want := f.poll(t), time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("resume = %v, want %v", got, want)
	}
	f.setReply(t, 500, map[string]any{"p0": pullRequest(github.Snapshot{State: github.Open, Author: "bob", Head: "h1"})})
	if got := f.poll(t); !got.IsZero() {
		t.Errorf("resume = %v with a tenth of the limit left, want no pause", got)
	}
}

func ghesWorkspace() task.Workspace {
	return task.Workspace{ID: "w-ghes", Dir: "/tasks/t-dev", RexWindow: "window:ghes", PR: &task.PR{Repo: "ghes.example.com/owner/beacon", Number: 12},
		Agents: []task.Agent{{ID: "a-ghes", ClaudeID: "claude-ghes", RexBlock: "block:ghes", Profile: "reviewer"}}}
}

func TestPollPRsFetchesEachHostAndJudgesChangesByItsViewer(t *testing.T) {
	f := newPRFixture(t, reviewWorkspace(), ghesWorkspace())
	bobs := github.Snapshot{State: github.Open, Author: "bob", Head: "h1", Checks: "PENDING"}
	mine := github.Snapshot{State: github.Open, Author: "me-at-work", Head: "h1", Checks: "PENDING"}
	for ws, s := range map[task.WorkspaceID]github.Snapshot{"w-pr": bobs, "w-ghes": mine} {
		if err := f.server.store.SetSeen(t.Context(), ws, s, false); err != nil {
			t.Fatal(err)
		}
	}
	moved := func(s github.Snapshot) github.Snapshot {
		s.Head, s.Checks = "h2", "FAILURE"
		return s
	}
	reset := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	f.setHostReply(t, "github.com", "me", 4999, reset, map[string]any{"p0": pullRequest(moved(bobs))})
	f.setHostReply(t, "ghes.example.com", "me-at-work", 4999, reset, map[string]any{"p0": pullRequest(moved(mine))})
	f.poll(t)

	want := []string{
		"Pull request ghes.example.com/owner/beacon#12 changed: checks FAILURE.",
		"Pull request owner/beacon#12 changed: head updated.",
	}
	got := f.sentMessages()
	slices.Sort(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
	gh := readFile(t, f.ghLog)
	if strings.Count(gh, "api graphql --hostname ") != 2 || !strings.Contains(gh, "api graphql --hostname github.com ") || !strings.Contains(gh, "api graphql --hostname ghes.example.com ") {
		t.Errorf("gh calls:\n%s\nwant one per host", gh)
	}
}

func TestPollPRsFollowsOtherHostsWhenOneFails(t *testing.T) {
	f := newPRFixture(t, reviewWorkspace(), ghesWorkspace())
	open := github.Snapshot{State: github.Open, Author: "bob", Head: "h1"}
	if err := f.server.store.SetSeen(t.Context(), "w-ghes", open, false); err != nil {
		t.Fatal(err)
	}
	moved := open
	moved.Head = "h2"
	f.setHostReply(t, "ghes.example.com", "me", 4999, time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC), map[string]any{"p0": pullRequest(moved)})

	if _, err := f.server.pollPRs(t.Context()); err == nil || !strings.Contains(err.Error(), "github.com") {
		t.Errorf("err = %v, want github.com's failure", err)
	}
	want := []string{"Pull request ghes.example.com/owner/beacon#12 changed: head updated."}
	if got := f.sentMessages(); !reflect.DeepEqual(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
	assertCalls(t, f.rexLog, "block send -s session:s -b block:ghes")
}

func TestPollPRsPausesUntilTheLatestLowHostResets(t *testing.T) {
	f := newPRFixture(t, reviewWorkspace(), ghesWorkspace())
	open := pullRequest(github.Snapshot{State: github.Open, Author: "bob", Head: "h1"})
	later := time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)
	f.setHostReply(t, "ghes.example.com", "me", 10, later, map[string]any{"p0": open})
	f.setHostReply(t, "github.com", "me", 499, time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC), map[string]any{"p0": open})
	if got := f.poll(t); !got.Equal(later) {
		t.Errorf("resume = %v, want %v", got, later)
	}
}
