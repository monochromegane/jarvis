package task_test

import (
	"testing"

	"github.com/monochromegane/jarvis/internal/task"
)

func TestParseRepo(t *testing.T) {
	for _, tc := range []struct {
		in                string
		want              task.Repo
		host, owner, name string
	}{
		{"owner/beacon", "owner/beacon", "github.com", "owner", "beacon"},
		{"github.com/owner/beacon", "owner/beacon", "github.com", "owner", "beacon"},
		{"GitHub.com/owner/beacon", "owner/beacon", "github.com", "owner", "beacon"},
		{"ghes.example.com/owner/beacon", "ghes.example.com/owner/beacon", "ghes.example.com", "owner", "beacon"},
		{"GHES.example.com/owner/beacon", "ghes.example.com/owner/beacon", "ghes.example.com", "owner", "beacon"},
	} {
		got, err := task.ParseRepo(tc.in)
		if err != nil || got != tc.want || got.Host() != tc.host || got.Owner() != tc.owner || got.Name() != tc.name {
			t.Errorf("ParseRepo(%q) = %q (host %q, owner %q, name %q), %v; want %q (host %q, owner %q, name %q)",
				tc.in, got, got.Host(), got.Owner(), got.Name(), err, tc.want, tc.host, tc.owner, tc.name)
		}
	}
	for _, s := range []string{"", "beacon", "owner/", "/beacon", "owner//beacon", "/owner/beacon", "ghes.example.com/owner/beacon/x", "https://github.com/owner/beacon"} {
		if got, err := task.ParseRepo(s); err == nil {
			t.Errorf("ParseRepo(%q) = %q, want an error", s, got)
		}
	}
}

func TestParsePR(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want task.PR
		str  string
	}{
		{"owner/beacon#12", task.PR{Repo: "owner/beacon", Number: 12}, "owner/beacon#12"},
		{"github.com/owner/beacon#12", task.PR{Repo: "owner/beacon", Number: 12}, "owner/beacon#12"},
		{"ghes.example.com/owner/beacon#12", task.PR{Repo: "ghes.example.com/owner/beacon", Number: 12}, "ghes.example.com/owner/beacon#12"},
	} {
		got, err := task.ParsePR(tc.in)
		if err != nil || got != tc.want || got.String() != tc.str {
			t.Errorf("ParsePR(%q) = %+v (%s), %v; want %+v (%s)", tc.in, got, got, err, tc.want, tc.str)
		}
	}
	for _, s := range []string{"owner/beacon", "beacon#12", "owner/beacon#", "owner/beacon#0", "owner/beacon#x", "a/b/c/d#12", "ghes.example.com//beacon#12", "https://github.com/owner/beacon/pull/12"} {
		if _, err := task.ParsePR(s); err == nil {
			t.Errorf("ParsePR(%q) succeeded", s)
		}
	}
}
