package github

import (
	"reflect"
	"testing"

	"github.com/monochromegane/jarvis/internal/task"
)

const me = "me"

func item(id, kind, author string) Item { return Item{ID: id, Kind: kind, Author: author} }

func TestChanges(t *testing.T) {
	base := func(author string) Snapshot {
		return Snapshot{State: Open, Author: author, Head: "h1", Checks: "PENDING",
			Items: []Item{item("old", Comment, "alice")}}
	}
	with := func(s Snapshot, edit func(*Snapshot)) Snapshot {
		s.Items = append([]Item(nil), s.Items...)
		edit(&s)
		return s
	}
	approved := Item{ID: "r1", Kind: Review, Author: "alice", State: "APPROVED"}
	for _, tc := range []struct {
		name string
		prev Snapshot
		cur  func(Snapshot) Snapshot
		own  []Change
		rest []Change
	}{
		{name: "nothing changed", cur: func(s Snapshot) Snapshot { return s }},
		{
			name: "new review by a reviewer",
			cur:  func(s Snapshot) Snapshot { return with(s, func(s *Snapshot) { s.Items = append(s.Items, approved) }) },
			own:  []Change{{Kind: NewItem, Item: approved}},
		},
		{
			name: "new inline comment by a reviewer",
			cur: func(s Snapshot) Snapshot {
				return with(s, func(s *Snapshot) { s.Items = append(s.Items, item("rc", ReviewComment, "alice")) })
			},
			own: []Change{{Kind: NewItem, Item: item("rc", ReviewComment, "alice")}},
		},
		{
			name: "new comment by the pull request's author",
			cur: func(s Snapshot) Snapshot {
				return with(s, func(s *Snapshot) { s.Items = append(s.Items, item("c", Comment, s.Author)) })
			},
			rest: []Change{{Kind: NewItem, Item: item("c", Comment, "bob")}},
		},
		{
			name: "viewer's own items",
			cur: func(s Snapshot) Snapshot {
				return with(s, func(s *Snapshot) {
					s.Items = append(s.Items, item("r", Review, me), item("rc", ReviewComment, me), item("c", Comment, me))
				})
			},
		},
		{
			name: "checks failed",
			cur:  func(s Snapshot) Snapshot { return with(s, func(s *Snapshot) { s.Checks = "FAILURE" }) },
			own:  []Change{{Kind: ChecksDone, To: "FAILURE"}},
		},
		{
			name: "checks errored",
			cur:  func(s Snapshot) Snapshot { return with(s, func(s *Snapshot) { s.Checks = "ERROR" }) },
			own:  []Change{{Kind: ChecksDone, To: "ERROR"}},
		},
		{
			name: "checks passed",
			cur:  func(s Snapshot) Snapshot { return with(s, func(s *Snapshot) { s.Checks = "SUCCESS" }) },
		},
		{
			name: "checks still failing",
			prev: Snapshot{State: Open, Head: "h1", Checks: "FAILURE", Items: []Item{item("old", Comment, "alice")}},
			cur:  func(s Snapshot) Snapshot { return s },
		},
		{
			name: "checks still running",
			prev: Snapshot{State: Open, Head: "h1", Checks: "SUCCESS", Items: []Item{item("old", Comment, "alice")}},
			cur:  func(s Snapshot) Snapshot { return with(s, func(s *Snapshot) { s.Checks = "PENDING" }) },
		},
		{
			name: "head moved",
			cur:  func(s Snapshot) Snapshot { return with(s, func(s *Snapshot) { s.Head = "h2" }) },
			rest: []Change{{Kind: HeadMoved, To: "h2"}},
		},
		{
			name: "review requested from viewer",
			cur:  func(s Snapshot) Snapshot { return with(s, func(s *Snapshot) { s.ReviewRequested = true }) },
			rest: []Change{{Kind: ReviewRequested}},
		},
		{
			name: "merged",
			cur:  func(s Snapshot) Snapshot { return with(s, func(s *Snapshot) { s.State = Merged }) },
			own:  []Change{{Kind: StateChanged, To: "MERGED"}},
			rest: []Change{{Kind: StateChanged, To: "MERGED"}},
		},
		{
			name: "closed",
			cur:  func(s Snapshot) Snapshot { return with(s, func(s *Snapshot) { s.State = Closed }) },
			own:  []Change{{Kind: StateChanged, To: "CLOSED"}},
			rest: []Change{{Kind: StateChanged, To: "CLOSED"}},
		},
	} {
		for _, side := range []struct {
			name, author string
			want         []Change
		}{{"own", me, tc.own}, {"others'", "bob", tc.rest}} {
			t.Run(side.name+" "+tc.name, func(t *testing.T) {
				prev := base(side.author)
				if tc.prev.State != "" {
					prev = tc.prev
					prev.Author = side.author
				}
				got := Changes(prev, tc.cur(prev), me)
				if !reflect.DeepEqual(got, side.want) {
					t.Errorf("Changes = %+v, want %+v", got, side.want)
				}
			})
		}
	}
}

func TestChangesFromEmptySnapshotReportsEverythingOnOwnPullRequest(t *testing.T) {
	cur := Snapshot{State: Merged, Author: me, Head: "h1", Checks: "SUCCESS",
		Items: []Item{item("c1", Comment, "alice"), item("c2", Comment, me)}}
	want := []Change{
		{Kind: NewItem, Item: item("c1", Comment, "alice")},
		{Kind: StateChanged, To: "MERGED"},
	}
	if got := Changes(Snapshot{}, cur, me); !reflect.DeepEqual(got, want) {
		t.Errorf("Changes = %+v, want %+v", got, want)
	}
}

func TestDescribeGroupsRepeats(t *testing.T) {
	cs := []Change{
		{Kind: NewItem, Item: item("c1", Comment, "alice")},
		{Kind: NewItem, Item: item("c2", Comment, "alice")},
		{Kind: NewItem, Item: Item{ID: "r", Kind: Review, Author: "bob", State: "CHANGES_REQUESTED"}},
		{Kind: ChecksDone, To: "FAILURE"},
		{Kind: StateChanged, To: "MERGED"},
	}
	want := "Pull request owner/beacon#12 changed: comment by alice (x2); review (CHANGES_REQUESTED) by bob; checks FAILURE; merged."
	if got := Describe(task.PR{Repo: "owner/beacon", Number: 12}, cs); got != want {
		t.Errorf("Describe = %q\nwant %q", got, want)
	}
}
