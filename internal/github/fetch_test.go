package github

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/monochromegane/jarvis/internal/task"
)

func fakeGh(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	argv := filepath.Join(dir, "argv")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argv + "\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return argv
}

func TestFetchParsesPullRequestsAndBranches(t *testing.T) {
	fixture, err := filepath.Abs(filepath.Join("testdata", "graphql.json"))
	if err != nil {
		t.Fatal(err)
	}
	argv := fakeGh(t, "while read -r l; do echo \"$l\"; done < "+fixture)
	beacon := task.PR{Repo: "ghes.example.com/owner/beacon", Number: 12}
	jarvis := task.Repo("ghes.example.com/owner/jarvis")
	fixIt, noPR := Branch{Repo: jarvis, Name: "fix-it"}, Branch{Repo: jarvis, Name: "no-pr"}

	got, err := Fetch(t.Context(), "ghes.example.com", []task.PR{beacon}, []Branch{fixIt, noPR})
	if err != nil {
		t.Fatal(err)
	}
	found := task.PR{Repo: jarvis, Number: 34}
	want := Result{
		Viewer:    "me",
		RateLimit: RateLimit{Limit: 5000, Remaining: 4987, ResetAt: time.Date(2026, 12, 6, 8, 12, 41, 0, time.UTC)},
		PRs: map[task.PR]Snapshot{
			beacon: {State: Open, Author: "bob", Head: "9f1c2e7a5b3d4c6e8f0a1b2c3d4e5f60718293a4", Checks: "PENDING", ReviewRequested: true,
				Items: []Item{
					{ID: "PRR_kwDOAbc123", Kind: Review, Author: "me", State: "CHANGES_REQUESTED"},
					{ID: "PRRC_kwDOAbc124", Kind: ReviewComment, Author: "me"},
					{ID: "PRRC_kwDOAbc126", Kind: ReviewComment, Author: "bob"},
					{ID: "IC_kwDOAbc127", Kind: Comment, Author: ""},
				}},
			found: {State: Merged, Author: "me", Head: "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567"},
		},
		Found: map[Branch]task.PR{fixIt: found},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Fetch = %+v\nwant %+v", got, want)
	}

	b, _ := os.ReadFile(argv)
	args := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(args) < 6 || !reflect.DeepEqual(args[:5], []string{"api", "graphql", "--hostname", "ghes.example.com", "-f"}) || !strings.HasPrefix(args[5], "query=") {
		t.Fatalf("gh args = %q, want api graphql --hostname ghes.example.com -f query=...", args)
	}
	q := strings.Join(args[5:], "\n")
	for _, part := range []string{"viewer { login }", "rateLimit { limit remaining resetAt }", "pullRequest(number: $p0number)",
		"pullRequests(headRefName: $b0branch, first: 1, orderBy: {field: CREATED_AT, direction: DESC})"} {
		if !strings.Contains(q, part) {
			t.Errorf("query lacks %q:\n%s", part, q)
		}
	}
	var flags []string
	for i, a := range args {
		if (a == "-f" || a == "-F") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "query=") {
			flags = append(flags, a+" "+args[i+1])
		}
	}
	wantFlags := []string{"-f p0owner=owner", "-f p0name=beacon", "-F p0number=12",
		"-f b0owner=owner", "-f b0name=jarvis", "-f b0branch=fix-it",
		"-f b1owner=owner", "-f b1name=jarvis", "-f b1branch=no-pr"}
	if !reflect.DeepEqual(flags, wantFlags) {
		t.Errorf("variables = %q\nwant %q", flags, wantFlags)
	}
}

func TestFetchKeepsDataBesideGraphQLErrors(t *testing.T) {
	fakeGh(t, `echo '{"data":{"viewer":{"login":"me"},"rateLimit":{"limit":5000,"remaining":4999,"resetAt":"2026-12-06T08:00:00Z"},"p0":{"pullRequest":null}},"errors":[{"message":"Could not resolve to a PullRequest with the number of 99."}]}'
echo 'gh: Could not resolve to a PullRequest with the number of 99.' >&2
exit 1`)
	got, err := Fetch(t.Context(), "github.com", []task.PR{{Repo: "owner/beacon", Number: 99}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.PRs) != 0 || len(got.Errors) != 1 {
		t.Errorf("Fetch = %+v, want no pull requests and one error", got)
	}
}

func TestFetchFailsWhenGhFails(t *testing.T) {
	fakeGh(t, `echo 'gh: HTTP 502' >&2; exit 1`)
	if _, err := Fetch(t.Context(), "github.com", []task.PR{{Repo: "owner/beacon", Number: 12}}, nil); err == nil || !strings.Contains(err.Error(), "HTTP 502") {
		t.Errorf("err = %v, want gh's failure", err)
	}
}
