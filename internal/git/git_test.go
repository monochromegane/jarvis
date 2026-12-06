package git

import "testing"

func TestParseRemoteHead(t *testing.T) {
	got, err := parseRemoteHead([]byte("ref: refs/heads/main\tHEAD\n0123abcd\tHEAD\n"))
	if err != nil || got != "origin/main" {
		t.Fatalf("got %q, %v; want origin/main", got, err)
	}
	for _, out := range []string{"", "0123abcd\tHEAD\n", "ref: refs/tags/v1\tHEAD\n", "ref: refs/heads/\tHEAD\n", "garbage"} {
		if got, err := parseRemoteHead([]byte(out)); err == nil {
			t.Errorf("parseRemoteHead(%q) = %q, want error", out, got)
		}
	}
}
