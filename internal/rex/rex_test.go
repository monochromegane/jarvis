package rex

import "testing"

func TestFindSession(t *testing.T) {
	out := []byte(`{"sessions":[{"session_id":"session:a","label":"other"},{"session_id":"session:b","label":"JARVIS"}]}`)
	id, ok, err := findSession(out, "JARVIS")
	if err != nil || !ok || id != "session:b" {
		t.Fatalf("got %q, %v, %v; want session:b", id, ok, err)
	}
	if _, ok, err := findSession(out, "missing"); err != nil || ok {
		t.Fatalf("missing label: got ok=%v err=%v", ok, err)
	}
	if _, ok, err := findSession([]byte(`{"sessions":[]}`), "JARVIS"); err != nil || ok {
		t.Fatalf("no sessions: got ok=%v err=%v", ok, err)
	}
	if _, _, err := findSession([]byte(`not json`), "JARVIS"); err == nil {
		t.Fatal("malformed output: want error")
	}
}
