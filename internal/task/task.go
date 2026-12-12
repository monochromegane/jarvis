package task

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/monochromegane/jarvis/internal/rex"
)

type (
	ID          string
	WorkspaceID string
	AgentID     string
)

func NewID(now time.Time) ID { return ID("t-" + now.Format("20060102") + "-" + randomHex()) }

func NewWorkspaceID() WorkspaceID { return WorkspaceID("w-" + randomHex()) }

func NewAgentID() AgentID { return AgentID("a-" + randomHex()) }

func randomHex() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

type Kind string

const (
	Dev      Kind = "dev"
	Review   Kind = "review"
	Research Kind = "research"
)

func ParseKind(s string) (Kind, error) {
	switch k := Kind(s); k {
	case Dev, Review, Research:
		return k, nil
	}
	return "", fmt.Errorf("invalid task kind %q", s)
}

func (k *Kind) UnmarshalText(b []byte) (err error) {
	*k, err = ParseKind(string(b))
	return err
}

type Phase string

const (
	Queued    Phase = "queued"
	Active    Phase = "active"
	Done      Phase = "done"
	CleanedUp Phase = "cleaned_up"
)

func ParsePhase(s string) (Phase, error) {
	switch p := Phase(s); p {
	case Queued, Active, Done, CleanedUp:
		return p, nil
	}
	return "", fmt.Errorf("invalid task phase %q", s)
}

func (p *Phase) UnmarshalText(b []byte) (err error) {
	*p, err = ParsePhase(string(b))
	return err
}

// Repo is [HOST/]OWNER/REPO. A repository on github.com leaves the host out, so each repository has one form.
type Repo string

const defaultHost = "github.com"

func ParseRepo(s string) (Repo, error) {
	parts := strings.Split(s, "/")
	if len(parts) < 2 || len(parts) > 3 || slices.Contains(parts, "") {
		return "", fmt.Errorf("invalid repository %q: want [host/]owner/repo", s)
	}
	if len(parts) == 3 {
		parts[0] = strings.ToLower(parts[0])
		if parts[0] == defaultHost {
			parts = parts[1:]
		}
	}
	return Repo(strings.Join(parts, "/")), nil
}

func (r Repo) parts() (host, owner, name string) {
	parts := strings.Split(string(r), "/")
	if len(parts) == 2 {
		return defaultHost, parts[0], parts[1]
	}
	return parts[0], parts[1], parts[2]
}

func (r Repo) Host() string {
	host, _, _ := r.parts()
	return host
}

func (r Repo) Owner() string {
	_, owner, _ := r.parts()
	return owner
}

func (r Repo) Name() string {
	_, _, name := r.parts()
	return name
}

func (r *Repo) UnmarshalText(b []byte) (err error) {
	*r, err = ParseRepo(string(b))
	return err
}

type ClaudeID string

type Task struct {
	ID         ID
	Title      string
	Kind       Kind
	Phase      Phase
	Request    string
	Dir        string
	Refs       []Ref
	RexSession rex.SessionID
	Workspaces []Workspace
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type Ref struct {
	Repo   Repo
	Source string
}

type Workspace struct {
	ID        WorkspaceID
	Dir       string
	RexWindow rex.WindowID
	Worktree  *Worktree
	PR        *PR
	Done      bool
	Agents    []Agent
}

type Worktree struct {
	Repo   Repo
	Source string
	Branch string
}

type Agent struct {
	ID         AgentID
	ClaudeID   ClaudeID
	RexBlock   rex.BlockID
	Profile    string
	ForkedFrom ClaudeID
}

type PR struct {
	Repo   Repo
	Number int
}

func ParsePR(s string) (PR, error) {
	repo, num, ok := strings.Cut(s, "#")
	if !ok {
		return PR{}, fmt.Errorf("invalid pull request %q: want [host/]owner/repo#number", s)
	}
	r, err := ParseRepo(repo)
	if err != nil {
		return PR{}, err
	}
	n, err := strconv.Atoi(num)
	if err != nil || n <= 0 {
		return PR{}, fmt.Errorf("invalid pull request %q: want [host/]owner/repo#number", s)
	}
	return PR{Repo: r, Number: n}, nil
}

func (p PR) String() string { return fmt.Sprintf("%s#%d", p.Repo, p.Number) }
