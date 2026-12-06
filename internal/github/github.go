package github

import (
	"fmt"
	"slices"
	"strings"

	"github.com/monochromegane/jarvis/internal/task"
)

type State string

const (
	Open   State = "OPEN"
	Closed State = "CLOSED"
	Merged State = "MERGED"
)

const (
	Review        = "review"
	ReviewComment = "review_comment"
	Comment       = "comment"
)

type Item struct {
	ID     string
	Kind   string
	Author string
	State  string `json:",omitempty"`
}

type Snapshot struct {
	State           State  `json:",omitempty"`
	Author          string `json:",omitempty"`
	Head            string `json:",omitempty"`
	Checks          string `json:",omitempty"`
	ReviewRequested bool   `json:",omitempty"`
	Items           []Item `json:",omitempty"`
}

type ChangeKind string

const (
	NewItem         ChangeKind = "item"
	ChecksDone      ChangeKind = "checks"
	HeadMoved       ChangeKind = "head"
	ReviewRequested ChangeKind = "review_requested"
	StateChanged    ChangeKind = "state"
)

type Change struct {
	Kind ChangeKind
	Item Item
	To   string
}

func Changes(prev, cur Snapshot, viewer string) []Change {
	own := cur.Author == viewer
	var cs []Change
	for _, it := range cur.Items {
		if it.Author == viewer || slices.ContainsFunc(prev.Items, func(p Item) bool { return p.ID == it.ID }) {
			continue
		}
		if own || it.Author == cur.Author {
			cs = append(cs, Change{Kind: NewItem, Item: it})
		}
	}
	if own && cur.Checks != prev.Checks && slices.Contains([]string{"SUCCESS", "FAILURE", "ERROR"}, cur.Checks) {
		cs = append(cs, Change{Kind: ChecksDone, To: cur.Checks})
	}
	if !own && cur.Head != prev.Head {
		cs = append(cs, Change{Kind: HeadMoved, To: cur.Head})
	}
	if !own && cur.ReviewRequested && !prev.ReviewRequested {
		cs = append(cs, Change{Kind: ReviewRequested})
	}
	if cur.State != Open && cur.State != prev.State {
		cs = append(cs, Change{Kind: StateChanged, To: string(cur.State)})
	}
	return cs
}

func (c Change) String() string {
	switch c.Kind {
	case NewItem:
		switch c.Item.Kind {
		case Review:
			return fmt.Sprintf("review (%s) by %s", c.Item.State, c.Item.Author)
		case ReviewComment:
			return "inline comment by " + c.Item.Author
		}
		return "comment by " + c.Item.Author
	case ChecksDone:
		return "checks " + c.To
	case HeadMoved:
		return "head updated"
	case ReviewRequested:
		return "your review is requested"
	}
	return strings.ToLower(c.To)
}

func Describe(pr task.PR, cs []Change) string {
	var parts []string
	for i := 0; i < len(cs); {
		s := cs[i].String()
		n := 1
		for i+n < len(cs) && cs[i+n].String() == s {
			n++
		}
		if n > 1 {
			s = fmt.Sprintf("%s (x%d)", s, n)
		}
		parts = append(parts, s)
		i += n
	}
	return fmt.Sprintf("Pull request %s changed: %s.", pr, strings.Join(parts, "; "))
}
