package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/monochromegane/jarvis/internal/daemon"
	"github.com/monochromegane/jarvis/internal/task"
)

func shortHome(t *testing.T) string {
	t.Helper()
	home, err := os.MkdirTemp("", "jarvis")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("JARVIS_HOME", home)
	return home
}

func fakeDaemon(t *testing.T) chan daemon.CleanRequest {
	t.Helper()
	ln, err := net.Listen("unix", daemon.SocketPath(shortHome(t)))
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan daemon.CleanRequest, 10)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req daemon.CleanRequest
		json.NewDecoder(r.Body).Decode(&req)
		got <- req
		rs := []daemon.CleanResult{}
		for _, id := range req.Tasks {
			rs = append(rs, daemon.CleanResult{Task: task.ID(id), Outcome: daemon.Cleaned})
		}
		json.NewEncoder(w).Encode(rs)
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return got
}

func received(got chan daemon.CleanRequest) []daemon.CleanRequest {
	var rs []daemon.CleanRequest
	for {
		select {
		case r := <-got:
			rs = append(rs, r)
		default:
			return rs
		}
	}
}

func TestTaskCleanFromInboxRefusesForce(t *testing.T) {
	got := fakeDaemon(t)

	t.Setenv("JARVIS_INBOX", "1")
	if err := runTaskClean([]string{"--force", "t-1"}); err == nil || errors.Is(err, errUsage) {
		t.Errorf("--force from the inbox: err = %v, want a refusal", err)
	}
	if rs := received(got); len(rs) != 0 {
		t.Errorf("daemon got %+v, want nothing", rs)
	}
	if err := runTaskClean([]string{"t-1"}); err != nil {
		t.Errorf("clean from the inbox: %v", err)
	}
	if rs := received(got); len(rs) != 1 || rs[0].Force {
		t.Errorf("daemon got %+v, want one request without force", rs)
	}

	t.Setenv("JARVIS_INBOX", "")
	if err := runTaskClean([]string{"--force", "t-1"}); err != nil {
		t.Errorf("--force from a terminal: %v", err)
	}
	if rs := received(got); len(rs) != 1 || !rs[0].Force {
		t.Errorf("daemon got %+v, want one forced request", rs)
	}
}

func TestTaskCleanRejectsFlagsAfterTaskIDs(t *testing.T) {
	got := fakeDaemon(t)
	for _, args := range [][]string{{"t-1", "--force"}, {"t-1", "t-2", "--done"}} {
		if err := runTaskClean(args); !errors.Is(err, errUsage) {
			t.Errorf("%v: err = %v, want a usage error", args, err)
		}
	}
	if rs := received(got); len(rs) != 0 {
		t.Errorf("daemon got %+v, want nothing", rs)
	}
}

func TestUpMarksOnlyTheInboxClaude(t *testing.T) {
	home := shortHome(t)
	if err := os.MkdirAll(filepath.Join(home, "inbox"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "inbox", "CLAUDE.md"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "rex")
	rex := `case "$1" in
ls) echo '{"sessions":[]}' ;;
new) echo '{"session_id":"session:1","initial_windows":[{"window_id":"window:1","block_ids":["block:1"]}]}' ;;
esac
printf '%s\n' "$@" >> ` + log + `
echo --- >> ` + log
	if err := os.WriteFile(filepath.Join(bin, "rex"), []byte("#!/bin/sh\n"+rex+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	if err := runUp(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string][]string{}
	for _, c := range strings.Split(strings.TrimSuffix(string(b), "---\n"), "---\n") {
		argv := strings.Fields(c)
		calls[argv[0]] = argv
	}
	if inbox := calls["new"]; !slices.Contains(inbox, "JARVIS_INBOX=1") {
		t.Errorf("inbox command %v does not set JARVIS_INBOX=1", inbox)
	}
	if d := calls["split"]; d == nil || slices.Contains(d, "JARVIS_INBOX=1") {
		t.Errorf("daemon command %v, want one without JARVIS_INBOX=1", d)
	}
}
