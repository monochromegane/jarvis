package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/monochromegane/jarvis/internal/daemon/store"
)

func TestAskRejectsBadRepos(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "a", "repo")
	other := filepath.Join(root, "b", "repo")
	file := filepath.Join(root, "file")
	for _, d := range []string{repo, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	for name, repos := range map[string][]string{
		"relative":       {"repo"},
		"missing":        {filepath.Join(root, "missing")},
		"file":           {file},
		"duplicate name": {repo, other},
	} {
		t.Run(name, func(t *testing.T) {
			body, _ := json.Marshal(AskRequest{Request: "read it", Kind: "research", Repos: repos})
			w := httptest.NewRecorder()
			(&server{}).handleAsk(w, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
			if w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusBadRequest, w.Body)
			}
		})
	}
}

func TestPrepareHomeRestrictsExistingHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "jarvis")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := PrepareHome(home); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(home)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o700 {
		t.Errorf("home mode = %o, want 700", got)
	}
}

func TestAskLeavesNoTaskWhenRexFails(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "rex"), []byte("#!/bin/sh\necho boom >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	home := t.TempDir()
	st, err := store.OpenOrReset(filepath.Join(home, "jarvis.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &server{cfg: Config{Home: home}, store: st}

	body, _ := json.Marshal(AskRequest{Request: "look into it", Kind: "research"})
	w := httptest.NewRecorder()
	s.handleAsk(w, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusInternalServerError, w.Body)
	}
	ts, err := st.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 0 {
		t.Errorf("tasks = %+v, want none", ts)
	}
}
