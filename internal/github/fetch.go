package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/monochromegane/jarvis/internal/task"
)

type Branch struct {
	Repo task.Repo
	Name string
}

type RateLimit struct {
	Limit     int
	Remaining int
	ResetAt   time.Time
}

type Result struct {
	Viewer    string
	RateLimit RateLimit
	PRs       map[task.PR]Snapshot
	Found     map[Branch]task.PR
	Errors    []string
}

// Fetch reads pull requests and branches on one host, since the viewer and the rate limit belong to a host.
func Fetch(ctx context.Context, host string, prs []task.PR, branches []Branch) (Result, error) {
	q, vars := query(prs, branches)
	args := []string{"api", "graphql", "--hostname", host, "-f", "query=" + q}
	for _, v := range vars {
		flag := "-f"
		if _, ok := v.value.(int); ok {
			flag = "-F"
		}
		args = append(args, flag, fmt.Sprintf("%s=%v", v.name, v.value))
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	res, err := parse(stdout.Bytes(), prs, branches)
	if runErr != nil && err != nil {
		return Result{}, fmt.Errorf("gh api graphql: %w: %s", runErr, bytes.TrimSpace(stderr.Bytes()))
	}
	return res, err
}

const prFields = `fragment pr on PullRequest {
  state
  author { login }
  headRefOid
  commits(last: 1) { nodes { commit { statusCheckRollup { state } } } }
  reviewRequests(first: 20) { nodes { requestedReviewer { ... on User { login } } } }
  reviews(last: 20) { nodes { id state body author { login } comments(last: 10) { nodes { id author { login } } } } }
  comments(last: 20) { nodes { id author { login } } }
}`

type variable struct {
	name  string
	value any
}

func query(prs []task.PR, branches []Branch) (string, []variable) {
	var decls, fields []string
	var vars []variable
	declare := func(name, typ string, value any) string {
		decls = append(decls, "$"+name+": "+typ)
		vars = append(vars, variable{name, value})
		return "$" + name
	}
	repo := func(alias string, r task.Repo) string {
		return fmt.Sprintf("%s: repository(owner: %s, name: %s)", alias,
			declare(alias+"owner", "String!", r.Owner()), declare(alias+"name", "String!", r.Name()))
	}
	for i, pr := range prs {
		a := "p" + strconv.Itoa(i)
		fields = append(fields, fmt.Sprintf("  %s { pullRequest(number: %s) { ...pr } }",
			repo(a, pr.Repo), declare(a+"number", "Int!", pr.Number)))
	}
	for i, b := range branches {
		a := "b" + strconv.Itoa(i)
		fields = append(fields, fmt.Sprintf("  %s { pullRequests(headRefName: %s, first: 1, orderBy: {field: CREATED_AT, direction: DESC}) { nodes { number ...pr } } }",
			repo(a, b.Repo), declare(a+"branch", "String!", b.Name)))
	}
	head := "query"
	if len(decls) > 0 {
		head += "(" + strings.Join(decls, ", ") + ")"
	}
	return head + " {\n  viewer { login }\n  rateLimit { limit remaining resetAt }\n" +
		strings.Join(fields, "\n") + "\n}\n" + prFields, vars
}

type actor struct{ Login string }

type prNode struct {
	Number     int
	State      State
	Author     actor
	HeadRefOid string
	Commits    struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup struct{ State string }
			}
		}
	}
	ReviewRequests struct {
		Nodes []struct{ RequestedReviewer actor }
	}
	Reviews struct {
		Nodes []struct {
			ID       string
			State    string
			Body     string
			Author   actor
			Comments struct{ Nodes []comment }
		}
	}
	Comments struct{ Nodes []comment }
}

type comment struct {
	ID     string
	Author actor
}

func parse(out []byte, prs []task.PR, branches []Branch) (Result, error) {
	var resp struct {
		Data   map[string]json.RawMessage
		Errors []struct{ Message string }
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return Result{}, fmt.Errorf("parse gh api graphql output: %w", err)
	}
	if resp.Data == nil {
		return Result{}, fmt.Errorf("gh api graphql returned no data: %s", out)
	}
	res := Result{PRs: map[task.PR]Snapshot{}, Found: map[Branch]task.PR{}}
	for _, e := range resp.Errors {
		res.Errors = append(res.Errors, e.Message)
	}
	var viewer struct{ Login string }
	if err := json.Unmarshal(resp.Data["viewer"], &viewer); err != nil || viewer.Login == "" {
		return Result{}, fmt.Errorf("gh api graphql returned no viewer: %s", out)
	}
	res.Viewer = viewer.Login
	if err := json.Unmarshal(resp.Data["rateLimit"], &res.RateLimit); err != nil {
		return Result{}, fmt.Errorf("parse rate limit: %w", err)
	}
	for i, pr := range prs {
		var v struct{ PullRequest *prNode }
		if err := unmarshalAlias(resp.Data, "p"+strconv.Itoa(i), &v); err != nil {
			return Result{}, err
		}
		if v.PullRequest != nil {
			res.PRs[pr] = v.PullRequest.snapshot(res.Viewer)
		}
	}
	for i, b := range branches {
		var v struct{ PullRequests struct{ Nodes []prNode } }
		if err := unmarshalAlias(resp.Data, "b"+strconv.Itoa(i), &v); err != nil {
			return Result{}, err
		}
		if ns := v.PullRequests.Nodes; len(ns) > 0 {
			pr := task.PR{Repo: b.Repo, Number: ns[0].Number}
			res.Found[b] = pr
			res.PRs[pr] = ns[0].snapshot(res.Viewer)
		}
	}
	return res, nil
}

func unmarshalAlias(data map[string]json.RawMessage, alias string, v any) error {
	raw, ok := data[alias]
	if !ok || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("parse %s: %w", alias, err)
	}
	return nil
}

func (n prNode) snapshot(viewer string) Snapshot {
	s := Snapshot{State: n.State, Author: n.Author.Login, Head: n.HeadRefOid}
	if cs := n.Commits.Nodes; len(cs) > 0 {
		s.Checks = cs[0].Commit.StatusCheckRollup.State
	}
	for _, r := range n.ReviewRequests.Nodes {
		s.ReviewRequested = s.ReviewRequested || r.RequestedReviewer.Login == viewer
	}
	for _, r := range n.Reviews.Nodes {
		// GitHub wraps each inline comment posted outside a review, replies included, in a COMMENTED review with no body.
		if r.State != "COMMENTED" || strings.TrimSpace(r.Body) != "" {
			s.Items = append(s.Items, Item{ID: r.ID, Kind: Review, Author: r.Author.Login, State: r.State})
		}
		for _, c := range r.Comments.Nodes {
			s.Items = append(s.Items, Item{ID: c.ID, Kind: ReviewComment, Author: c.Author.Login})
		}
	}
	for _, c := range n.Comments.Nodes {
		s.Items = append(s.Items, Item{ID: c.ID, Kind: Comment, Author: c.Author.Login})
	}
	return s
}
