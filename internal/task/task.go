package task

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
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

type Repo string

func ParseRepo(s string) (Repo, error) {
	owner, name, ok := strings.Cut(s, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", fmt.Errorf("invalid repository %q: want owner/repo", s)
	}
	return Repo(s), nil
}

func (r Repo) Name() string {
	_, name, _ := strings.Cut(string(r), "/")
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
		return PR{}, fmt.Errorf("invalid pull request %q: want owner/repo#number", s)
	}
	r, err := ParseRepo(repo)
	if err != nil {
		return PR{}, err
	}
	n, err := strconv.Atoi(num)
	if err != nil || n <= 0 {
		return PR{}, fmt.Errorf("invalid pull request %q: want owner/repo#number", s)
	}
	return PR{Repo: r, Number: n}, nil
}

func (p PR) String() string { return fmt.Sprintf("%s#%d", p.Repo, p.Number) }
