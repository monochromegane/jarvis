package task

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/monochromegane/jarvis/internal/rex"
)

type ID string

func NewID(now time.Time) ID {
	b := make([]byte, 4)
	rand.Read(b)
	return ID("t-" + now.Format("20060102") + "-" + hex.EncodeToString(b))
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

type ClaudeID string

type SessionRef struct {
	RexSession rex.SessionID
	RexWindow  rex.WindowID
	RexBlock   rex.BlockID
	ClaudeID   ClaudeID
}

type Task struct {
	ID        ID
	Parent    *ID
	Title     string
	Kind      Kind
	Phase     Phase
	Request   string
	Dir       string
	Repos     []RepoMount
	Session   *SessionRef
	CreatedAt time.Time
	UpdatedAt time.Time
}

type RepoMode string

const ReadOnly RepoMode = "readonly"

func ParseRepoMode(s string) (RepoMode, error) {
	switch m := RepoMode(s); m {
	case ReadOnly:
		return m, nil
	}
	return "", fmt.Errorf("invalid repo mode %q", s)
}

func (m *RepoMode) UnmarshalText(b []byte) (err error) {
	*m, err = ParseRepoMode(string(b))
	return err
}

type RepoMount struct {
	Name   string
	Source string
	Mode   RepoMode
}

type ArtifactKind string

const (
	PR    ArtifactKind = "pr"
	Issue ArtifactKind = "issue"
)

type Artifact struct {
	Kind   ArtifactKind
	Repo   string
	Number int
}

func (a Artifact) Key() string { return fmt.Sprintf("github:%s#%d", a.Repo, a.Number) }
