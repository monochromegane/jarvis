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

func fakeBin(t *testing.T, scripts map[string]string) {
	t.Helper()
	bin := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
}

func TestNewTaskRejectsBadRefs(t *testing.T) {
	fakeBin(t, map[string]string{"ghq": `[ "$4" = owner/cloned ] && echo /src/owner/cloned; exit 0`})
	for name, refs := range map[string][]string{
		"not owner/repo": {"repo"},
		"too deep":       {"host/owner/repo"},
		"no clone":       {"owner/missing"},
		"duplicate":      {"owner/cloned", "owner/cloned"},
	} {
		t.Run(name, func(t *testing.T) {
			body, _ := json.Marshal(NewTaskRequest{Request: "read it", Kind: "research", Refs: refs})
			w := httptest.NewRecorder()
			(&server{}).handleNewTask(w, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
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

func TestNewTaskLeavesNoTaskWhenRexFails(t *testing.T) {
	fakeBin(t, map[string]string{"rex": "echo boom >&2; exit 1"})
	home := t.TempDir()
	st, err := store.OpenOrReset(filepath.Join(home, "jarvis.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &server{cfg: Config{Home: home}, store: st}

	body, _ := json.Marshal(NewTaskRequest{Request: "look into it", Kind: "research"})
	w := httptest.NewRecorder()
	s.handleNewTask(w, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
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
