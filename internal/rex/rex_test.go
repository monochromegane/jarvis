package rex

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseSessions(t *testing.T) {
	got, err := parseSessions([]byte(`{"sessions":[{"session_id":"session:a","label":"other"},{"session_id":"session:b","label":"JARVIS"}]}`))
	want := []Session{{ID: "session:a", Label: "other"}, {ID: "session:b", Label: "JARVIS"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
	if _, err := parseSessions([]byte(`not json`)); err == nil {
		t.Fatal("malformed output: want error")
	}
}

func TestParseNewWindow(t *testing.T) {
	w, b, err := parseNewWindow([]byte(`{"window_id":"window:w","block_ids":["block:b"],"revision":2}`))
	if err != nil || w != "window:w" || b != "block:b" {
		t.Fatalf("got %q, %q, %v; want window:w, block:b", w, b, err)
	}
	for _, out := range []string{`not json`, `{"block_ids":["block:b"]}`, `{"window_id":"window:w","block_ids":[]}`} {
		if _, _, err := parseNewWindow([]byte(out)); err == nil {
			t.Errorf("parseNewWindow(%s): want error", out)
		}
	}
}

func TestParseSplit(t *testing.T) {
	got, err := parseSplit([]byte(`{"anchor_id":"block:a","block_ids":["block:b"],"split_ids":["split:s"],"revision":4}`))
	if err != nil || got != "block:b" {
		t.Fatalf("got %q, %v; want block:b", got, err)
	}
	for _, out := range []string{`not json`, `{"anchor_id":"block:a"}`, `{"block_ids":["block:b","block:c"]}`} {
		if _, err := parseSplit([]byte(out)); err == nil {
			t.Errorf("parseSplit(%s): want error", out)
		}
	}
}

const statusLine = `{"type":"session_event","payload":{"session_id":"session:s","event":{"type":"block_event","payload":{"block_id":"block:b","creator_name":"com.superlogical.terminal","name":"program_status_changed","payload":{"id":"%s","record":{"id":"%s","state":"blocked","kind":"question","app":"jarvis","title":"probe","msg":"hello","updated_at":"2026-12-05T14:59:53.643177+09:00","owner":{"pid":1,"name":"bash"}},"reason":"report"}}}}}`

func TestParseEvent(t *testing.T) {
	at := time.Date(2026, 12, 5, 5, 59, 53, 643177000, time.UTC)
	for name, tc := range map[string]struct {
		line string
		want Event
	}{
		"jarvis status": {
			line: fmt.Sprintf(statusLine, "jarvis", "jarvis"),
			want: StatusChanged{Session: "session:s", Block: "block:b", Status: Status{State: "blocked", Kind: "question", Msg: "hello", UpdatedAt: at}},
		},
		"claude status": {line: fmt.Sprintf(statusLine, "", "")},
		"jarvis removed": {
			line: `{"type":"session_event","payload":{"session_id":"session:s","event":{"type":"block_event","payload":{"block_id":"block:b","name":"program_status_removed","payload":{"ids":["","jarvis"],"reason":"exit"}}}}}`,
			want: StatusRemoved{Session: "session:s", Block: "block:b"},
		},
		"other removed": {
			line: `{"type":"session_event","payload":{"session_id":"session:s","event":{"type":"block_event","payload":{"block_id":"block:b","name":"program_status_removed","payload":{"ids":[""]}}}}}`,
		},
		"block closed": {
			line: `{"type":"session_event","payload":{"session_id":"session:s","event":{"type":"block_closed","payload":{"block_id":"block:b"}}}}`,
			want: StatusRemoved{Session: "session:s", Block: "block:b"},
		},
		"session destroyed": {
			line: `{"type":"session_destroyed","payload":{"session_id":"session:s"}}`,
			want: SessionDestroyed{Session: "session:s"},
		},
		"other session event": {
			line: `{"type":"session_event","payload":{"session_id":"session:s","event":{"type":"size_changed","payload":{"cols":80,"rows":24}}}}`,
		},
		"client event":   {line: `{"type":"client_joined","payload":{"client_id":"client:c"}}`},
		"bad updated_at": {line: strings.Replace(fmt.Sprintf(statusLine, "jarvis", "jarvis"), "2026-12-05T", "yesterday ", 1)},
		"not json":       {line: `{"type":`},
		"empty":          {line: ``},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := parseEvent([]byte(tc.line))
			if c, isStatus := got.(StatusChanged); isStatus {
				c.Status.UpdatedAt = c.Status.UpdatedAt.UTC()
				got = c
			}
			if ok != (tc.want != nil) || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %#v, %v; want %#v", got, ok, tc.want)
			}
		})
	}
}

func TestParseProgramStatus(t *testing.T) {
	out := []byte(`{"records":[` +
		`{"state":"blocked","kind":"permission","msg":"approve Bash: make","app":"claude-code","effective_app":"claude-code","updated_at":"2026-12-05T06:00:01Z","owner":{"pid":1}},` +
		`{"id":"jarvis","state":"working","app":"jarvis","updated_at":"2026-12-05T06:00:00Z"}]}`)
	at := time.Date(2026, 12, 5, 6, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		match func(record) bool
		want  Status
	}{
		"jarvis": {jarvisRecord, Status{State: "working", UpdatedAt: at}},
		"claude": {claudeRecord, Status{State: "blocked", Kind: "permission", Msg: "approve Bash: make", UpdatedAt: at.Add(time.Second)}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseProgramStatus(out, tc.match)
			got.UpdatedAt = got.UpdatedAt.UTC()
			if err != nil || got != tc.want {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
			if got, err := parseProgramStatus([]byte(`{"records":[]}`), tc.match); err != nil || got != (Status{}) {
				t.Fatalf("no records: got %v, %v; want zero Status", got, err)
			}
			if _, err := parseProgramStatus([]byte(`not json`), tc.match); err == nil {
				t.Fatal("malformed output: want error")
			}
		})
	}
}
